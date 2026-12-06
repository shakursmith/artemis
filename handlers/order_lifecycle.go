package handlers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// =============================================================================
// Order lifecycle (MO-028 contract, MO-029)
// =============================================================================
//
// This file holds the rules for how an order moves between statuses, plus
// the pieces that act on those rules outside a single HTTP request:
//
//   - canTransition: the contract's "Allowed transitions" table as a pure
//     function, used by PUT /order/{id}/status and PUT /order/{id}/cancel.
//   - Reason codes and note validation ("Reasons and notes").
//   - OrderEventListener: the hook every create / status change goes
//     through. Today it only drives SSE; MO-030 adds a push dispatcher by
//     appending another listener, without touching the status logic.
//   - applyStatusChange: the one place an order's status is written. It
//     makes "refund + mark cancelled" a single unit and guards against races
//     with a conditional UPDATE ... WHERE status = <the status we read>.
//   - PendingTimeoutWorker: the background job that cancels asap orders
//     nobody accepted within ORDER_ACCEPT_TIMEOUT_MINUTES.

// Order statuses (OrderWithItems.status in contracts/cart-checkout.yaml).
const (
	statusPending   = "pending"
	statusConfirmed = "confirmed"
	statusPreparing = "preparing"
	statusReady     = "ready"
	statusCompleted = "completed"
	statusCancelled = "cancelled"
)

// allowedTransitions is the contract's transition table: for each status,
// the statuses it may move to. Same-status re-sends are NOT listed here —
// they're an idempotent no-op handled by the caller before this check.
// completed and cancelled are terminal (no outgoing edges).
var allowedTransitions = map[string][]string{
	statusPending:   {statusConfirmed, statusCancelled},
	statusConfirmed: {statusPreparing, statusReady, statusCancelled}, // → ready skips preparing for quick orders
	statusPreparing: {statusReady, statusCancelled},
	statusReady:     {statusCompleted, statusCancelled}, // → cancelled e.g. customer no-show
}

