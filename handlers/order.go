package handlers

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/pantheon/artemis/db"
	"github.com/pantheon/artemis/pickup"
	"github.com/pantheon/artemis/tax"
)

// OrderHandler handles all order-related HTTP requests.
type OrderHandler struct {
	DB        *sql.DB
	SSEBroker *SSEBroker
	// PaymentProviders are looked up by the request's paymentProvider name
	// first; names not in the map fall back to GetPaymentProvider. Tests put
	// a recording provider here to check the charged amount.
	PaymentProviders map[string]PaymentProvider
	// Tax prices carts on the deprecated no-quoteId path (it builds a fresh
	// quote internally) and records Stripe tax transactions after payment.
	// Defaults to the manual provider; main.go should set it to the same
	// provider the quote handler uses.
	Tax tax.TaxProvider
	// now is overridable in tests (quote expiry, pickup validation and
	// estimatedReadyAt); nil means time.Now.
	now func() time.Time
	// listeners get every order create / status change (MO-029). The SSE
	// listener is registered by NewOrderHandler; MO-030 adds push via
	// AddOrderEventListener. See order_lifecycle.go.
	listeners []OrderEventListener
}

// NewOrderHandler creates a new order handler instance.
func NewOrderHandler(database *sql.DB) *OrderHandler {
	h := &OrderHandler{
		DB:        database,
		SSEBroker: NewSSEBroker(),
		PaymentProviders: map[string]PaymentProvider{
			"stub": NewStubProvider(),
		},
		Tax: tax.NewManualRateProvider(),
		now: time.Now,
	}
	// Kiosk SSE stream: same events as before MO-029, now via the hook.
	h.AddOrderEventListener(sseOrderListener{h: h})
	return h
}

// clock returns the current time (overridable in tests).
func (h *OrderHandler) clock() time.Time {
	if h.now == nil {
		return time.Now()
	}
	return h.now()
}

// taxProvider returns the configured TaxProvider, defaulting to manual.
func (h *OrderHandler) taxProvider() tax.TaxProvider {
	if h.Tax == nil {
		return tax.NewManualRateProvider()
	}
	return h.Tax
}

// paymentProvider resolves a payment provider by name: the handler's own map
// first (so tests / future wiring can inject one), then the global factory.
func (h *OrderHandler) paymentProvider(name string) (PaymentProvider, error) {
	if p, ok := h.PaymentProviders[name]; ok && p != nil {
		return p, nil
	}
	return GetPaymentProvider(name)
}

// TaxTransactionRecorder is implemented by tax providers that must be told
// when a sale is final (Stripe Tax: "create a tax transaction from a
// calculation", reference = order ID, so the sale is included in filings).
// The manual provider doesn't implement it, so recording is a no-op there.
type TaxTransactionRecorder interface {
	RecordTransaction(ctx context.Context, calculationID, reference string) error
}

// Order-creation error codes (contracts/cart-checkout.yaml, "Error codes").
// Shared codes (INVALID_REQUEST, CART_NOT_FOUND, CART_EMPTY, …) are declared
// in checkout_quote.go.
const (
	codeTipInvalid        = "TIP_INVALID"
	codeQuoteCartMismatch = "QUOTE_CART_MISMATCH"
	codeQuoteStale        = "QUOTE_STALE"
	codeQuoteAlreadyUsed  = "QUOTE_ALREADY_USED"
)

// orderWithItemsResponse is the API response shape for an order with nested
// line items (OrderWithItems in the contract). The kiosk live-order list and
// SSE events use the same shape, so they show the tip too.
type orderWithItemsResponse struct {
	ID                  string                  `json:"id"`
	CustomerID          string                  `json:"customerId"`
	BusinessID          string                  `json:"businessId"`
	LocationID          string                  `json:"locationId"`
	OrderType           string                  `json:"orderType"`
	RequestedPickupTime *string                 `json:"requestedPickupTime,omitempty"`
	EstimatedReadyAt    *string                 `json:"estimatedReadyAt"` // asap only, null otherwise (MO-010)
	Status              string                  `json:"status"`
	// StatusReason / StatusNote say why an order was cancelled (MO-028).
	// Both are always sent and are null unless status is cancelled.
	StatusReason *string `json:"statusReason"`
	StatusNote   *string `json:"statusNote"`
	// CustomerFirstName is joined from customers at read time (MO-028).
	// null when the customer blocked sharing with this business or has no
	// name; the UI shows "Guest".
	CustomerFirstName  *string `json:"customerFirstName"`
	SubtotalMinorUnits int     `json:"subtotalMinorUnits"`
	TaxMinorUnits       int                     `json:"taxMinorUnits"`
	TaxBreakdown        []taxBreakdownEntryResp `json:"taxBreakdown"`
	TaxProvider         *string                 `json:"taxProvider"`
	FeesMinorUnits      int                     `json:"feesMinorUnits"`
	TipMinorUnits       int                     `json:"tipMinorUnits"`
	TotalMinorUnits     int                     `json:"totalMinorUnits"`
	CurrencyCode        string                  `json:"currencyCode"`
	PaymentProvider     string                  `json:"paymentProvider"`
	PaymentIntentID     string                  `json:"paymentIntentId"`
	PaymentStatus       string                  `json:"paymentStatus"`
	CreatedAt           string                  `json:"createdAt"`
	UpdatedAt           string                  `json:"updatedAt"`
	// StatusUpdatedAt is when the order last changed (MO-024). It's the same
	// value as updatedAt; the Orders screen uses it for "Ready 5 min ago".
	StatusUpdatedAt string `json:"statusUpdatedAt"`
	// Shop / location names come from a LEFT JOIN on businesses + locations
	// (MO-024) so a client can render a summary card without extra fetches.
	// A deleted business/location gives "" names and a null address.
	BusinessName    string  `json:"businessName"`
	LocationName    string  `json:"locationName"`
	LocationAddress *string `json:"locationAddress"` // one formatted line, nullable
	// ItemCount is the sum of line quantities (2 lattes + 1 muffin = 3).
	ItemCount int                 `json:"itemCount"`
	LineItems []orderLineItemResp `json:"lineItems"`
}

// orderLineItemResp is the API response shape for an order line item.
type orderLineItemResp struct {
	ID                      string              `json:"id"`
	OrderID                 string              `json:"orderId"`
	ItemID                  string              `json:"itemId"`
	ItemName                string              `json:"itemName"`
	ItemPriceMinorUnits     int                 `json:"itemPriceMinorUnits"`
	Quantity                int                 `json:"quantity"`
	Modifiers               []orderModifierResp `json:"modifiers"`
	LineItemTotalMinorUnits int                 `json:"lineItemTotalMinorUnits"`
	CreatedAt               string              `json:"createdAt"`
}

// orderModifierResp is the API response shape for an order modifier.
type orderModifierResp struct {
	ModifierID                string `json:"modifierId"`
	ModifierName              string `json:"modifierName"`
	PriceAdjustmentMinorUnits int    `json:"priceAdjustmentMinorUnits"`
}

// createOrderRequest is CreateOrderRequest from the contract.
type createOrderRequest struct {
	CartID              string  `json:"cartId"`
	LocationID          string  `json:"locationId"`
	OrderType           string  `json:"orderType"`
	RequestedPickupTime *string `json:"requestedPickupTime,omitempty"`
	PaymentProvider     string  `json:"paymentProvider"`
	PaymentIntentID     *string `json:"paymentIntentId,omitempty"`
	// QuoteID is optional for one release (deprecated when omitted).
	QuoteID *string `json:"quoteId,omitempty"`
	// TipMinorUnits is decoded as a json.Number so a non-integer tip (1.5)
	// becomes 400 TIP_INVALID instead of a generic "invalid body".
	TipMinorUnits *json.Number `json:"tipMinorUnits,omitempty"`
}

// parseTip validates the tip's shape: absent = 0, otherwise a non-negative
// integer. The upper bound needs the subtotal and is checked after the quote.
func parseTip(n *json.Number) (int, bool) {
	if n == nil {
		return 0, true
	}
	v, err := n.Int64()
	if err != nil || v < 0 || v > 1<<31 {
		return 0, false
	}
	return int(v), true
}

// maxTipFor is the contract's tip limit: max(subtotal, $100.00).
func maxTipFor(subtotal int) int {
	return max(subtotal, minMaxTipMinor)
}

// storedQuote is a checkout_quotes row, decoded.
type storedQuote struct {
	ID                       string
	CartID                   string
	LocationID               string
	CartFingerprint          string
	CurrencyCode             string
	SubtotalMinorUnits       int
	TaxMinorUnits            int
	FeesMinorUnits           int
	TotalBeforeTipMinorUnits int
	Lines                    []quoteLineResp
	TaxBreakdown             []taxBreakdownEntryResp
	TaxProvider              string
	CalculationID            string
	ExpiresAt                time.Time
	UsedAt                   *time.Time
}

// orderError is a coded HTTP error produced by one of the create-order steps.
type orderError struct {
	status int
	code   string // "" = plain {"error": msg} (e.g. 500s, the legacy pickup-time 400)
	msg    string
	extra  map[string]any
}

func (e *orderError) write(w http.ResponseWriter) {
	if e.code == "" {
		writeError(w, e.status, e.msg)
		return
	}
	writeCodedError(w, e.status, e.code, e.msg, e.extra)
}

