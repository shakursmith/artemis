package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pantheon/artemis/db"
)

// =============================================================================
// MO-029: order lifecycle tests
//
// Most tests seed orders straight into the DB with listFixture.seedOrder
// (order_test.go) so each one starts from an exact status, then drive the
// real handlers. Seeded orders are asap, 500¢, payment 'captured' via the
// 'stub' provider, created at base + N minutes (base = 2026-12-01 12:00 UTC).
// =============================================================================

var allStatuses = []string{statusPending, statusConfirmed, statusPreparing, statusReady, statusCompleted, statusCancelled}

// --- canTransition (pure) -----------------------------------------------------

// TestCanTransition_Table checks every one of the 36 (from, to) pairs against
// the contract's "Allowed transitions" table. Same-status pairs are false
// here: they're a 200 no-op handled before canTransition is consulted.
func TestCanTransition_Table(t *testing.T) {
	allowed := map[[2]string]bool{
		{statusPending, statusConfirmed}:   true,
		{statusPending, statusCancelled}:   true,
		{statusConfirmed, statusPreparing}: true,
		{statusConfirmed, statusReady}:     true,
		{statusConfirmed, statusCancelled}: true,
		{statusPreparing, statusReady}:     true,
		{statusPreparing, statusCancelled}: true,
		{statusReady, statusCompleted}:     true,
		{statusReady, statusCancelled}:     true,
	}
	for _, from := range allStatuses {
		for _, to := range allStatuses {
			want := allowed[[2]string{from, to}]
			if got := canTransition(from, to); got != want {
				t.Errorf("canTransition(%s, %s) = %v, want %v", from, to, got, want)
			}
		}
	}
	if canTransition("bogus", statusConfirmed) || canTransition(statusPending, "bogus") {
		t.Error("unknown statuses must never transition")
	}
}

// --- helpers --------------------------------------------------------------------

// putStatus calls PUT /api/order/{id}/status with a raw JSON body.
func putStatus(t *testing.T, h *OrderHandler, orderID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/api/order/"+orderID+"/status", bytes.NewBufferString(body))
	req.SetPathValue("orderId", orderID)
	w := httptest.NewRecorder()
	h.HandleUpdateOrderStatus(w, req)
	return w
}

// putCancel calls the customer PUT /api/order/{id}/cancel.
func putCancel(t *testing.T, h *OrderHandler, orderID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/api/order/"+orderID+"/cancel", nil)
	req.SetPathValue("orderId", orderID)
	w := httptest.NewRecorder()
	h.HandleCancelOrder(w, req)
	return w
}

// storedOrder reads the lifecycle columns straight from the DB.
type storedOrderRow struct {
	status, paymentStatus string
	reason, note          *string
}

func loadStoredOrder(t *testing.T, f *listFixture, id string) storedOrderRow {
	t.Helper()
	var r storedOrderRow
	if err := f.db.QueryRow(`SELECT status, payment_status, status_reason, status_note FROM orders WHERE id = ?`, id).
		Scan(&r.status, &r.paymentStatus, &r.reason, &r.note); err != nil {
		t.Fatalf("load order %s: %v", id, err)
	}
	return r
}