// canTransition reports whether an order may move from `from` to `to`.
// It returns false for same-status pairs (callers treat those as a 200
// no-op first) and for unknown statuses.
func canTransition(from, to string) bool {
	for _, s := range allowedTransitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// isRequestableStatus reports whether a client may ask for this status on
// PUT /order/{id}/status. `pending` is never a valid request value.
func isRequestableStatus(s string) bool {
	switch s {
	case statusConfirmed, statusPreparing, statusReady, statusCompleted, statusCancelled:
		return true
	}
	return false
}

// -----------------------------------------------------------------------------
// Reasons and notes
// -----------------------------------------------------------------------------

// Reason codes (OrderStatusReason in the contract).
const (
	reasonItemUnavailable = "item_unavailable"
	reasonTooBusy         = "too_busy"
	reasonClosingSoon     = "closing_soon"
	reasonKitchenIssue    = "kitchen_issue"
	reasonCustomerRequest = "customer_request"
	reasonNoResponse      = "no_response" // system only (timeout job)
	reasonOther           = "other"       // needs a note
)

// clientReasons are the codes a client may send. no_response is reserved
// for the timeout worker, so a client sending it gets 400 INVALID_REASON.
var clientReasons = map[string]bool{
	reasonItemUnavailable: true,
	reasonTooBusy:         true,
	reasonClosingSoon:     true,
	reasonKitchenIssue:    true,
	reasonCustomerRequest: true,
	reasonOther:           true,
}

// maxStatusNoteChars is the note limit, counted in Unicode characters
// (runes) after trimming whitespace — not bytes, so "café" is 4.
const maxStatusNoteChars = 200

// Error codes for the order status endpoints (contract "Error codes (order
// status, MO-028)"). INVALID_REQUEST is declared in checkout_quote.go.
const (
	codeInvalidStatus     = "INVALID_STATUS"
	codeInvalidReason     = "INVALID_REASON"
	codeNoteTooLong       = "NOTE_TOO_LONG"
	codeOrderNotFound     = "ORDER_NOT_FOUND"
	codeInvalidTransition = "INVALID_TRANSITION"
	codeReasonRequired    = "REASON_REQUIRED"
	codeNoteRequired      = "NOTE_REQUIRED"
)

// statusReasonInput is a validated reason/note pair from a request body.
type statusReasonInput struct {
	Reason string // "" when the client sent none
	Note   string // trimmed; "" means no note
}

// parseStatusReason validates the optional reason and note on
// PUT /order/{id}/status (check-order step 1, the 400s). It does not apply
// the cancel-only rules (those depend on the target status and come later,
// after the transition check — see cancelReasonRules).
func parseStatusReason(reason, note *string) (statusReasonInput, *orderError) {
	var in statusReasonInput
	if reason != nil {
		in.Reason = strings.TrimSpace(*reason)
		if in.Reason != "" && !clientReasons[in.Reason] {
			return in, &orderError{status: 400, code: codeInvalidReason, msg: "Invalid reason: " + in.Reason}
		}
	}
	if note != nil {
		in.Note = strings.TrimSpace(*note)
		if utf8.RuneCountInString(in.Note) > maxStatusNoteChars {
			return in, &orderError{status: 400, code: codeNoteTooLong,
				msg: fmt.Sprintf("note must be at most %d characters", maxStatusNoteChars)}
		}
	}
	return in, nil
}

// cancelReasonRules applies check-order step 5 for a cancel and returns the
// reason/note to store. defaulted is true when the client sent no reason and
// we fell back to `other` (the one-release rollout rule in the contract) —
// the handler then sets `Deprecation: true`.
//
// Rollout: this release accepts a reason-less cancel as `other` with no
// note. Next release, flip it to 422 REASON_REQUIRED (codeReasonRequired).
func cancelReasonRules(in statusReasonInput) (reason string, note *string, defaulted bool, oerr *orderError) {
	if in.Reason == "" {
		// Defaulted case: the "other needs a note" rule is skipped, and any
		// note the client did send is still kept.
		return reasonOther, nonEmpty(in.Note), true, nil
	}
	if in.Reason == reasonOther && in.Note == "" {
		return "", nil, false, &orderError{status: 422, code: codeNoteRequired, msg: "note is required when reason is other"}
	}
	return in.Reason, nonEmpty(in.Note), false, nil
}

// nonEmpty returns nil for "" so an empty note is stored as NULL.
func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// -----------------------------------------------------------------------------
// Order events
// -----------------------------------------------------------------------------

// OrderEventKind says what happened to an order.
type OrderEventKind string

const (
	// OrderEventCreated: POST /orders saved a new order. Its status is
	// pending, or confirmed when the location auto-accepts (AutoAccepted).
	OrderEventCreated OrderEventKind = "created"
	// OrderEventStatusChanged: the status actually changed (never sent for
	// an idempotent same-status re-send).
	OrderEventStatusChanged OrderEventKind = "status_changed"
)

// Who caused a status change. MO-030 uses this to pick push recipients
// (e.g. the customer gets no push for their own cancel).
const (
	ActorBusiness = "business" // staff app / kiosk via PUT /order/{id}/status
	ActorCustomer = "customer" // PUT /order/{id}/cancel
	ActorSystem   = "system"   // auto-accept or the pending-timeout worker
)

// OrderEvent describes one create or status change.
type OrderEvent struct {
	Kind OrderEventKind
	// PreviousStatus is the status before the change ("" for created). The
	// push wording ("declined" vs "cancelled") depends on it.
	PreviousStatus string
	Actor          string
	// AutoAccepted is true when a created order skipped pending because the
	// location has autoAcceptOrders on. Listeners treat it like a manual
	// accept (customer "order accepted" push, informational staff push).
	AutoAccepted bool
	// Refunded is true when this change issued a refund (cancel of a
	// captured payment), so a push can say "You've been refunded."
	Refunded bool
}

// OrderEventListener is notified after every order create / status change
// has been saved. Listeners must not fail the request: they run after the
// write, and any error is theirs to log. They run synchronously, so slow
// work (APNs) should be handed off to a goroutine inside the listener.
type OrderEventListener interface {
	OnOrderEvent(order orderWithItemsResponse, event OrderEvent)
}

// OrderEventListenerFunc adapts a plain function to OrderEventListener.
type OrderEventListenerFunc func(order orderWithItemsResponse, event OrderEvent)

// OnOrderEvent calls f.
func (f OrderEventListenerFunc) OnOrderEvent(order orderWithItemsResponse, event OrderEvent) {
	f(order, event)
}

// sseOrderListener turns order events into the kiosk SSE stream, exactly as
// before MO-029: new_order for creates (auto-accepted or not — the kiosk
// reads order.status), order_updated for status changes.
type sseOrderListener struct{ h *OrderHandler }

func (l sseOrderListener) OnOrderEvent(order orderWithItemsResponse, event OrderEvent) {
	eventType := "order_updated"
	if event.Kind == OrderEventCreated {
		eventType = "new_order"
	}
	l.h.broadcastOrderEvent(order.LocationID, eventType, order)
}

// AddOrderEventListener registers another listener (MO-030: push).
func (h *OrderHandler) AddOrderEventListener(l OrderEventListener) {
	h.listeners = append(h.listeners, l)
}

// onOrderEvent fans an event out to every listener. A listener that panics
// is logged and skipped so it can't take down the request or the worker.
func (h *OrderHandler) onOrderEvent(order orderWithItemsResponse, event OrderEvent) {
	for _, l := range h.listeners {
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("❌ Order event listener panicked on %s (%s): %v", order.ID, event.Kind, r)
				}
			}()
			l.OnOrderEvent(order, event)
		}()
	}
}