// HandleCreateOrder creates an order from a cart and charges for it.
// POST /api/orders
//
// The order is priced from a checkout quote (POST /api/cart/{cartId}/quote):
// subtotal, tax, breakdown and fees come from the quote, and
//
//	totalMinorUnits = quote.totalBeforeTipMinorUnits + tipMinorUnits
//
// is exactly what the payment intent is created for. Checks follow the
// contract's "Check order on POST /orders"; the first failure wins:
//
//  1. request shape          → 400 INVALID_REQUEST / TIP_INVALID (negative,
//     not an integer) / plain 400 for a bad requestedPickupTime
//  2. cart                   → 404 CART_NOT_FOUND, 422 CART_EMPTY
//  3. quote                  → 400 QUOTE_CART_MISMATCH, 409 QUOTE_STALE,
//     409 QUOTE_ALREADY_USED; then the tip upper bound → 400 TIP_INVALID
//     (deprecated no-quoteId path: 409 CART_HAS_UNAVAILABLE_ITEMS, 502 TAX_UNAVAILABLE)
//  4. payment, persist, mark the quote used, clear the cart
//
// Nothing is charged and the quote is not consumed when steps 1–3 fail.
func (h *OrderHandler) HandleCreateOrder(w http.ResponseWriter, r *http.Request) {
	// --- 1. Request shape ---------------------------------------------------
	var req createOrderRequest
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil {
		writeCodedError(w, http.StatusBadRequest, codeInvalidRequest, "Invalid request body", nil)
		return
	}

	if req.CartID == "" || req.LocationID == "" || req.OrderType == "" || req.PaymentProvider == "" {
		writeCodedError(w, http.StatusBadRequest, codeInvalidRequest, "cartId, locationId, orderType, and paymentProvider are required", nil)
		return
	}
	if req.OrderType != "order-ahead" && req.OrderType != "asap" {
		writeCodedError(w, http.StatusBadRequest, codeInvalidRequest, "orderType must be 'order-ahead' or 'asap'", nil)
		return
	}

	// requestedPickupTime: required and RFC 3339 for order-ahead (plain 400,
	// no code — unchanged from before), ignored for asap per the contract.
	var requestedPickupTime *time.Time
	if req.OrderType == "order-ahead" {
		if req.RequestedPickupTime == nil {
			writeError(w, http.StatusBadRequest, "requestedPickupTime is required for order-ahead orders")
			return
		}
		t, err := time.Parse(time.RFC3339, *req.RequestedPickupTime)
		if err != nil {
			writeError(w, http.StatusBadRequest, "Invalid requestedPickupTime format, must be RFC3339")
			return
		}
		// Store in UTC: the response layout appends a literal "Z", so an
		// offset time would otherwise be echoed back with the wrong instant.
		t = t.UTC()
		requestedPickupTime = &t
	}

	provider, err := h.paymentProvider(req.PaymentProvider)
	if err != nil {
		writeCodedError(w, http.StatusBadRequest, codeInvalidRequest, fmt.Sprintf("Invalid payment provider: %v", err), nil)
		return
	}

	tip, ok := parseTip(req.TipMinorUnits)
	if !ok {
		writeCodedError(w, http.StatusBadRequest, codeTipInvalid, "tipMinorUnits must be a non-negative integer", nil)
		return
	}

	quoteID := ""
	if req.QuoteID != nil {
		quoteID = strings.TrimSpace(*req.QuoteID)
	}

	// Double submit: the first order deleted the cart (and with it the quote
	// row, via ON DELETE CASCADE), so the cart check below would say 404.
	// orders.quote_id remembers which quotes were spent, so answer with the
	// precise QUOTE_ALREADY_USED instead.
	if quoteID != "" {
		if used, err := h.orderExistsForQuote(quoteID); err != nil {
			log.Printf("❌ Failed to check quote usage: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to create order")
			return
		} else if used {
			writeCodedError(w, http.StatusConflict, codeQuoteAlreadyUsed, "An order was already placed with this quote", nil)
			return
		}
	}

	// --- 2. Cart --------------------------------------------------------------
	carts := NewCartHandler(h.DB)
	cart, err := carts.getCartByID(req.CartID)
	if err != nil {
		if isNotFound(err) {
			writeCodedError(w, http.StatusNotFound, codeCartNotFound, "Cart not found", nil)
			return
		}
		log.Printf("❌ Failed to get cart: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to get cart")
		return
	}
	lines, err := carts.getLineItemsByCartID(cart.ID)
	if err != nil {
		log.Printf("❌ Failed to get cart line items: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to get cart line items")
		return
	}
	if len(lines) == 0 {
		writeCodedError(w, http.StatusUnprocessableEntity, codeCartEmpty, "Cart is empty", nil)
		return
	}
	categories, err := lineTaxCategories(h.DB, cart.ID)
	if err != nil {
		log.Printf("❌ Failed to load cart tax categories: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to get cart line items")
		return
	}

	// --- 3. Quote -------------------------------------------------------------
	var quote *storedQuote
	var qerr *orderError
	if quoteID != "" {
		quote, qerr = h.loadAndCheckQuote(quoteID, cart.ID, req.LocationID, lines, categories)
	} else {
		// Deprecated path (one release): price the cart now with the same
		// TaxProvider and rounding as a real quote. The header lets us find
		// old clients in logs.
		w.Header().Set("Deprecation", "true")
		log.Printf("⚠️ DEPRECATED: POST /api/orders without quoteId (cart %s) — building a quote server-side", cart.ID)
		quote, qerr = h.quoteCartNow(r.Context(), cart, req.LocationID, lines, categories)
	}
	if qerr != nil {
		qerr.write(w)
		return
	}

	if maxTip := maxTipFor(quote.SubtotalMinorUnits); tip > maxTip {
		writeCodedError(w, http.StatusBadRequest, codeTipInvalid,
			fmt.Sprintf("tipMinorUnits must be between 0 and %d", maxTip), nil)
		return
	}

	// The only place the charged amount is computed. Everything else in it
	// (subtotal + tax + fees) was fixed by the quote.
	total := quote.TotalBeforeTipMinorUnits + tip

	// Pickup validation (contracts/cart-checkout.yaml "Pickup Validation on
	// Create Order", MO-010). Runs after the plain-400 request checks above
	// but BEFORE claimQuote and any payment call: a 409/422 means nothing was
	// charged, the quote is still usable, and the cart is untouched.
	estimatedReadyAt, ok := h.validatePickup(w, cart.ID, req.LocationID, req.OrderType, requestedPickupTime)
	if !ok {
		return
	}

	// Auto-accept (MO-028): with locations.auto_accept_orders on, the order
	// skips pending and starts as confirmed (asap and order-ahead alike).
	// Read once, at creation; flipping the setting later doesn't touch
	// existing orders. If the read fails we fall back to pending — the safe
	// default, since staff can still accept by hand.
	initialStatus := statusPending
	autoAccept, err := loadAutoAccept(h.DB, req.LocationID)
	if err != nil {
		log.Printf("⚠️ Failed to read auto-accept for location %s, creating order as pending: %v", req.LocationID, err)
	} else if autoAccept {
		initialStatus = statusConfirmed
	}

	// --- 4. Payment -------------------------------------------------------------
	// Claim the quote atomically BEFORE charging, so two concurrent submits
	// can't both pay. If anything after this fails, the claim is released so
	// the customer can retry with the same quote (contract: a failed request
	// never consumes the quote).
	claimed, err := h.claimQuote(quote.ID)
	if err != nil {
		log.Printf("❌ Failed to claim quote %s: %v", quote.ID, err)
		writeError(w, http.StatusInternalServerError, "Failed to create order")
		return
	}
	if !claimed {
		writeCodedError(w, http.StatusConflict, codeQuoteAlreadyUsed, "An order was already placed with this quote", nil)
		return
	}

	var paymentIntentID string
	if req.PaymentIntentID != nil && *req.PaymentIntentID != "" {
		paymentIntentID = *req.PaymentIntentID
	} else {
		metadata := map[string]string{
			"cart_id":     cart.ID,
			"customer_id": cart.CustomerID,
			"business_id": cart.BusinessID,
			"quote_id":    quote.ID,
		}
		paymentIntentID, err = provider.CreatePaymentIntent(total, quote.CurrencyCode, metadata)
		if err != nil {
			log.Printf("❌ Failed to create payment intent: %v", err)
			h.releaseQuote(quote.ID)
			writeError(w, http.StatusBadRequest, "Payment failed")
			return
		}
	}
	if err := provider.CapturePayment(paymentIntentID); err != nil {
		log.Printf("❌ Failed to capture payment: %v", err)
		h.releaseQuote(quote.ID)
		writeError(w, http.StatusBadRequest, "Payment failed")
		return
	}

	// --- 5. Persist ---------------------------------------------------------------
	breakdownJSON, _ := json.Marshal(quote.TaxBreakdown) // plain structs; can't fail
	now := time.Now().UTC()
	taxProviderName := quote.TaxProvider
	order := &db.Order{
		ID:                  uuid.NewString(),
		CustomerID:          cart.CustomerID,
		BusinessID:          cart.BusinessID,
		LocationID:          req.LocationID,
		OrderType:           req.OrderType,
		RequestedPickupTime: requestedPickupTime,
		EstimatedReadyAt:    estimatedReadyAt,
		Status:              initialStatus,
		SubtotalMinorUnits:  quote.SubtotalMinorUnits,
		TaxMinorUnits:       quote.TaxMinorUnits,
		FeesMinorUnits:      quote.FeesMinorUnits,
		TipMinorUnits:       tip,
		TotalMinorUnits:     total,
		TaxBreakdown:        string(breakdownJSON),
		TaxProvider:         &taxProviderName,
		QuoteID:             &quote.ID,
		CurrencyCode:        quote.CurrencyCode,
		PaymentProvider:     req.PaymentProvider,
		PaymentIntentID:     paymentIntentID,
		PaymentStatus:       "captured",
		CreatedAt:           now,
		UpdatedAt:           now,
	}

	orderLineItems, err := h.insertOrder(order, lines, quote)
	if err != nil {
		// Money was taken but we couldn't save the order: give it back and
		// free the quote so the customer can simply try again.
		log.Printf("❌ Failed to create order: %v", err)
		if rerr := provider.RefundPayment(paymentIntentID, total); rerr != nil {
			log.Printf("❌ Failed to refund payment %s after order insert failure: %v", paymentIntentID, rerr)
		}
		h.releaseQuote(quote.ID)
		writeError(w, http.StatusInternalServerError, "Failed to create order")
		return
	}

	// Stripe Tax: the sale is final, so turn the calculation into a tax
	// transaction for filing. Best effort — the customer has paid and the
	// order exists, so a failure is logged for follow-up, not returned.
	h.recordTaxTransaction(r.Context(), quote, order.ID)

	// Delete the cart now that it's an order. This also deletes its quotes
	// (ON DELETE CASCADE); orders.quote_id keeps the "used" fact.
	if _, err := h.DB.Exec("DELETE FROM carts WHERE id = ?", cart.ID); err != nil {
		log.Printf("⚠️ Failed to delete cart after order creation: %v", err)
	}

	log.Printf("🧾 Order %s from quote %s: subtotal=%d tax=%d fees=%d tip=%d total=%d (%s)",
		order.ID, quote.ID, order.SubtotalMinorUnits, order.TaxMinorUnits, order.FeesMinorUnits, tip, total, quote.TaxProvider)

	resp := h.buildOrderWithItemsResponse(order, orderLineItems)
	// The new order's names aren't on the in-memory order; look them up so
	// the confirmation screen matches what the Orders list shows later.
	h.attachPlace(&resp)
	// One event for the new order. SSE sends new_order either way (the kiosk
	// reads order.status); AutoAccepted tells listeners (MO-030 push) to
	// treat it like a manual accept.
	h.onOrderEvent(resp, OrderEvent{
		Kind:         OrderEventCreated,
		Actor:        ActorCustomer,
		AutoAccepted: initialStatus == statusConfirmed,
	})
	writeJSON(w, http.StatusCreated, resp)
}