// countEvents counts stored SSE events (order_events) for an order. Every
// broadcast is stored there for replay, so it's a reliable "was an SSE
// event sent" check.
func countEvents(t *testing.T, f *listFixture, orderID string) int {
	t.Helper()
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM order_events WHERE order_id = ?`, orderID).Scan(&n); err != nil {
		t.Fatalf("count events: %v", err)
	}
	return n
}

// eventRecorder is an OrderEventListener that remembers what it saw.
type eventRecorder struct {
	events []OrderEvent
	orders []orderWithItemsResponse
}

func (r *eventRecorder) OnOrderEvent(o orderWithItemsResponse, e OrderEvent) {
	r.orders = append(r.orders, o)
	r.events = append(r.events, e)
}

// refundingProvider is a payment provider whose refunds can be made to fail.
type refundingProvider struct {
	failRefund bool
	refunds    []int
}

func (p *refundingProvider) CreatePaymentIntent(int, string, map[string]string) (string, error) {
	return "pi_x", nil
}
func (p *refundingProvider) CapturePayment(string) error { return nil }
func (p *refundingProvider) RefundPayment(_ string, amount int) error {
	if p.failRefund {
		return errors.New("provider down")
	}
	p.refunds = append(p.refunds, amount)
	return nil
}

// newLifecycleFixture is a listFixture whose 'stub' payments go through a
// refundingProvider and whose events are also recorded.
func newLifecycleFixture(t *testing.T) (*listFixture, *refundingProvider, *eventRecorder) {
	t.Helper()
	f := newListFixture(t)
	pay := &refundingProvider{}
	f.h.PaymentProviders["stub"] = pay
	rec := &eventRecorder{}
	f.h.AddOrderEventListener(rec)
	return f, pay, rec
}

// --- PUT /order/{id}/status: every pair ---------------------------------------------

// TestUpdateOrderStatus_EveryPair drives the handler for every (current
// status, requested status) pair: allowed → 200 with the new status,
// same → 200 unchanged, anything else → 409 INVALID_TRANSITION with
// currentStatus and the order untouched.
func TestUpdateOrderStatus_EveryPair(t *testing.T) {
	requestable := []string{statusConfirmed, statusPreparing, statusReady, statusCompleted, statusCancelled}
	for _, from := range allStatuses {
		for _, to := range requestable {
			t.Run(from+"→"+to, func(t *testing.T) {
				f, _, _ := newLifecycleFixture(t)
				f.seedOrder(t, "o1", f.customerID, from, 0, nil, 1)

				w := putStatus(t, f.h, "o1", `{"status":"`+to+`","reason":"too_busy"}`)
				switch {
				case from == to, canTransition(from, to):
					if w.Code != http.StatusOK {
						t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
					}
					if got := decodeOrder(t, w).Status; got != to {
						t.Errorf("response status = %s, want %s", got, to)
					}
					if got := loadStoredOrder(t, f, "o1").status; got != to {
						t.Errorf("stored status = %s, want %s", got, to)
					}
				default:
					expectCode(t, w, http.StatusConflict, codeInvalidTransition)
					if got := decodeErr(t, w.Body.Bytes())["currentStatus"]; got != from {
						t.Errorf("currentStatus = %v, want %s", got, from)
					}
					if got := loadStoredOrder(t, f, "o1").status; got != from {
						t.Errorf("order changed to %s on a rejected transition", got)
					}
				}
			})
		}
	}
}

func TestUpdateOrderStatus_BodyAndLookupErrors(t *testing.T) {
	f, _, _ := newLifecycleFixture(t)
	f.seedOrder(t, "o1", f.customerID, statusPending, 0, nil, 1)

	cases := []struct {
		name, orderID, body string
		status              int
		code                string
	}{
		{"malformed json", "o1", `{`, 400, codeInvalidRequest},
		{"missing status", "o1", `{}`, 400, codeInvalidStatus},
		{"pending is never requestable", "o1", `{"status":"pending"}`, 400, codeInvalidStatus},
		{"unknown status", "o1", `{"status":"shipped"}`, 400, codeInvalidStatus},
		{"unknown reason", "o1", `{"status":"cancelled","reason":"bored"}`, 400, codeInvalidReason},
		{"no_response is system only", "o1", `{"status":"cancelled","reason":"no_response"}`, 400, codeInvalidReason},
		{"note too long", "o1", `{"status":"cancelled","reason":"too_busy","note":"` + strings.Repeat("é", 201) + `"}`, 400, codeNoteTooLong},
		// Body checks come before the order lookup (contract check order).
		{"body checked before 404", "nope", `{"status":"pending"}`, 400, codeInvalidStatus},
		{"unknown order", "nope", `{"status":"confirmed"}`, 404, codeOrderNotFound},
		{"other needs a note", "o1", `{"status":"cancelled","reason":"other"}`, 422, codeNoteRequired},
		{"whitespace note counts as none", "o1", `{"status":"cancelled","reason":"other","note":"   "}`, 422, codeNoteRequired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expectCode(t, putStatus(t, f.h, tc.orderID, tc.body), tc.status, tc.code)
		})
	}
	if got := loadStoredOrder(t, f, "o1").status; got != statusPending {
		t.Errorf("rejected requests changed the order to %s", got)
	}
}

// --- reasons and notes -------------------------------------------------------------------

func TestUpdateOrderStatus_CancelStoresReasonAndNote(t *testing.T) {
	f, pay, rec := newLifecycleFixture(t)
	f.seedOrder(t, "o1", f.customerID, statusPending, 0, nil, 1)

	// 200 characters (as runes, not bytes) is exactly at the limit; the
	// surrounding whitespace is trimmed before counting.
	note := strings.Repeat("é", 200)
	w := putStatus(t, f.h, "o1", `{"status":"cancelled","reason":"item_unavailable","note":"  `+note+`  "}`)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Deprecation") != "" {
		t.Error("Deprecation header must only be set when reason is missing")
	}
	o := decodeOrder(t, w)
	if deref(o.StatusReason) != reasonItemUnavailable || deref(o.StatusNote) != note {
		t.Errorf("statusReason=%v statusNote=%v", o.StatusReason, o.StatusNote)
	}
	if o.PaymentStatus != "refunded" || len(pay.refunds) != 1 || pay.refunds[0] != 500 {
		t.Errorf("paymentStatus=%s refunds=%v, want refunded / [500]", o.PaymentStatus, pay.refunds)
	}

	// GET returns the stored values too.
	req := httptest.NewRequest(http.MethodGet, "/api/order/o1", nil)
	req.SetPathValue("orderId", "o1")
	gw := httptest.NewRecorder()
	f.h.HandleGetOrder(gw, req)
	if g := decodeOrder(t, gw); deref(g.StatusReason) != reasonItemUnavailable || deref(g.StatusNote) != note {
		t.Errorf("GET statusReason=%v statusNote=%v", g.StatusReason, g.StatusNote)
	}

	// The event hook saw a business decline with a refund.
	if len(rec.events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(rec.events))
	}
	e := rec.events[0]
	if e.Kind != OrderEventStatusChanged || e.PreviousStatus != statusPending || e.Actor != ActorBusiness || !e.Refunded {
		t.Errorf("event = %+v", e)
	}
	if deref(rec.orders[0].StatusReason) != reasonItemUnavailable {
		t.Errorf("event order carries statusReason=%v", rec.orders[0].StatusReason)
	}
	if countEvents(t, f, "o1") != 1 {
		t.Errorf("expected one SSE order_updated event stored")
	}
}

func TestUpdateOrderStatus_OtherWithNote(t *testing.T) {
	f, _, _ := newLifecycleFixture(t)
	f.seedOrder(t, "o1", f.customerID, statusReady, 0, nil, 1)
	w := putStatus(t, f.h, "o1", `{"status":"cancelled","reason":"other","note":"Power outage"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	o := decodeOrder(t, w)
	if deref(o.StatusReason) != reasonOther || deref(o.StatusNote) != "Power outage" {
		t.Errorf("statusReason=%v statusNote=%v", o.StatusReason, o.StatusNote)
	}
}

// Rollout rule: this release, a cancel without a reason still works, is
// stored as `other` with no note, and is flagged with Deprecation: true.
func TestUpdateOrderStatus_CancelWithoutReasonDefaultsToOther(t *testing.T) {
	f, _, _ := newLifecycleFixture(t)
	f.seedOrder(t, "o1", f.customerID, statusConfirmed, 0, nil, 1)
	w := putStatus(t, f.h, "o1", `{"status":"cancelled"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Deprecation") != "true" {
		t.Error("expected Deprecation: true on a reason-less cancel")
	}
	stored := loadStoredOrder(t, f, "o1")
	if stored.status != statusCancelled || deref(stored.reason) != reasonOther || stored.note != nil {
		t.Errorf("stored = %+v (reason=%v note=%v)", stored, stored.reason, stored.note)
	}
}

// Reasons on non-cancel transitions are validated but never stored.
func TestUpdateOrderStatus_ReasonNotStoredForNonCancel(t *testing.T) {
	f, _, _ := newLifecycleFixture(t)
	f.seedOrder(t, "o1", f.customerID, statusPending, 0, nil, 1)
	w := putStatus(t, f.h, "o1", `{"status":"confirmed","reason":"too_busy","note":"hi"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	o := decodeOrder(t, w)
	if o.StatusReason != nil || o.StatusNote != nil {
		t.Errorf("non-cancel stored reason=%v note=%v", o.StatusReason, o.StatusNote)
	}
	// And both keys are present as null in the JSON (always sent).
	var raw map[string]any
	json.Unmarshal(w.Body.Bytes(), &raw)
	for _, k := range []string{"statusReason", "statusNote", "customerFirstName"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("response is missing %q", k)
		}
	}
}

// --- idempotency --------------------------------------------------------------------------

// Re-sending the current status is a 200 no-op: no refund, no event, and a
// different reason/note in the body doesn't overwrite the stored ones.
func TestUpdateOrderStatus_SameStatusIsNoOp(t *testing.T) {
	f, pay, rec := newLifecycleFixture(t)
	f.seedOrder(t, "o1", f.customerID, statusPending, 0, nil, 1)
	if w := putStatus(t, f.h, "o1", `{"status":"cancelled","reason":"too_busy"}`); w.Code != 200 {
		t.Fatalf("first cancel: %d %s", w.Code, w.Body.String())
	}
	before := loadStoredOrder(t, f, "o1")

	w := putStatus(t, f.h, "o1", `{"status":"cancelled","reason":"closing_soon","note":"again"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 no-op, got %d: %s", w.Code, w.Body.String())
	}
	after := loadStoredOrder(t, f, "o1")
	if deref(after.reason) != deref(before.reason) || after.note != nil {
		t.Errorf("no-op changed reason/note: %v / %v", after.reason, after.note)
	}
	if len(pay.refunds) != 1 {
		t.Errorf("no-op refunded again: %v", pay.refunds)
	}
	if len(rec.events) != 1 || countEvents(t, f, "o1") != 1 {
		t.Errorf("no-op emitted an event (listener=%d sse=%d)", len(rec.events), countEvents(t, f, "o1"))
	}
}

// --- refund failure ------------------------------------------------------------------------

// A failed refund leaves the order exactly as it was (status + payment) and
// emits nothing. Contract: 500 (see PR notes on 500 vs 502).
func TestUpdateOrderStatus_RefundFailureLeavesOrderUncancelled(t *testing.T) {
	f, pay, rec := newLifecycleFixture(t)
	pay.failRefund = true
	f.seedOrder(t, "o1", f.customerID, statusConfirmed, 0, nil, 1)

	w := putStatus(t, f.h, "o1", `{"status":"cancelled","reason":"kitchen_issue"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", w.Code, w.Body.String())
	}
	stored := loadStoredOrder(t, f, "o1")
	if stored.status != statusConfirmed || stored.paymentStatus != "captured" || stored.reason != nil {
		t.Errorf("order changed despite refund failure: %+v", stored)
	}
	if len(rec.events) != 0 || countEvents(t, f, "o1") != 0 {
		t.Error("refund failure must not emit events")
	}
}

func TestCancelOrder_RefundFailureLeavesOrderUncancelled(t *testing.T) {
	f, pay, _ := newLifecycleFixture(t)
	pay.failRefund = true
	f.seedOrder(t, "o1", f.customerID, statusPending, 0, nil, 1)
	if w := putCancel(t, f.h, "o1"); w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", w.Code, w.Body.String())
	}
	if s := loadStoredOrder(t, f, "o1"); s.status != statusPending || s.paymentStatus != "captured" {
		t.Errorf("order changed despite refund failure: %+v", s)
	}
}

// --- customer cancel -------------------------------------------------------------------------

func TestCancelOrder_RecordsCustomerRequest(t *testing.T) {
	f, pay, rec := newLifecycleFixture(t)
	f.seedOrder(t, "o1", f.customerID, statusConfirmed, 0, nil, 1)
	w := putCancel(t, f.h, "o1")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	o := decodeOrder(t, w)
	if o.Status != statusCancelled || deref(o.StatusReason) != reasonCustomerRequest || o.StatusNote != nil {
		t.Errorf("status=%s reason=%v note=%v", o.Status, o.StatusReason, o.StatusNote)
	}
	if o.PaymentStatus != "refunded" || len(pay.refunds) != 1 {
		t.Errorf("paymentStatus=%s refunds=%v", o.PaymentStatus, pay.refunds)
	}
	if len(rec.events) != 1 || rec.events[0].Actor != ActorCustomer || rec.events[0].PreviousStatus != statusConfirmed {
		t.Errorf("events = %+v", rec.events)
	}
}

// The customer can cancel only pending/confirmed orders; everything else
// (including an already-cancelled order) is 400 INVALID_TRANSITION.
func TestCancelOrder_RejectedStatuses(t *testing.T) {
	for _, from := range []string{statusPreparing, statusReady, statusCompleted, statusCancelled} {
		t.Run(from, func(t *testing.T) {
			f, _, _ := newLifecycleFixture(t)
			f.seedOrder(t, "o1", f.customerID, from, 0, nil, 1)
			w := putCancel(t, f.h, "o1")
			expectCode(t, w, http.StatusBadRequest, codeInvalidTransition)
			if got := decodeErr(t, w.Body.Bytes())["currentStatus"]; got != from {
				t.Errorf("currentStatus = %v, want %s", got, from)
			}
		})
	}
	f, _, _ := newLifecycleFixture(t)
	expectCode(t, putCancel(t, f.h, "missing"), http.StatusNotFound, codeOrderNotFound)
}

// --- race guard ----------------------------------------------------------------------------

// applyStatusChange only writes when the order still has the status we read.
// If it moved on, nothing is written and nothing is refunded.
func TestApplyStatusChange_StaleFromIsRejected(t *testing.T) {
	f, pay, _ := newLifecycleFixture(t)
	f.seedOrder(t, "o1", f.customerID, statusConfirmed, 0, nil, 1)
	reason := reasonNoResponse
	_, err := f.h.applyStatusChange("o1", statusChange{From: statusPending, To: statusCancelled, Reason: &reason})
	if !errors.Is(err, errStatusChanged) {
		t.Fatalf("expected errStatusChanged, got %v", err)
	}
	if len(pay.refunds) != 0 || loadStoredOrder(t, f, "o1").status != statusConfirmed {
		t.Error("stale change must not refund or write")
	}
}

// --- event hook ------------------------------------------------------------------------------

// A panicking listener is contained: the request still succeeds and later
// listeners still run.
func TestOnOrderEvent_PanickingListenerIsContained(t *testing.T) {
	f := newListFixture(t)
	f.h.AddOrderEventListener(OrderEventListenerFunc(func(orderWithItemsResponse, OrderEvent) { panic("boom") }))
	rec := &eventRecorder{}
	f.h.AddOrderEventListener(rec)
	f.seedOrder(t, "o1", f.customerID, statusPending, 0, nil, 1)
	if w := putStatus(t, f.h, "o1", `{"status":"confirmed"}`); w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if len(rec.events) != 1 {
		t.Errorf("listener after the panicking one didn't run")
	}
}

// --- auto-accept -----------------------------------------------------------------------------

func TestCreateOrder_AutoAccept(t *testing.T) {
	for _, on := range []bool{false, true} {
		name := "off"
		if on {
			name = "on"
		}
		t.Run(name, func(t *testing.T) {
			f := newOrderFixture(t)
			rec := &eventRecorder{}
			f.orders.AddOrderEventListener(rec)
			if on {
				mustExec(t, f.db, `UPDATE locations SET auto_accept_orders = 1 WHERE id = ?`, f.locationID)
			}
			f.addLine(t, f.latteID, 1)
			q := f.quote(t)
			w := f.place(t, map[string]any{"quoteId": q.QuoteID})
			if w.Code != http.StatusCreated {
				t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
			}
			o := decodeOrder(t, w)
			want := statusPending
			if on {
				want = statusConfirmed
			}
			if o.Status != want {
				t.Errorf("status = %s, want %s", o.Status, want)
			}
			// Customer name comes back on the create response too.
			if deref(o.CustomerFirstName) != "Quinn" {
				t.Errorf("customerFirstName = %v, want Quinn", o.CustomerFirstName)
			}
			if len(rec.events) != 1 || rec.events[0].Kind != OrderEventCreated || rec.events[0].AutoAccepted != on {
				t.Errorf("events = %+v", rec.events)
			}
			// SSE sends new_order either way.
			var eventType string
			f.db.QueryRow(`SELECT event_type FROM order_events WHERE order_id = ?`, o.ID).Scan(&eventType)
			if eventType != "new_order" {
				t.Errorf("SSE event = %q, want new_order", eventType)
			}
		})
	}
}

// --- pending timeout worker -------------------------------------------------------------------

// The worker cancels asap orders pending longer than the timeout and leaves
// everything else alone: fresh asap orders, order-ahead orders, and orders
// that were already accepted.
func TestPendingTimeoutWorker_Sweep(t *testing.T) {
	f, pay, rec := newLifecycleFixture(t)
	pickup := f.base.Add(3 * time.Hour)
	f.seedOrder(t, "asap-old", f.customerID, statusPending, 0, nil, 1)       // created 12:00
	f.seedOrder(t, "asap-edge", f.customerID, statusPending, 5, nil, 1)      // created 12:05, exactly at cutoff
	f.seedOrder(t, "asap-fresh", f.customerID, statusPending, 9, nil, 1)     // created 12:09
	f.seedOrder(t, "ahead-old", f.customerID, statusPending, 0, &pickup, 1)  // order-ahead
	f.seedOrder(t, "accepted-old", f.customerID, statusConfirmed, 0, nil, 1) // already accepted

	clock := f.base.Add(15 * time.Minute) // 12:15 → cutoff 12:05
	worker := &PendingTimeoutWorker{Orders: f.h, Timeout: 10 * time.Minute, Now: func() time.Time { return clock }}

	n, err := worker.Sweep()
	if err != nil || n != 2 {
		t.Fatalf("Sweep() = %d, %v; want 2 cancelled", n, err)
	}
	for _, id := range []string{"asap-old", "asap-edge"} {
		s := loadStoredOrder(t, f, id)
		if s.status != statusCancelled || deref(s.reason) != reasonNoResponse || s.note != nil || s.paymentStatus != "refunded" {
			t.Errorf("%s: %+v reason=%v", id, s, s.reason)
		}
		if countEvents(t, f, id) != 1 {
			t.Errorf("%s: expected SSE order_updated", id)
		}
	}
	for id, want := range map[string]string{"asap-fresh": statusPending, "ahead-old": statusPending, "accepted-old": statusConfirmed} {
		if got := loadStoredOrder(t, f, id).status; got != want {
			t.Errorf("%s: status = %s, want %s", id, got, want)
		}
	}
	if len(pay.refunds) != 2 {
		t.Errorf("refunds = %v, want 2", pay.refunds)
	}
	for _, e := range rec.events {
		if e.Actor != ActorSystem || e.PreviousStatus != statusPending || !e.Refunded {
			t.Errorf("worker event = %+v", e)
		}
	}

	// Running again doesn't double-process anything.
	if n, _ := worker.Sweep(); n != 0 {
		t.Errorf("second sweep cancelled %d, want 0", n)
	}
	if len(pay.refunds) != 2 {
		t.Errorf("second sweep refunded again: %v", pay.refunds)
	}

	// Later, the fresh one expires too.
	clock = f.base.Add(20 * time.Minute)
	if n, _ := worker.Sweep(); n != 1 {
		t.Errorf("third sweep cancelled %d, want 1 (asap-fresh)", n)
	}
}

// A failed refund leaves the order pending so the next sweep retries it.
func TestPendingTimeoutWorker_RefundFailureRetries(t *testing.T) {
	f, pay, _ := newLifecycleFixture(t)
	pay.failRefund = true
	f.seedOrder(t, "o1", f.customerID, statusPending, 0, nil, 1)
	worker := &PendingTimeoutWorker{Orders: f.h, Timeout: time.Minute, Now: func() time.Time { return f.base.Add(time.Hour) }}

	if n, _ := worker.Sweep(); n != 0 {
		t.Fatalf("cancelled %d despite refund failure", n)
	}
	if s := loadStoredOrder(t, f, "o1"); s.status != statusPending {
		t.Fatalf("status = %s, want pending", s.status)
	}
	pay.failRefund = false
	if n, _ := worker.Sweep(); n != 1 {
		t.Errorf("retry cancelled %d, want 1", n)
	}
}

// Timeout 0 disables the worker entirely.
func TestPendingTimeoutWorker_DisabledWhenZero(t *testing.T) {
	f, _, _ := newLifecycleFixture(t)
	f.seedOrder(t, "o1", f.customerID, statusPending, 0, nil, 1)
	worker := &PendingTimeoutWorker{Orders: f.h, Timeout: 0, Now: func() time.Time { return f.base.Add(24 * time.Hour) }}
	if n, _ := worker.Sweep(); n != 0 || loadStoredOrder(t, f, "o1").status != statusPending {
		t.Error("timeout 0 must not cancel anything")
	}
}

// Run ticks on the injected interval and stops when the context ends.
func TestPendingTimeoutWorker_RunTicks(t *testing.T) {
	f, _, _ := newLifecycleFixture(t)
	f.seedOrder(t, "o1", f.customerID, statusPending, 0, nil, 1)
	worker := &PendingTimeoutWorker{Orders: f.h, Timeout: time.Minute, Interval: 5 * time.Millisecond,
		Now: func() time.Time { return f.base.Add(time.Hour) }}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { worker.Run(ctx); close(done) }()

	deadline := time.Now().Add(2 * time.Second)
	for loadStoredOrder(t, f, "o1").status != statusCancelled {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("worker never cancelled the expired order")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run didn't return after cancel")
	}
}

func TestOrderAcceptTimeoutFromEnv(t *testing.T) {
	cases := map[string]time.Duration{
		"":    DefaultOrderAcceptTimeout,
		"0":   0,
		"5":   5 * time.Minute,
		" 7 ": 7 * time.Minute,
		"-1":  DefaultOrderAcceptTimeout,
		"abc": DefaultOrderAcceptTimeout,
	}
	for raw, want := range cases {
		got := OrderAcceptTimeoutFromEnv(func(string) string { return raw })
		if got != want {
			t.Errorf("%q → %v, want %v", raw, got, want)
		}
	}
}

// --- customer first name -------------------------------------------------------------------------

// customerFirstName is on the single, customer-list and location-list
// responses; null when the customer blocked this business or has no name.
func TestOrders_CustomerFirstName(t *testing.T) {
	f := newListFixture(t) // customer "Robin", other customer "Sam"
	blankID := "blank-customer"
	mustExec(t, f.db, `INSERT INTO customers (id, first_name) VALUES (?, '   ')`, blankID)
	// Sam blocked this business (and some other one). The sharing level
	// itself doesn't matter: every level includes the first name.
	if _, err := db.UpdateCustomerSharingSettings(f.db, f.otherID, "full", []string{"other-biz", f.businessID}); err != nil {
		t.Fatalf("sharing settings: %v", err)
	}
	// Robin has settings too, but nothing blocked (and the minimal level).
	if _, err := db.UpdateCustomerSharingSettings(f.db, f.customerID, "minimal", []string{"other-biz"}); err != nil {
		t.Fatalf("sharing settings: %v", err)
	}
	f.seedOrder(t, "robin", f.customerID, statusPending, 0, nil, 1)
	f.seedOrder(t, "sam", f.otherID, statusPending, 1, nil, 1)
	f.seedOrder(t, "blank", blankID, statusPending, 2, nil, 1)
	// deref renders nil as "<nil>".
	want := map[string]string{"robin": "Robin", "sam": "<nil>", "blank": "<nil>"}

	// Location list (kiosk).
	req := httptest.NewRequest(http.MethodGet, "/api/location/"+f.locationID+"/orders", nil)
	req.SetPathValue("locationId", f.locationID)
	w := httptest.NewRecorder()
	f.h.HandleListLocationOrders(w, req)
	var list []orderWithItemsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v (%s)", err, w.Body.String())
	}
	if len(list) != 3 {
		t.Fatalf("expected 3 orders, got %d", len(list))
	}
	for _, o := range list {
		if got := deref(o.CustomerFirstName); got != want[o.ID] {
			t.Errorf("location list %s: customerFirstName = %q, want %q", o.ID, got, want[o.ID])
		}
	}

	// Single order.
	for id, name := range want {
		req := httptest.NewRequest(http.MethodGet, "/api/order/"+id, nil)
		req.SetPathValue("orderId", id)
		w := httptest.NewRecorder()
		f.h.HandleGetOrder(w, req)
		if got := deref(decodeOrder(t, w).CustomerFirstName); got != name {
			t.Errorf("GET %s: customerFirstName = %q, want %q", id, got, name)
		}
	}

	// Customer list.
	_, robinOrders := f.listArray(t, "")
	if len(robinOrders) != 1 || deref(robinOrders[0].CustomerFirstName) != "Robin" {
		t.Errorf("customer list: %+v", robinOrders)
	}
}

// A malformed blocked_businesses value must not break order queries.
func TestOrders_CustomerFirstNameMalformedSharingJSON(t *testing.T) {
	f := newListFixture(t)
	mustExec(t, f.db, `UPDATE customer_sharing_settings SET blocked_businesses = 'not json' WHERE customer_id = ?`, f.customerID)
	f.seedOrder(t, "o1", f.customerID, statusPending, 0, nil, 1)
	req := httptest.NewRequest(http.MethodGet, "/api/order/o1", nil)
	req.SetPathValue("orderId", "o1")
	w := httptest.NewRecorder()
	f.h.HandleGetOrder(w, req)
	if w.Code != http.StatusOK || deref(decodeOrder(t, w).CustomerFirstName) != "Robin" {
		t.Errorf("got %d %s", w.Code, w.Body.String())
	}
}

// --- pickup settings: autoAcceptOrders --------------------------------------------------------------

func TestPickupSettings_AutoAcceptOrders(t *testing.T) {
	database, err := db.InitDB("file:memdb?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	business, _ := db.CreateBusiness(database, "Cafe", nil)
	location, _ := db.CreateLocation(database, business.ID, "Main", nil)
	h := NewPickupHandler(database)

	get := func() map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.SetPathValue("locationId", location.ID)
		w := httptest.NewRecorder()
		h.HandleGetPickupSettings(w, req)
		var m map[string]any
		json.Unmarshal(w.Body.Bytes(), &m)
		return m
	}
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/", bytes.NewBufferString(body))
		req.SetPathValue("locationId", location.ID)
		w := httptest.NewRecorder()
		h.HandleUpdatePickupSettings(w, req)
		return w
	}
	base := `"busyModeEnabled":false,"busyBufferMinutes":10,"pickupPausedUntil":null`

	// Default: present and false, alongside the MO-010 fields.
	if m := get(); m["autoAcceptOrders"] != false || m["busyBufferMinutes"] != float64(10) {
		t.Fatalf("default GET = %v", m)
	}
	// Turn it on.
	if w := put(`{` + base + `,"autoAcceptOrders":true}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"autoAcceptOrders":true`) {
		t.Fatalf("PUT on: %d %s", w.Code, w.Body.String())
	}
	// Omitting it keeps the stored value (older clients don't reset it).
	if w := put(`{` + base + `}`); w.Code != 200 {
		t.Fatalf("PUT without field: %d %s", w.Code, w.Body.String())
	}
	if m := get(); m["autoAcceptOrders"] != true {
		t.Errorf("omitted autoAcceptOrders reset the value: %v", m)
	}
	// Non-boolean values are rejected and don't change anything.
	for _, bad := range []string{`"yes"`, `null`, `1`} {
		if w := put(`{` + base + `,"autoAcceptOrders":` + bad + `}`); w.Code != 400 {
			t.Errorf("autoAcceptOrders=%s: expected 400, got %d", bad, w.Code)
		}
	}
	if m := get(); m["autoAcceptOrders"] != true {
		t.Errorf("rejected PUT changed the value: %v", m)
	}
	// Turn it off again.
	put(`{` + base + `,"autoAcceptOrders":false}`)
	if m := get(); m["autoAcceptOrders"] != false {
		t.Errorf("PUT false didn't stick: %v", m)
	}
}