// -----------------------------------------------------------------------------
// Applying a status change
// -----------------------------------------------------------------------------

// errStatusChanged means the order's status changed between our read and our
// conditional UPDATE (e.g. staff accepted while the timeout worker ran).
var errStatusChanged = errors.New("order status changed concurrently")

// errRefundFailed means the payment provider rejected the refund. The order
// is left exactly as it was.
var errRefundFailed = errors.New("refund failed")

// statusChange is a validated transition to write.
type statusChange struct {
	From   string
	To     string
	Reason *string // stored only for cancellations
	Note   *string
}

// applyStatusChange writes a transition and returns the updated order
// fields. For a cancel it also refunds a captured payment, and the refund
// and status update are one unit:
//
//  1. BEGIN, then UPDATE ... WHERE id = ? AND status = <From>. Zero rows
//     means someone else changed the order first → errStatusChanged, nothing
//     refunded. This is also what stops the timeout worker and a staff
//     accept from both "winning".
//  2. Refund (cancel + captured only). On failure → ROLLBACK, the order
//     stays un-cancelled, errRefundFailed.
//  3. COMMIT.
//
// The refund call happens while the SQLite write transaction is open. That
// briefly blocks other writers, which is the price of never recording a
// cancel without a refund (or a refund without a cancel). The stub provider
// is instant; a real provider call should have a short timeout.
//
// If COMMIT itself fails after a successful refund, the customer has their
// money back but the order still shows its old status; that's logged loudly
// for manual follow-up (it can only happen on a disk/DB failure).
func (h *OrderHandler) applyStatusChange(orderID string, change statusChange) (refunded bool, err error) {
	tx, err := h.DB.Begin()
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() // no-op after Commit

	// Read the payment details inside the transaction so they match the row
	// we're about to update.
	var paymentStatus, paymentProvider, paymentIntentID string
	var total int
	err = tx.QueryRow(`SELECT payment_status, payment_provider, payment_intent_id, total_minor_units
		FROM orders WHERE id = ?`, orderID).Scan(&paymentStatus, &paymentProvider, &paymentIntentID, &total)
	if err == sql.ErrNoRows {
		return false, &notFoundError{message: "order not found"}
	}
	if err != nil {
		return false, fmt.Errorf("load payment: %w", err)
	}

	refund := change.To == statusCancelled && paymentStatus == "captured"
	newPaymentStatus := paymentStatus
	if refund {
		newPaymentStatus = "refunded"
	}

	// Reasons/notes are only stored for cancellations; any other status
	// clears them (they can't be set on a non-cancelled order anyway, since
	// cancelled is terminal, but this keeps the invariant explicit).
	var reason, note interface{}
	if change.To == statusCancelled {
		reason, note = ptrValue(change.Reason), ptrValue(change.Note)
	}

	res, err := tx.Exec(`UPDATE orders
		SET status = ?, payment_status = ?, status_reason = ?, status_note = ?, updated_at = ?
		WHERE id = ? AND status = ?`,
		change.To, newPaymentStatus, reason, note, h.clock().UTC(), orderID, change.From)
	if err != nil {
		return false, fmt.Errorf("update status: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, errStatusChanged
	}

	if refund {
		provider, perr := h.paymentProvider(paymentProvider)
		if perr != nil {
			log.Printf("❌ Order %s: no payment provider %q for refund: %v", orderID, paymentProvider, perr)
			return false, errRefundFailed
		}
		if rerr := provider.RefundPayment(paymentIntentID, total); rerr != nil {
			log.Printf("❌ Order %s: refund of %d failed: %v", orderID, total, rerr)
			return false, errRefundFailed
		}
	}

	if err := tx.Commit(); err != nil {
		if refund {
			log.Printf("🚨 Order %s: REFUNDED %d but failed to save the cancel: %v — fix the order row by hand", orderID, total, err)
		}
		return false, fmt.Errorf("commit: %w", err)
	}
	return refund, nil
}

// ptrValue turns a *string into a value for a nullable SQL column.
func ptrValue(s *string) interface{} {
	if s == nil {
		return nil
	}
	return *s
}

// currentOrderStatus reads just the status (for the 409 body after a race).
func (h *OrderHandler) currentOrderStatus(orderID string) string {
	var s string
	if err := h.DB.QueryRow(`SELECT status FROM orders WHERE id = ?`, orderID).Scan(&s); err != nil {
		return ""
	}
	return s
}

// -----------------------------------------------------------------------------
// Auto-accept setting
// -----------------------------------------------------------------------------

// loadAutoAccept reads locations.auto_accept_orders. It lives next to the
// other pickup controls on the locations table (MO-010 put busy mode etc.
// there as columns rather than in a separate settings table).
func loadAutoAccept(database *sql.DB, locationID string) (bool, error) {
	var on bool
	err := database.QueryRow(`SELECT auto_accept_orders FROM locations WHERE id = ?`, locationID).Scan(&on)
	if err == sql.ErrNoRows {
		return false, &notFoundError{message: "location not found"}
	}
	return on, err
}

// saveAutoAccept writes locations.auto_accept_orders.
func saveAutoAccept(database *sql.DB, locationID string, on bool) error {
	res, err := database.Exec(`UPDATE locations SET auto_accept_orders = ? WHERE id = ?`, on, locationID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return &notFoundError{message: "location not found"}
	}
	return nil
}

// -----------------------------------------------------------------------------
// Pending timeout worker
// -----------------------------------------------------------------------------

// DefaultOrderAcceptTimeout is used when ORDER_ACCEPT_TIMEOUT_MINUTES is
// unset or invalid (contract: default 10).
const DefaultOrderAcceptTimeout = 10 * time.Minute

// DefaultPendingSweepInterval is how often the worker looks for expired
// orders. The contract promises "about once a minute"; 30s keeps the worst
// case well inside that.
const DefaultPendingSweepInterval = 30 * time.Second

// OrderAcceptTimeoutFromEnv parses ORDER_ACCEPT_TIMEOUT_MINUTES (pass
// os.Getenv). Unset → 10 minutes; "0" → 0, which disables the worker;
// negative or non-numeric → 10 minutes with a warning.
func OrderAcceptTimeoutFromEnv(getenv func(string) string) time.Duration {
	raw := strings.TrimSpace(getenv("ORDER_ACCEPT_TIMEOUT_MINUTES"))
	if raw == "" {
		return DefaultOrderAcceptTimeout
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		log.Printf("⚠️ ORDER_ACCEPT_TIMEOUT_MINUTES=%q is not a non-negative integer — using %v", raw, DefaultOrderAcceptTimeout)
		return DefaultOrderAcceptTimeout
	}
	return time.Duration(n) * time.Minute
}

// PendingTimeoutWorker cancels asap orders still pending after Timeout,
// with reason no_response and a refund, through the same applyStatusChange
// and event hook as a staff decline (so SSE order_updated goes out, and
// MO-030's push listener will send the "Order not accepted" push).
//
// Order-ahead orders are never touched: they can be accepted any time
// before pickup (contract "Pending timeout").
type PendingTimeoutWorker struct {
	Orders   *OrderHandler
	Timeout  time.Duration
	Interval time.Duration
	// Now is the clock used to compute the cutoff. Tests inject a fake.
	Now func() time.Time
}

// NewPendingTimeoutWorker builds a worker with the real clock and the
// default 30s interval.
func NewPendingTimeoutWorker(orders *OrderHandler, timeout time.Duration) *PendingTimeoutWorker {
	return &PendingTimeoutWorker{Orders: orders, Timeout: timeout, Interval: DefaultPendingSweepInterval, Now: time.Now}
}

// Run sweeps every Interval until ctx is cancelled. Call it in a goroutine.
func (w *PendingTimeoutWorker) Run(ctx context.Context) {
	interval := w.Interval
	if interval <= 0 {
		interval = DefaultPendingSweepInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n, err := w.Sweep(); err != nil {
				log.Printf("❌ Pending-timeout sweep failed: %v", err)
			} else if n > 0 {
				log.Printf("⏰ Pending-timeout sweep cancelled %d order(s)", n)
			}
		}
	}
}