// orderExistsForQuote reports whether an order was already placed with quoteID.
func (h *OrderHandler) orderExistsForQuote(quoteID string) (bool, error) {
	var n int
	err := h.DB.QueryRow(`SELECT COUNT(*) FROM orders WHERE quote_id = ?`, quoteID).Scan(&n)
	return n > 0, err
}

// loadQuote reads a checkout_quotes row. Returns sql.ErrNoRows if unknown.
func (h *OrderHandler) loadQuote(quoteID string) (*storedQuote, error) {
	var (
		q                        storedQuote
		linesJSON, breakdownJSON string
		calc                     sql.NullString
		usedAt                   sql.NullTime
	)
	err := h.DB.QueryRow(`
		SELECT id, cart_id, location_id, cart_fingerprint, currency_code,
		       subtotal_minor_units, tax_minor_units, fees_minor_units, total_before_tip_minor_units,
		       lines, tax_breakdown, tax_provider, provider_calculation_id, expires_at, used_at
		FROM checkout_quotes WHERE id = ?
	`, quoteID).Scan(
		&q.ID, &q.CartID, &q.LocationID, &q.CartFingerprint, &q.CurrencyCode,
		&q.SubtotalMinorUnits, &q.TaxMinorUnits, &q.FeesMinorUnits, &q.TotalBeforeTipMinorUnits,
		&linesJSON, &breakdownJSON, &q.TaxProvider, &calc, &q.ExpiresAt, &usedAt,
	)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(linesJSON), &q.Lines); err != nil {
		return nil, fmt.Errorf("quote %s has invalid lines JSON: %w", quoteID, err)
	}
	if err := json.Unmarshal([]byte(breakdownJSON), &q.TaxBreakdown); err != nil {
		return nil, fmt.Errorf("quote %s has invalid tax_breakdown JSON: %w", quoteID, err)
	}
	q.CalculationID = calc.String
	if usedAt.Valid {
		q.UsedAt = &usedAt.Time
	}
	return &q, nil
}

// loadAndCheckQuote loads quoteID and checks it may pay for this cart now,
// in the contract's order: QUOTE_CART_MISMATCH, QUOTE_STALE, QUOTE_ALREADY_USED.
func (h *OrderHandler) loadAndCheckQuote(quoteID, cartID, locationID string,
	lines []cartLineItemResp, categories map[string]tax.Category) (*storedQuote, *orderError) {

	stale := &orderError{status: http.StatusConflict, code: codeQuoteStale,
		msg: "Prices changed or the quote expired. Please review your order again."}

	q, err := h.loadQuote(quoteID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, stale // unknown is treated like expired (contract)
	}
	if err != nil {
		log.Printf("❌ Failed to load quote %s: %v", quoteID, err)
		return nil, &orderError{status: http.StatusInternalServerError, msg: "Failed to load quote"}
	}
	if q.CartID != cartID {
		return nil, &orderError{status: http.StatusBadRequest, code: codeQuoteCartMismatch,
			msg: "quoteId belongs to a different cart"}
	}
	if !h.clock().Before(q.ExpiresAt) {
		return nil, stale
	}
	if q.LocationID != locationID {
		return nil, stale
	}
	// The cart (lines, quantities, modifiers, current prices, tax categories)
	// must be exactly what was quoted.
	if cartFingerprint(lines, categories) != q.CartFingerprint {
		return nil, stale
	}
	if q.UsedAt != nil {
		return nil, &orderError{status: http.StatusConflict, code: codeQuoteAlreadyUsed,
			msg: "An order was already placed with this quote"}
	}
	return q, nil
}

// quoteCartNow is the deprecated no-quoteId path: it runs the same checks
// and pricing as POST /api/cart/{cartId}/quote and saves the quote, so the
// order still links to a real quote row (and the quote_id uniqueness holds).
func (h *OrderHandler) quoteCartNow(ctx context.Context, cart *db.Cart, locationID string,
	lines []cartLineItemResp, categories map[string]tax.Category) (*storedQuote, *orderError) {

	loc, err := loadLocationTaxInfo(h.DB, locationID)
	if err != nil {
		if isNotFound(err) {
			return nil, &orderError{status: http.StatusNotFound, code: codeLocationNotFound, msg: "Location not found"}
		}
		log.Printf("❌ Failed to load location %s: %v", locationID, err)
		return nil, &orderError{status: http.StatusInternalServerError, msg: "Failed to load location"}
	}
	if loc.BusinessID != cart.BusinessID {
		return nil, &orderError{status: http.StatusBadRequest, code: codeInvalidRequest,
			msg: "locationId belongs to a different business than the cart"}
	}

	unavailable := []string{}
	for _, li := range lines {
		if !li.IsAvailable {
			unavailable = append(unavailable, li.ID)
		}
	}
	if len(unavailable) > 0 {
		return nil, &orderError{status: http.StatusConflict, code: codeCartHasUnavailableItems,
			msg:   "Some items in the cart are unavailable. Remove them and try again.",
			extra: map[string]any{"unavailableLineItemIds": unavailable}}
	}

	quoter := &CheckoutQuoteHandler{DB: h.DB, Tax: h.taxProvider(), now: h.clock}
	resp, calcID, err := quoter.buildQuote(ctx, cart.ID, loc, lines, categories)
	if err != nil {
		log.Printf("⚠️ Order: tax unavailable for cart %s at location %s: %v", cart.ID, locationID, err)
		return nil, &orderError{status: http.StatusBadGateway, code: codeTaxUnavailable, msg: taxUnavailableMsg}
	}
	if err := quoter.saveQuote(resp, calcID); err != nil {
		log.Printf("❌ Failed to save fallback quote: %v", err)
		return nil, &orderError{status: http.StatusInternalServerError, msg: "Failed to create order"}
	}
	expiresAt, _ := time.Parse(time.RFC3339, resp.ExpiresAt)
	return &storedQuote{
		ID:                       resp.QuoteID,
		CartID:                   resp.CartID,
		LocationID:               resp.LocationID,
		CartFingerprint:          resp.CartFingerprint,
		CurrencyCode:             resp.CurrencyCode,
		SubtotalMinorUnits:       resp.SubtotalMinorUnits,
		TaxMinorUnits:            resp.TaxMinorUnits,
		FeesMinorUnits:           resp.FeesMinorUnits,
		TotalBeforeTipMinorUnits: resp.TotalBeforeTipMinorUnits,
		Lines:                    resp.Lines,
		TaxBreakdown:             resp.TaxBreakdown,
		TaxProvider:              resp.TaxProvider,
		CalculationID:            calcID,
		ExpiresAt:                expiresAt,
	}, nil
}

// claimQuote marks the quote used if (and only if) nobody else has. Returns
// false when another request got there first.
func (h *OrderHandler) claimQuote(quoteID string) (bool, error) {
	res, err := h.DB.Exec(`UPDATE checkout_quotes SET used_at = ? WHERE id = ? AND used_at IS NULL`,
		time.Now().UTC(), quoteID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// releaseQuote undoes claimQuote after a failed payment / insert.
func (h *OrderHandler) releaseQuote(quoteID string) {
	if _, err := h.DB.Exec(`UPDATE checkout_quotes SET used_at = NULL WHERE id = ?`, quoteID); err != nil {
		log.Printf("❌ Failed to release quote %s: %v", quoteID, err)
	}
}

// insertOrder writes the order, its line items (snapshotted from the cart,
// with per-line tax copied from the quote) and their modifiers in one
// transaction, and returns the line items for the response.
//
// Names and prices come from the enriched cart lines. That's safe: the quote
// fingerprint (or the fallback quote made a moment ago) guarantees they are
// the prices that were quoted.
func (h *OrderHandler) insertOrder(order *db.Order, lines []cartLineItemResp, quote *storedQuote) ([]orderLineItemResp, error) {
	lineTax := make(map[string]int, len(quote.Lines))
	for _, ql := range quote.Lines {
		lineTax[ql.LineItemID] = ql.TaxMinorUnits
	}

	tx, err := h.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() // no-op after Commit

	_, err = tx.Exec(`
		INSERT INTO orders (id, customer_id, business_id, location_id, order_type, requested_pickup_time, estimated_ready_at, status,
			subtotal_minor_units, tax_minor_units, fees_minor_units, tip_minor_units, total_minor_units,
			tax_breakdown, tax_provider, quote_id, currency_code,
			payment_provider, payment_intent_id, payment_status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, order.ID, order.CustomerID, order.BusinessID, order.LocationID, order.OrderType, order.RequestedPickupTime,
		order.EstimatedReadyAt, order.Status, order.SubtotalMinorUnits, order.TaxMinorUnits, order.FeesMinorUnits, order.TipMinorUnits,
		order.TotalMinorUnits, order.TaxBreakdown, order.TaxProvider, order.QuoteID, order.CurrencyCode,
		order.PaymentProvider, order.PaymentIntentID, order.PaymentStatus, order.CreatedAt, order.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("insert order: %w", err)
	}

	createdAt := order.CreatedAt
	out := make([]orderLineItemResp, 0, len(lines))
	for _, li := range lines {
		lineID := uuid.NewString()
		_, err := tx.Exec(`
			INSERT INTO order_line_items (id, order_id, item_id, item_name, item_price_minor_units, quantity,
				line_item_total_minor_units, tax_minor_units, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, lineID, order.ID, li.ItemID, li.ItemName, li.UnitPriceMinorUnits, li.Quantity,
			li.LineTotalMinorUnits, lineTax[li.ID], createdAt)
		if err != nil {
			return nil, fmt.Errorf("insert order line item: %w", err)
		}

		mods := make([]orderModifierResp, 0, len(li.Modifiers))
		for _, m := range li.Modifiers {
			_, err := tx.Exec(`
				INSERT INTO order_line_item_modifiers (id, order_line_item_id, modifier_id, modifier_name, price_adjustment_minor_units)
				VALUES (?, ?, ?, ?, ?)
			`, uuid.NewString(), lineID, m.ModifierID, m.Name, m.PriceDeltaMinorUnits)
			if err != nil {
				return nil, fmt.Errorf("insert order modifier: %w", err)
			}
			mods = append(mods, orderModifierResp{
				ModifierID:                m.ModifierID,
				ModifierName:              m.Name,
				PriceAdjustmentMinorUnits: m.PriceDeltaMinorUnits,
			})
		}

		out = append(out, orderLineItemResp{
			ID:                      lineID,
			OrderID:                 order.ID,
			ItemID:                  li.ItemID,
			ItemName:                li.ItemName,
			ItemPriceMinorUnits:     li.UnitPriceMinorUnits,
			Quantity:                li.Quantity,
			Modifiers:               mods,
			LineItemTotalMinorUnits: li.LineTotalMinorUnits,
			CreatedAt:               createdAt.Format("2006-01-02T15:04:05Z"),
		})
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// recordTaxTransaction tells Stripe Tax the sale happened (reference = order
// ID). It only does anything when the quote came from the Stripe provider,
// has a calculation ID, and the configured provider can record transactions;
// for the manual provider it's a no-op.
func (h *OrderHandler) recordTaxTransaction(ctx context.Context, quote *storedQuote, orderID string) {
	if quote.TaxProvider != tax.ProviderStripe || quote.CalculationID == "" {
		return
	}
	recorder, ok := h.taxProvider().(TaxTransactionRecorder)
	if !ok {
		log.Printf("⚠️ Order %s: tax provider %q can't record tax transactions; calculation %s not recorded",
			orderID, h.taxProvider().Name(), quote.CalculationID)
		return
	}
	if err := recorder.RecordTransaction(ctx, quote.CalculationID, orderID); err != nil {
		log.Printf("❌ Order %s: failed to record tax transaction for calculation %s: %v", orderID, quote.CalculationID, err)
		return
	}
	log.Printf("🧾 Order %s: recorded Stripe tax transaction for calculation %s", orderID, quote.CalculationID)
}

// HandleGetOrder returns an order by ID.
// GET /api/order/{orderId}
func (h *OrderHandler) HandleGetOrder(w http.ResponseWriter, r *http.Request) {
	orderID := r.PathValue("orderId")

	if orderID == "" {
		writeError(w, http.StatusBadRequest, "order ID is required")
		return
	}

	order, lineItems, place, err := h.getOrderByID(orderID)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "Order not found")
			return
		}
		log.Printf("❌ Failed to get order: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to get order")
		return
	}

	resp := h.buildOrderWithItemsResponse(order, lineItems)
	resp.setPlace(place)
	writeJSON(w, http.StatusOK, resp)
}

// =============================================================================
// Customer orders list (MO-024)
// =============================================================================

// Status groups for the Orders screen. "Active" orders are still in progress
// (the customer is waiting on them); "past" orders are finished.
var (
	activeOrderStatuses = []string{"pending", "confirmed", "preparing", "ready"}
	pastOrderStatuses   = []string{"completed", "cancelled"}
)

const (
	defaultOrdersLimit = 20  // page size when limit is omitted but cursor is sent
	maxOrdersLimit     = 100 // larger limits are clamped to this
)

// customerOrdersPage is the paged envelope, returned only when the caller
// sends `limit` or `cursor`. Callers that send neither keep getting a bare
// array (the kiosk and older app builds depend on that).
type customerOrdersPage struct {
	Orders     []orderWithItemsResponse `json:"orders"`
	NextCursor *string                  `json:"nextCursor"`
}

// HandleListCustomerOrders lists a customer's orders.
// GET /api/customer/{customerId}/orders
//
// Query params:
//   - status, businessId: filters (unchanged). If both status and scope are
//     sent, status wins.
//   - scope=active|past|all (default all): active = pending/confirmed/
//     preparing/ready, past = completed/cancelled.
//   - limit (default 20, max 100) and cursor: keyset paging of past orders.
//
// Response shape / ordering:
//   - No scope/limit/cursor: exactly the old behaviour — a bare array,
//     newest first.
//   - scope only: a bare array with active orders first (soonest pickup
//     first), then past orders (newest first). Nothing is cut off.
//   - limit and/or cursor: {"orders": [...], "nextCursor": "..."|null}.
//     Active orders are never cut off by limit: they all come on the first
//     page (no cursor), followed by up to `limit` past orders. Later pages
//     (with cursor) only contain past orders.
func (h *OrderHandler) HandleListCustomerOrders(w http.ResponseWriter, r *http.Request) {
	customerID := r.PathValue("customerId")

	if customerID == "" {
		writeError(w, http.StatusBadRequest, "customer ID is required")
		return
	}

	q := r.URL.Query()
	status := q.Get("status")
	businessID := q.Get("businessId")
	_, hasScope := q["scope"]
	_, hasLimit := q["limit"]
	_, hasCursor := q["cursor"]

	// Base filter shared by every mode. customer_id is always bound, so one
	// customer can never see another's orders.
	where := ` WHERE o.customer_id = ?`
	args := []interface{}{customerID}
	if businessID != "" {
		where += ` AND o.business_id = ?`
		args = append(args, businessID)
	}

	// --- Legacy mode: no new params → identical to the pre-MO-024 endpoint
	// (bare array, status filter, newest first). Only the new fields are added.
	if !hasScope && !hasLimit && !hasCursor {
		legacyWhere, legacyArgs := where, args
		if status != "" {
			legacyWhere += ` AND o.status = ?`
			legacyArgs = append(legacyArgs, status)
		}
		orders, err := h.loadOrders(orderSelectWithPlace+legacyWhere+` ORDER BY o.created_at DESC, o.id DESC`, legacyArgs...)
		if err != nil {
			log.Printf("❌ Failed to list customer orders: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to get orders")
			return
		}
		writeJSON(w, http.StatusOK, responsesOf(orders))
		return
	}

	// --- Validate the new params.
	scope := q.Get("scope")
	if scope == "" {
		scope = "all"
	}
	var statuses []string
	switch scope {
	case "active":
		statuses = activeOrderStatuses
	case "past":
		statuses = pastOrderStatuses
	case "all":
		statuses = append(append([]string{}, activeOrderStatuses...), pastOrderStatuses...)
	default:
		writeError(w, http.StatusBadRequest, "scope must be one of active, past, all")
		return
	}
	// status wins over scope: filter to exactly that one status. An unknown
	// status matches nothing (same as the legacy endpoint), not a 400.
	if status != "" {
		statuses = []string{status}
	}

	paged := hasLimit || hasCursor
	limit := defaultOrdersLimit
	if hasLimit {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = min(n, maxOrdersLimit)
	}

	var after *ordersCursor
	if c := q.Get("cursor"); c != "" {
		decoded, err := decodeOrdersCursor(c)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		after = decoded
	}

	// Split the wanted statuses into the active part (never paged) and the
	// past part (keyset paged).
	activeWanted := intersectStatuses(statuses, activeOrderStatuses)
	pastWanted := intersectStatuses(statuses, pastOrderStatuses)

	result := []orderWithItemsResponse{}

	// --- Active orders: all of them, but only on the first page (a cursor
	// means the client already has them). Sorted soonest pickup first.
	if len(activeWanted) > 0 && after == nil {
		inSQL, inArgs := inClause(activeWanted)
		active, err := h.loadOrders(orderSelectWithPlace+where+` AND o.status IN `+inSQL,
			append(append([]interface{}{}, args...), inArgs...)...)
		if err != nil {
			log.Printf("❌ Failed to list active customer orders: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to get orders")
			return
		}
		sortBySoonestPickup(active)
		result = append(result, responsesOf(active)...)
	}

	// --- Past orders: newest first, keyset paged on (created_at, id).
	var nextCursor *string
	if len(pastWanted) > 0 {
		inSQL, inArgs := inClause(pastWanted)
		pastQuery := orderSelectWithPlace + where + ` AND o.status IN ` + inSQL
		pastArgs := append(append([]interface{}{}, args...), inArgs...)
		if after != nil {
			// Strictly "older than" the last row of the previous page. Rows
			// created after page 1 sort before the cursor, so they never
			// shift later pages (no duplicates, no gaps).
			pastQuery += ` AND (o.created_at < ? OR (o.created_at = ? AND o.id < ?))`
			pastArgs = append(pastArgs, after.createdAt, after.createdAt, after.id)
		}
		pastQuery += ` ORDER BY o.created_at DESC, o.id DESC`
		if paged {
			// Fetch one extra row to learn whether another page exists.
			pastQuery += ` LIMIT ?`
			pastArgs = append(pastArgs, limit+1)
		}
		past, err := h.loadOrders(pastQuery, pastArgs...)
		if err != nil {
			log.Printf("❌ Failed to list past customer orders: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to get orders")
			return
		}
		if paged && len(past) > limit {
			past = past[:limit]
			last := past[len(past)-1]
			c := encodeOrdersCursor(ordersCursor{createdAt: last.createdAtRaw, id: last.order.ID})
			nextCursor = &c
		}
		result = append(result, responsesOf(past)...)
	}

	if !paged {
		writeJSON(w, http.StatusOK, result)
		return
	}
	writeJSON(w, http.StatusOK, customerOrdersPage{Orders: result, NextCursor: nextCursor})
}

// HandleListLocationOrders lists all orders for a location (kiosk view).
// GET /api/location/{locationId}/orders
func (h *OrderHandler) HandleListLocationOrders(w http.ResponseWriter, r *http.Request) {
	locationID := r.PathValue("locationId")

	if locationID == "" {
		writeError(w, http.StatusBadRequest, "location ID is required")
		return
	}

	where := ` WHERE o.location_id = ?`
	args := []interface{}{locationID}
	if status := r.URL.Query().Get("status"); status != "" {
		where += ` AND o.status = ?`
		args = append(args, status)
	}

	orders, err := h.loadOrders(orderSelectWithPlace+where+` ORDER BY o.created_at DESC, o.id DESC`, args...)
	if err != nil {
		log.Printf("❌ Failed to list location orders: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to get orders")
		return
	}
	writeJSON(w, http.StatusOK, responsesOf(orders))
}

// orderPlace is the joined display info shown on an order card: the
// shop/location names (MO-024) and the customer's first name (MO-028).
// None of it is stored on the order row.
type orderPlace struct {
	BusinessName      string
	LocationName      string
	LocationAddress   *string
	CustomerFirstName *string
}

// setPlace copies the joined names onto a response.
func (resp *orderWithItemsResponse) setPlace(p orderPlace) {
	resp.BusinessName = p.BusinessName
	resp.LocationName = p.LocationName
	resp.LocationAddress = p.LocationAddress
	resp.CustomerFirstName = p.CustomerFirstName
}

// attachPlace looks up and sets the names for a response that was built
// from an in-memory order (order creation). Failures only log: the order
// already exists, so a missing name must not turn into a 500.
func (h *OrderHandler) attachPlace(resp *orderWithItemsResponse) {
	var p orderPlace
	var addr, street, street2, city, state, postal, firstName sql.NullString
	// The order row already exists, so join from it: that lets us reuse
	// customerFirstNameExpr (which needs `o` and `c`) unchanged.
	err := h.DB.QueryRow(`
		SELECT COALESCE(b.name, ''), COALESCE(l.name, ''),
			l.address, l.street, l.street2, l.city, l.state, l.postal_code,
			`+customerFirstNameExpr+`
		FROM orders o
		LEFT JOIN businesses b ON b.id = o.business_id
		LEFT JOIN locations l ON l.id = o.location_id
		LEFT JOIN customers c ON c.id = o.customer_id
		WHERE o.id = ?
	`, resp.ID).Scan(&p.BusinessName, &p.LocationName,
		&addr, &street, &street2, &city, &state, &postal, &firstName)
	if err != nil {
		log.Printf("⚠️ Order %s: failed to look up business/location/customer names: %v", resp.ID, err)
		return
	}
	p.LocationAddress = formatLocationAddress(addr, street, street2, city, state, postal)
	if firstName.Valid {
		p.CustomerFirstName = &firstName.String
	}
	resp.setPlace(p)
}

// formatLocationAddress renders one display line. Structured fields
// (street/city/…, added for the store-info contract) win; otherwise the
// legacy free-text address column; otherwise nil.
// e.g. "123 Main St, Suite 4, Springfield, IL 62701".
func formatLocationAddress(addr, street, street2, city, state, postal sql.NullString) *string {
	trim := func(ns sql.NullString) string {
		if !ns.Valid {
			return ""
		}
		return strings.TrimSpace(ns.String)
	}
	if trim(street) != "" || trim(city) != "" {
		var parts []string
		for _, s := range []string{trim(street), trim(street2), trim(city)} {
			if s != "" {
				parts = append(parts, s)
			}
		}
		if region := strings.TrimSpace(trim(state) + " " + trim(postal)); region != "" {
			parts = append(parts, region)
		}
		line := strings.Join(parts, ", ")
		return &line
	}
	if a := trim(addr); a != "" {
		return &a
	}
	return nil
}

// orderSelectWithPlace selects an order plus its shop/location names in one
// query. LEFT JOINs mean an order whose business or location was deleted
// still comes back (with "" names), never an error. The last column is
// created_at as raw stored text, used to build an exact keyset cursor.
// Callers append WHERE / ORDER BY clauses using the `o` alias.
var orderSelectWithPlace = `
	SELECT ` + qualifyColumns(orderColumns, "o") + `,
		COALESCE(b.name, ''), COALESCE(l.name, ''),
		l.address, l.street, l.street2, l.city, l.state, l.postal_code,
		CAST(o.created_at AS TEXT),
		` + customerFirstNameExpr + `
	FROM orders o
	LEFT JOIN businesses b ON b.id = o.business_id
	LEFT JOIN locations l ON l.id = o.location_id
	LEFT JOIN customers c ON c.id = o.customer_id`

// customerFirstNameExpr is the customerFirstName column (MO-028). It needs
// `o` (orders) and `c` (LEFT JOIN customers) in scope and yields:
//   - NULL when the customer's blocked_businesses JSON array contains the
//     order's business (sharing turned off for that shop);
//   - NULL when there's no customer row or the name is blank;
//   - otherwise the trimmed first name.
//
// sharing_level is deliberately ignored: every level (minimal, standard,
// full) includes the first name. json_valid guards json_each so one
// malformed settings row can't make the whole order query fail.
const customerFirstNameExpr = `CASE
			WHEN EXISTS (
				SELECT 1 FROM customer_sharing_settings css,
					json_each(CASE WHEN json_valid(css.blocked_businesses) THEN css.blocked_businesses ELSE '[]' END) blocked
				WHERE css.customer_id = o.customer_id AND blocked.value = o.business_id
			) THEN NULL
			ELSE NULLIF(TRIM(c.first_name), '')
		END`

// qualifyColumns prefixes each column in a comma-separated list with an
// alias ("id, status" → "o.id, o.status"), so orderColumns can be reused in
// JOINs where names like id/created_at would otherwise be ambiguous.
func qualifyColumns(cols, alias string) string {
	parts := strings.Split(cols, ",")
	for i, c := range parts {
		parts[i] = alias + "." + strings.TrimSpace(c)
	}
	return strings.Join(parts, ", ")
}

// listedOrder is one row of orderSelectWithPlace.
type listedOrder struct {
	order        *db.Order
	place        orderPlace
	createdAtRaw string                 // created_at exactly as stored, for cursors
	response     orderWithItemsResponse // filled in by loadOrders
}

// scanListedOrder scans one orderSelectWithPlace row. It reuses scanOrder for
// the order columns by wrapping the row so the extra columns land in place.
func scanListedOrder(row interface {
	Scan(dest ...interface{}) error
}) (*listedOrder, error) {
	lo := &listedOrder{}
	var addr, street, street2, city, state, postal sql.NullString
	var firstName sql.NullString
	extra := []interface{}{&lo.place.BusinessName, &lo.place.LocationName,
		&addr, &street, &street2, &city, &state, &postal, &lo.createdAtRaw, &firstName}
	order, err := (&OrderHandler{}).scanOrder(extraScanner{row: row, extra: extra})
	if err != nil {
		return nil, err
	}
	lo.order = order
	lo.place.LocationAddress = formatLocationAddress(addr, street, street2, city, state, postal)
	if firstName.Valid {
		lo.place.CustomerFirstName = &firstName.String
	}
	return lo, nil
}

// extraScanner appends extra destinations to whatever scanOrder scans, so a
// wider SELECT (order columns + more) can still go through scanOrder.
type extraScanner struct {
	row interface {
		Scan(dest ...interface{}) error
	}
	extra []interface{}
}

func (e extraScanner) Scan(dest ...interface{}) error {
	return e.row.Scan(append(dest, e.extra...)...)
}

// loadOrders runs an orderSelectWithPlace query and builds full responses
// (names from the JOIN, then line items per order). Rows are fully read
// before line items are fetched so we never hold two result sets open.
func (h *OrderHandler) loadOrders(query string, args ...interface{}) ([]*listedOrder, error) {
	rows, err := h.DB.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query orders: %w", err)
	}
	var out []*listedOrder
	for rows.Next() {
		lo, err := scanListedOrder(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan order: %w", err)
		}
		out = append(out, lo)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	for _, lo := range out {
		lineItems, err := h.getOrderLineItems(lo.order.ID)
		if err != nil {
			return nil, fmt.Errorf("line items for %s: %w", lo.order.ID, err)
		}
		lo.response = h.buildOrderWithItemsResponse(lo.order, lineItems)
		lo.response.setPlace(lo.place)
	}
	return out, nil
}

// responsesOf extracts the API responses; always a non-nil slice so an
// empty result encodes as [] (never null).
func responsesOf(orders []*listedOrder) []orderWithItemsResponse {
	out := make([]orderWithItemsResponse, 0, len(orders))
	for _, lo := range orders {
		out = append(out, lo.response)
	}
	return out
}

// pickupTime is when the customer expects to collect the order:
// requested time for order-ahead, estimated ready time for asap, falling
// back to created_at for older orders that have neither.
func pickupTime(o *db.Order) time.Time {
	switch {
	case o.RequestedPickupTime != nil:
		return *o.RequestedPickupTime
	case o.EstimatedReadyAt != nil:
		return *o.EstimatedReadyAt
	default:
		return o.CreatedAt
	}
}

// sortBySoonestPickup orders active orders soonest pickup first (ties by id
// so the order is deterministic). Done in Go rather than SQL because the
// active set is small and mixing nullable time columns in SQL is brittle.
func sortBySoonestPickup(orders []*listedOrder) {
	sort.SliceStable(orders, func(i, j int) bool {
		ti, tj := pickupTime(orders[i].order), pickupTime(orders[j].order)
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return orders[i].order.ID < orders[j].order.ID
	})
}

// intersectStatuses keeps the statuses in `want` that are also in `group`.
func intersectStatuses(want, group []string) []string {
	var out []string
	for _, s := range want {
		if slices.Contains(group, s) {
			out = append(out, s)
		}
	}
	return out
}

// inClause builds "(?, ?, ?)" and its args for a SQL IN filter.
func inClause(values []string) (string, []interface{}) {
	marks := make([]string, len(values))
	args := make([]interface{}, len(values))
	for i, v := range values {
		marks[i] = "?"
		args[i] = v
	}
	return "(" + strings.Join(marks, ", ") + ")", args
}

// ordersCursor marks the last past order a client has seen. Clients treat
// the encoded form as opaque.
type ordersCursor struct {
	createdAt string // raw stored created_at text (exact match for keyset compare)
	id        string
}

// encodeOrdersCursor = base64url("created_at|id").
func encodeOrdersCursor(c ordersCursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(c.createdAt + "|" + c.id))
}