// Sweep runs one pass and returns how many orders it cancelled. Exposed so
// tests can drive it with a fake clock instead of waiting on a ticker.
//
// Candidates are selected in SQL (pending + asap, using the
// (location_id, status) index's status filter) and the age check is done in
// Go on the scanned time, which avoids comparing DATETIME text formats in
// SQL. Pending orders are few, so this is cheap.
//
// Each cancel goes through applyStatusChange with From = pending, so an
// order staff accepted a moment ago is skipped (0 rows updated), never
// double-processed. A refund failure leaves the order pending; the next
// sweep retries it.
func (w *PendingTimeoutWorker) Sweep() (int, error) {
	if w.Timeout <= 0 {
		return 0, nil
	}
	now := time.Now
	if w.Now != nil {
		now = w.Now
	}
	cutoff := now().UTC().Add(-w.Timeout)

	rows, err := w.Orders.DB.Query(`SELECT id, created_at FROM orders WHERE status = ? AND order_type = 'asap'`, statusPending)
	if err != nil {
		return 0, fmt.Errorf("query pending orders: %w", err)
	}
	var expired []string
	for rows.Next() {
		var id string
		var createdAt time.Time
		if err := rows.Scan(&id, &createdAt); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan pending order: %w", err)
		}
		// Contract: the clock starts at createdAt.
		if !createdAt.After(cutoff) {
			expired = append(expired, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	cancelled := 0
	reason := reasonNoResponse
	for _, id := range expired {
		refunded, err := w.Orders.applyStatusChange(id, statusChange{From: statusPending, To: statusCancelled, Reason: &reason})
		switch {
		case errors.Is(err, errStatusChanged):
			continue // accepted/cancelled by someone else first — fine
		case err != nil:
			log.Printf("❌ Pending-timeout: failed to cancel order %s: %v", id, err)
			continue
		}
		cancelled++
		log.Printf("⏰ Order %s not accepted within %v — cancelled (no_response, refunded=%v)", id, w.Timeout, refunded)
		w.Orders.emitStatusChange(id, statusPending, ActorSystem, refunded)
	}
	return cancelled, nil
}

// emitStatusChange reloads the saved order and fires the status_changed
// event. Used by the worker, which (unlike the handlers) has no response to
// build anyway. A reload failure only logs: the change is already saved.
func (h *OrderHandler) emitStatusChange(orderID, previous, actor string, refunded bool) {
	order, lineItems, place, err := h.getOrderByID(orderID)
	if err != nil {
		log.Printf("⚠️ Order %s: saved status change but failed to reload for events: %v", orderID, err)
		return
	}
	resp := h.buildOrderWithItemsResponse(order, lineItems)
	resp.setPlace(place)
	h.onOrderEvent(resp, OrderEvent{Kind: OrderEventStatusChanged, PreviousStatus: previous, Actor: actor, Refunded: refunded})
}