// decodeOrdersCursor reverses encodeOrdersCursor. The id is after the last
// "|" (ids are UUIDs, created_at never contains "|").
func decodeOrdersCursor(s string) (*ordersCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	i := strings.LastIndex(string(raw), "|")
	if i <= 0 || i == len(raw)-1 {
		return nil, errors.New("malformed cursor")
	}
	return &ordersCursor{createdAt: string(raw[:i]), id: string(raw[i+1:])}, nil
}

// HandleCancelOrder cancels an order (customer action).
// PUT /api/order/{orderId}/cancel
//
// MO-028: takes no body; always records statusReason customer_request.
// Only pending → cancelled and confirmed → cancelled are allowed for the
// customer. Anything else (including an already-cancelled order — this
// endpoint isn't idempotent) is 400 INVALID_TRANSITION with currentStatus;
// 400 rather than 409 to stay compatible with existing clients.
func (h *OrderHandler) HandleCancelOrder(w http.ResponseWriter, r *http.Request) {
	orderID := r.PathValue("orderId")

	if orderID == "" {
		writeError(w, http.StatusBadRequest, "order ID is required")
		return
	}

	order, _, _, err := h.getOrderByID(orderID)
	if err != nil {
		h.writeOrderLoadError(w, err)
		return
	}

	// The customer may cancel only before the shop starts making the order.
	if order.Status != statusPending && order.Status != statusConfirmed {
		writeCustomerCancelRejected(w, order.Status)
		return
	}

	reason := reasonCustomerRequest
	refunded, err := h.applyStatusChange(order.ID, statusChange{From: order.Status, To: statusCancelled, Reason: &reason})
	switch {
	case errors.Is(err, errStatusChanged):
		// Staff moved the order on (or it timed out) between our read and
		// the update. Report what it is now.
		writeCustomerCancelRejected(w, h.currentOrderStatus(order.ID))
		return
	case errors.Is(err, errRefundFailed):
		writeError(w, http.StatusInternalServerError, "Failed to process refund")
		return
	case err != nil:
		log.Printf("❌ Failed to cancel order %s: %v", order.ID, err)
		writeError(w, http.StatusInternalServerError, "Failed to cancel order")
		return
	}

	h.respondAfterStatusChange(w, order.ID, order.Status, ActorCustomer, refunded)
}

// writeCustomerCancelRejected is the customer-cancel 400 (MO-028 adds code
// and currentStatus; the status code stays 400 for compatibility).
func writeCustomerCancelRejected(w http.ResponseWriter, current string) {
	writeCodedError(w, http.StatusBadRequest, codeInvalidTransition,
		fmt.Sprintf("Cannot cancel order with status: %s", current),
		map[string]any{"currentStatus": current})
}

// updateOrderStatusRequest is UpdateOrderStatusRequest from the contract.
// reason/note are pointers so "absent" and "empty" can be told apart.
type updateOrderStatusRequest struct {
	Status string  `json:"status"`
	Reason *string `json:"reason"`
	Note   *string `json:"note"`
}

// HandleUpdateOrderStatus moves an order through the lifecycle (business).
// PUT /api/order/{orderId}/status
//
// Checks follow the contract's "Check order on PUT /order/{orderId}/status";
// the first failure wins:
//
//  1. body → 400 INVALID_REQUEST / INVALID_STATUS / INVALID_REASON / NOTE_TOO_LONG
//  2. order → 404 ORDER_NOT_FOUND
//  3. same status as now → 200, order unchanged (no refund, no event; any
//     reason/note in the body is ignored)
//  4. transition → 409 INVALID_TRANSITION (+ currentStatus)
//  5. cancel rules → 422 NOTE_REQUIRED (REASON_REQUIRED next release; this
//     release a missing reason defaults to `other` + Deprecation: true)
//  6. refund (cancel of a captured payment) → 500 on failure, status unchanged
//  7. save, fire the order event (SSE today, push in MO-030), 200
func (h *OrderHandler) HandleUpdateOrderStatus(w http.ResponseWriter, r *http.Request) {
	orderID := r.PathValue("orderId")

	if orderID == "" {
		writeError(w, http.StatusBadRequest, "order ID is required")
		return
	}

	// --- 1. Body ---------------------------------------------------------------
	var req updateOrderStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeCodedError(w, http.StatusBadRequest, codeInvalidRequest, "Invalid request body", nil)
		return
	}
	if !isRequestableStatus(req.Status) {
		writeCodedError(w, http.StatusBadRequest, codeInvalidStatus, "Invalid status", nil)
		return
	}
	reasonIn, oerr := parseStatusReason(req.Reason, req.Note)
	if oerr != nil {
		oerr.write(w)
		return
	}

	// --- 2. Order ----------------------------------------------------------------
	order, lineItems, place, err := h.getOrderByID(orderID)
	if err != nil {
		h.writeOrderLoadError(w, err)
		return
	}

	// --- 3. Idempotent re-send -----------------------------------------------------
	if order.Status == req.Status {
		resp := h.buildOrderWithItemsResponse(order, lineItems)
		resp.setPlace(place)
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// --- 4. Transition ---------------------------------------------------------------
	if !canTransition(order.Status, req.Status) {
		writeInvalidTransition(w, order.Status, req.Status)
		return
	}

	// --- 5. Cancel rules ---------------------------------------------------------------
	change := statusChange{From: order.Status, To: req.Status}
	if req.Status == statusCancelled {
		reason, note, defaulted, oerr := cancelReasonRules(reasonIn)
		if oerr != nil {
			oerr.write(w)
			return
		}
		if defaulted {
			// One-release fallback for clients that don't send reasons yet.
			w.Header().Set("Deprecation", "true")
			log.Printf("⚠️ DEPRECATED: cancel of order %s without reason — stored as 'other'", order.ID)
		}
		change.Reason, change.Note = &reason, note
	}
	// Non-cancel transitions: reason/note were validated in step 1 but
	// aren't stored (statusReason stays null), per the contract.

	// --- 6 + 7. Refund + save as one unit, then events -------------------------------------
	refunded, err := h.applyStatusChange(order.ID, change)
	switch {
	case errors.Is(err, errStatusChanged):
		// Lost a race (customer cancelled / timeout fired / another tap).
		current := h.currentOrderStatus(order.ID)
		if current == req.Status {
			// Someone else already made the same change — that's the
			// idempotent case, so answer 200 with the order as it is.
			h.respondWithOrder(w, order.ID)
			return
		}
		writeInvalidTransition(w, current, req.Status)
		return
	case errors.Is(err, errRefundFailed):
		writeError(w, http.StatusInternalServerError, "Failed to process refund")
		return
	case err != nil:
		log.Printf("❌ Failed to update order %s status: %v", order.ID, err)
		writeError(w, http.StatusInternalServerError, "Failed to update order status")
		return
	}

	h.respondAfterStatusChange(w, order.ID, order.Status, ActorBusiness, refunded)
}

// writeInvalidTransition is the 409 for a disallowed status change.
func writeInvalidTransition(w http.ResponseWriter, current, requested string) {
	writeCodedError(w, http.StatusConflict, codeInvalidTransition,
		fmt.Sprintf("Cannot change order from %s to %s", current, requested),
		map[string]any{"currentStatus": current})
}

// writeOrderLoadError maps a getOrderByID error to 404 ORDER_NOT_FOUND / 500.
func (h *OrderHandler) writeOrderLoadError(w http.ResponseWriter, err error) {
	if isNotFound(err) {
		writeCodedError(w, http.StatusNotFound, codeOrderNotFound, "Order not found", nil)
		return
	}
	log.Printf("❌ Failed to get order: %v", err)
	writeError(w, http.StatusInternalServerError, "Failed to get order")
}

// respondAfterStatusChange reloads the saved order (so the response carries
// exactly what's stored: statusReason, statusNote, updatedAt, …), fires the
// status_changed event, and writes 200.
func (h *OrderHandler) respondAfterStatusChange(w http.ResponseWriter, orderID, previous, actor string, refunded bool) {
	order, lineItems, place, err := h.getOrderByID(orderID)
	if err != nil {
		// The change is saved; we just can't show it. 500 so the client
		// refetches rather than trusting a stale view.
		log.Printf("❌ Order %s: status saved but reload failed: %v", orderID, err)
		writeError(w, http.StatusInternalServerError, "Failed to load updated order")
		return
	}
	resp := h.buildOrderWithItemsResponse(order, lineItems)
	resp.setPlace(place)
	h.onOrderEvent(resp, OrderEvent{Kind: OrderEventStatusChanged, PreviousStatus: previous, Actor: actor, Refunded: refunded})
	writeJSON(w, http.StatusOK, resp)
}

// respondWithOrder writes the current order with 200 and no event.
func (h *OrderHandler) respondWithOrder(w http.ResponseWriter, orderID string) {
	order, lineItems, place, err := h.getOrderByID(orderID)
	if err != nil {
		h.writeOrderLoadError(w, err)
		return
	}
	resp := h.buildOrderWithItemsResponse(order, lineItems)
	resp.setPlace(place)
	writeJSON(w, http.StatusOK, resp)
}

// HandleOrderEventsSSE streams order events to kiosks via Server-Sent Events.
// GET /api/location/{locationId}/orders/events
func (h *OrderHandler) HandleOrderEventsSSE(w http.ResponseWriter, r *http.Request) {
	locationID := r.PathValue("locationId")

	if locationID == "" {
		writeError(w, http.StatusBadRequest, "location ID is required")
		return
	}

	// Set headers for SSE
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	// Create a new client channel
	clientChan := make(chan SSEEvent, 10)
	h.SSEBroker.AddClient(locationID, clientChan)
	defer h.SSEBroker.RemoveClient(locationID, clientChan)

	// Get Last-Event-ID header for reconnection
	lastEventID := r.Header.Get("Last-Event-ID")
	if lastEventID != "" {
		// Replay missed events from the last 10 minutes
		h.replayMissedEvents(w, locationID, lastEventID)
	}

	// Keep connection alive and send events
	for {
		select {
		case event := <-clientChan:
			// Format SSE event
			fmt.Fprintf(w, "event: %s\n", event.Type)
			fmt.Fprintf(w, "id: %s\n", event.ID)
			fmt.Fprintf(w, "data: %s\n\n", event.Data)
			w.(http.Flusher).Flush()

		case <-r.Context().Done():
			// Client disconnected
			return
		}
	}
}

// pickupErrorResponse is the cart-checkout Error schema for POST /orders
// pickup failures: the usual `error` plus code, reason and context fields.
type pickupErrorResponse struct {
	Error                 string  `json:"error"`
	Code                  string  `json:"code"`
	Reason                string  `json:"reason"`
	PickupPausedUntil     *string `json:"pickupPausedUntil,omitempty"`
	EarliestScheduledSlot *string `json:"earliestScheduledSlot"`
}

// Human-readable messages per reason (contract examples).
var pickupReasonMessages = map[string]string{
	pickup.ReasonPaused:              "Pickup is paused at this location",
	pickup.ReasonClosed:              "This location is closed",
	pickup.ReasonClosingSoon:         "Your order wouldn't be ready before closing",
	pickup.ReasonNotOnSlotBoundary:   "Pickup time must be on a 15-minute slot",
	pickup.ReasonBeforeEarliestSlot:  "Pickup time is earlier than the order can be ready",
	pickup.ReasonOutsideOpeningHours: "Pickup time is outside opening hours",
	pickup.ReasonTooFarAhead:         "Pickup time can be at most 7 days ahead",
}

// validatePickup enforces the MO-009 pickup rules for a new order using the
// same estimator as GET /cart/{id}/pickup-estimate:
//
//   - asap: 409 PICKUP_UNAVAILABLE when standardAvailable is false;
//     otherwise returns the estimatedReadyAt to store on the order.
//   - order-ahead: 422 INVALID_PICKUP_TIME with the first failed rule.
//
// It writes the error response itself and returns ok=false on failure.
func (h *OrderHandler) validatePickup(w http.ResponseWriter, cartID, locationID, orderType string, requested *time.Time) (*time.Time, bool) {
	location, err := db.GetLocation(h.DB, locationID)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "Location not found")
		} else {
			log.Printf("❌ Failed to load location %s: %v", locationID, err)
			writeError(w, http.StatusInternalServerError, "Failed to load location")
		}
		return nil, false
	}
	settings, err := db.GetPickupSettings(h.DB, locationID)
	if err != nil {
		log.Printf("❌ Failed to load pickup settings for %s: %v", locationID, err)
		writeError(w, http.StatusInternalServerError, "Failed to load pickup settings")
		return nil, false
	}

	now := h.clock()
	est, err := estimateForCart(h.DB, cartID, *settings, location, now)
	if errors.Is(err, pickup.ErrNoLines) {
		// Lines exist but none is available (sold out / deleted).
		writeError(w, http.StatusBadRequest, "Cart has no available items")
		return nil, false
	}
	if err != nil {
		log.Printf("❌ Failed to compute pickup estimate for cart %s: %v", cartID, err)
		writeError(w, http.StatusInternalServerError, "Failed to compute pickup estimate")
		return nil, false
	}

	if orderType == "asap" {
		if !est.StandardAvailable {
			writeJSON(w, http.StatusConflict, pickupErrorResponse{
				Error:                 pickupReasonMessages[est.UnavailableReason],
				Code:                  codePickupUnavailable,
				Reason:                est.UnavailableReason,
				PickupPausedUntil:     formatUTCPtr(est.PickupPausedUntil),
				EarliestScheduledSlot: formatUTCPtr(est.EarliestScheduledSlot),
			})
			return nil, false
		}
		ready := est.EstimatedReadyAt.UTC()
		return &ready, true
	}

	// order-ahead
	if reason := pickup.ValidateScheduledTime(*requested, est, location, now); reason != "" {
		writeJSON(w, http.StatusUnprocessableEntity, pickupErrorResponse{
			Error:                 pickupReasonMessages[reason],
			Code:                  codeInvalidPickupTime,
			Reason:                reason,
			EarliestScheduledSlot: formatUTCPtr(est.EarliestScheduledSlot),
		})
		return nil, false
	}
	return nil, true
}

// Helper methods

// getOrderByID fetches an order, its line items, and its shop/location names
// (one JOINed query for the order + names, then the line items).
func (h *OrderHandler) getOrderByID(orderID string) (*db.Order, []orderLineItemResp, orderPlace, error) {
	row := h.DB.QueryRow(orderSelectWithPlace+` WHERE o.id = ?`, orderID)
	lo, err := scanListedOrder(row)
	if err == sql.ErrNoRows {
		return nil, nil, orderPlace{}, &notFoundError{message: "order not found"}
	}
	if err != nil {
		return nil, nil, orderPlace{}, err
	}

	lineItems, err := h.getOrderLineItems(lo.order.ID)
	if err != nil {
		return nil, nil, orderPlace{}, err
	}

	return lo.order, lineItems, lo.place, nil
}

// orderColumns is the SELECT list scanOrder expects, in order.
const orderColumns = `id, customer_id, business_id, location_id, order_type, requested_pickup_time, estimated_ready_at, status,
			subtotal_minor_units, tax_minor_units, fees_minor_units, tip_minor_units, total_minor_units,
			tax_breakdown, tax_provider, quote_id, currency_code,
			payment_provider, payment_intent_id, payment_status, created_at, updated_at,
			status_reason, status_note`

// scanOrder scans an order from a database row.
func (h *OrderHandler) scanOrder(row interface {
	Scan(dest ...interface{}) error
}) (*db.Order, error) {
	var order db.Order
	var requestedPickupTime, estimatedReadyAt sql.NullTime
	var breakdown, taxProvider, quoteID, statusReason, statusNote sql.NullString

	// Column order must match orderColumns.
	err := row.Scan(
		&order.ID, &order.CustomerID, &order.BusinessID, &order.LocationID,
		&order.OrderType, &requestedPickupTime, &estimatedReadyAt, &order.Status,
		&order.SubtotalMinorUnits, &order.TaxMinorUnits, &order.FeesMinorUnits,
		&order.TipMinorUnits, &order.TotalMinorUnits,
		&breakdown, &taxProvider, &quoteID,
		&order.CurrencyCode, &order.PaymentProvider, &order.PaymentIntentID,
		&order.PaymentStatus, &order.CreatedAt, &order.UpdatedAt,
		&statusReason, &statusNote,
	)
	if err != nil {
		return nil, err
	}

	if requestedPickupTime.Valid {
		order.RequestedPickupTime = &requestedPickupTime.Time
	}
	if estimatedReadyAt.Valid {
		order.EstimatedReadyAt = &estimatedReadyAt.Time
	}
	// Orders placed before MO-019 have no breakdown / provider / quote.
	order.TaxBreakdown = "[]"
	if breakdown.Valid && breakdown.String != "" {
		order.TaxBreakdown = breakdown.String
	}
	if taxProvider.Valid {
		order.TaxProvider = &taxProvider.String
	}
	if quoteID.Valid {
		order.QuoteID = &quoteID.String
	}
	// MO-028: null unless cancelled (and null for pre-MO-028 cancels).
	if statusReason.Valid {
		order.StatusReason = &statusReason.String
	}
	if statusNote.Valid {
		order.StatusNote = &statusNote.String
	}

	return &order, nil
}

// getOrderLineItems fetches all line items for an order with modifiers.
func (h *OrderHandler) getOrderLineItems(orderID string) ([]orderLineItemResp, error) {
	query := `
		SELECT id, order_id, item_id, item_name, item_price_minor_units, quantity, line_item_total_minor_units, created_at
		FROM order_line_items
		WHERE order_id = ?
	`
	rows, err := h.DB.Query(query, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	lineItems := []orderLineItemResp{}
	for rows.Next() {
		var item db.OrderLineItem
		err := rows.Scan(&item.ID, &item.OrderID, &item.ItemID, &item.ItemName,
			&item.ItemPriceMinorUnits, &item.Quantity, &item.LineItemTotalMinorUnits, &item.CreatedAt)
		if err != nil {
			return nil, err
		}

		// Fetch modifiers
		modifiers, err := h.getOrderLineItemModifiers(item.ID)
		if err != nil {
			return nil, err
		}

		lineItems = append(lineItems, orderLineItemResp{
			ID:                      item.ID,
			OrderID:                 item.OrderID,
			ItemID:                  item.ItemID,
			ItemName:                item.ItemName,
			ItemPriceMinorUnits:     item.ItemPriceMinorUnits,
			Quantity:                item.Quantity,
			Modifiers:               modifiers,
			LineItemTotalMinorUnits: item.LineItemTotalMinorUnits,
			CreatedAt:               item.CreatedAt.Format("2006-01-02T15:04:05Z"),
		})
	}

	return lineItems, nil
}

// getOrderLineItemModifiers fetches all modifiers for an order line item.
func (h *OrderHandler) getOrderLineItemModifiers(orderLineItemID string) ([]orderModifierResp, error) {
	query := `
		SELECT modifier_id, modifier_name, price_adjustment_minor_units
		FROM order_line_item_modifiers
		WHERE order_line_item_id = ?
	`
	rows, err := h.DB.Query(query, orderLineItemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	modifiers := []orderModifierResp{}
	for rows.Next() {
		var mod db.OrderModifier
		err := rows.Scan(&mod.ModifierID, &mod.ModifierName, &mod.PriceAdjustmentMinorUnits)
		if err != nil {
			return nil, err
		}
		modifiers = append(modifiers, orderModifierResp{
			ModifierID:                mod.ModifierID,
			ModifierName:              mod.ModifierName,
			PriceAdjustmentMinorUnits: mod.PriceAdjustmentMinorUnits,
		})
	}

	return modifiers, nil
}

// buildOrderWithItemsResponse builds the API response for an order with line items.
func (h *OrderHandler) buildOrderWithItemsResponse(order *db.Order, lineItems []orderLineItemResp) orderWithItemsResponse {
	var requestedPickupTime *string
	if order.RequestedPickupTime != nil {
		t := order.RequestedPickupTime.UTC().Format("2006-01-02T15:04:05Z")
		requestedPickupTime = &t
	}

	// taxBreakdown is stored as JSON; always send an array (never null).
	breakdown := []taxBreakdownEntryResp{}
	if order.TaxBreakdown != "" {
		if err := json.Unmarshal([]byte(order.TaxBreakdown), &breakdown); err != nil {
			log.Printf("⚠️ Order %s has invalid tax_breakdown JSON: %v", order.ID, err)
			breakdown = []taxBreakdownEntryResp{}
		}
	}

	// itemCount = total quantity across lines, computed from the line items
	// we already loaded (no extra query).
	itemCount := 0
	for _, li := range lineItems {
		itemCount += li.Quantity
	}

	return orderWithItemsResponse{
		ID:                  order.ID,
		CustomerID:          order.CustomerID,
		BusinessID:          order.BusinessID,
		LocationID:          order.LocationID,
		OrderType:           order.OrderType,
		RequestedPickupTime: requestedPickupTime,
		EstimatedReadyAt:    formatUTCPtr(order.EstimatedReadyAt),
		Status:              order.Status,
		StatusReason:        order.StatusReason,
		StatusNote:          order.StatusNote,
		SubtotalMinorUnits:  order.SubtotalMinorUnits,
		TaxMinorUnits:       order.TaxMinorUnits,
		TaxBreakdown:        breakdown,
		TaxProvider:         order.TaxProvider,
		FeesMinorUnits:      order.FeesMinorUnits,
		TipMinorUnits:       order.TipMinorUnits,
		TotalMinorUnits:     order.TotalMinorUnits,
		CurrencyCode:        order.CurrencyCode,
		PaymentProvider:     order.PaymentProvider,
		PaymentIntentID:     order.PaymentIntentID,
		PaymentStatus:       order.PaymentStatus,
		CreatedAt:           order.CreatedAt.Format("2006-01-02T15:04:05Z"),
		UpdatedAt:           order.UpdatedAt.Format("2006-01-02T15:04:05Z"),
		StatusUpdatedAt:     order.UpdatedAt.Format("2006-01-02T15:04:05Z"),
		ItemCount:           itemCount,
		LineItems:           lineItems,
	}
}

// broadcastOrderEvent broadcasts an order event to all SSE clients for a location.
func (h *OrderHandler) broadcastOrderEvent(locationID, eventType string, order orderWithItemsResponse) {
	// Create event data
	eventData := map[string]interface{}{
		"eventType": eventType,
		"order":     order,
		"timestamp": time.Now().UTC().Format("2006-01-02T15:04:05Z"),
	}

	dataJSON, err := json.Marshal(eventData)
	if err != nil {
		log.Printf("❌ Failed to marshal event data: %v", err)
		return
	}

	// Store event in database for replay
	eventID := h.storeOrderEvent(locationID, eventType, order.ID, string(dataJSON))

	// Broadcast to SSE clients
	event := SSEEvent{
		ID:   eventID,
		Type: eventType,
		Data: string(dataJSON),
	}
	h.SSEBroker.Broadcast(locationID, event)
}

// storeOrderEvent stores an order event in the database for SSE replay.
// Returns the event ID.
func (h *OrderHandler) storeOrderEvent(locationID, eventType, orderID, eventData string) string {
	query := `
		INSERT INTO order_events (location_id, event_type, order_id, event_data, created_at)
		VALUES (?, ?, ?, ?, ?)
	`
	result, err := h.DB.Exec(query, locationID, eventType, orderID, eventData, time.Now().UTC())
	if err != nil {
		log.Printf("❌ Failed to store order event: %v", err)
		return "0"
	}

	id, _ := result.LastInsertId()
	return fmt.Sprintf("%d", id)
}

// replayMissedEvents replays events from the last 10 minutes for a reconnecting client.
func (h *OrderHandler) replayMissedEvents(w http.ResponseWriter, locationID, lastEventID string) {
	query := `
		SELECT id, event_type, event_data
		FROM order_events
		WHERE location_id = ? AND id > ? AND created_at > datetime('now', '-10 minutes')
		ORDER BY id ASC
	`
	rows, err := h.DB.Query(query, locationID, lastEventID)
	if err != nil {
		log.Printf("❌ Failed to query missed events: %v", err)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var id int
		var eventType, eventData string
		err := rows.Scan(&id, &eventType, &eventData)
		if err != nil {
			log.Printf("❌ Failed to scan event: %v", err)
			continue
		}

		// Send event to client
		fmt.Fprintf(w, "event: %s\n", eventType)
		fmt.Fprintf(w, "id: %d\n", id)
		fmt.Fprintf(w, "data: %s\n\n", eventData)
		w.(http.Flusher).Flush()
	}
}

// SSEBroker manages SSE client connections for real-time order updates.
type SSEBroker struct {
	clients map[string][]chan SSEEvent
	mu      sync.RWMutex
}

// SSEEvent represents a server-sent event.
type SSEEvent struct {
	ID   string
	Type string
	Data string
}

// NewSSEBroker creates a new SSE broker.
func NewSSEBroker() *SSEBroker {
	return &SSEBroker{
		clients: make(map[string][]chan SSEEvent),
	}
}

// AddClient adds a new SSE client for a location.
func (b *SSEBroker) AddClient(locationID string, clientChan chan SSEEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.clients[locationID] == nil {
		b.clients[locationID] = []chan SSEEvent{}
	}
	b.clients[locationID] = append(b.clients[locationID], clientChan)
}

// RemoveClient removes an SSE client for a location.
func (b *SSEBroker) RemoveClient(locationID string, clientChan chan SSEEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()

	clients := b.clients[locationID]
	for i, ch := range clients {
		if ch == clientChan {
			b.clients[locationID] = append(clients[:i], clients[i+1:]...)
			close(clientChan)
			break
		}
	}

	if len(b.clients[locationID]) == 0 {
		delete(b.clients, locationID)
	}
}

// Broadcast sends an event to all clients for a location.
func (b *SSEBroker) Broadcast(locationID string, event SSEEvent) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	clients := b.clients[locationID]
	for _, clientChan := range clients {
		select {
		case clientChan <- event:
		default:
			// Client channel is full, skip
		}
	}
}
