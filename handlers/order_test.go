package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/pantheon/artemis/db"
	"github.com/pantheon/artemis/tax"
)

// setupTestOrderHandler creates an OrderHandler backed by an in-memory SQLite DB.
// Returns the handler and the underlying *sql.DB for seeding test data.
func setupTestOrderHandler(t *testing.T) (*OrderHandler, *sql.DB) {
	t.Helper()
	// Use file:memdb?mode=memory&cache=shared for shared in-memory database
	// This ensures all connections see the same data (required for :memory: databases with connection pools)
	database, err := db.InitDB("file:memdb?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("Failed to init test DB: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	return NewOrderHandler(database), database
}

// =============================================================================
// POST /api/orders — Create Order from Cart
// =============================================================================

func TestCreateOrder_ASAPOrder(t *testing.T) {
	h, database := setupTestOrderHandler(t)
	cartHandler := NewCartHandler(database)

	// Seed test data
	customer, _ := db.CreateCustomer(database, "Quinn")
	business, _ := db.CreateBusiness(database, "Test Burger Joint", nil)
	location, _ := db.CreateLocation(database, business.ID, "Main Street", nil)
	// New locations have no tax rate; the no-quoteId path needs one.
	mustExec(t, database, `UPDATE locations SET tax_rate_milli_percent = 9000 WHERE id = ?`, location.ID)
	menu, _ := db.CreateProductMenu(database, business.ID, "Lunch Menu", nil, true, 0)
	category, _ := db.CreateCategory(database, menu.ID, "Burgers", nil, true, 0)
	item, _ := db.CreateItem(database, category.ID, "Classic Burger", nil, 995, "USD", nil, nil, true, false, 0)

	// Create cart and add item
	req1 := httptest.NewRequest(http.MethodPost, "/api/customer/"+customer.ID+"/business/"+business.ID+"/cart", nil)
	req1.SetPathValue("customerId", customer.ID)
	req1.SetPathValue("businessId", business.ID)
	w1 := httptest.NewRecorder()
	cartHandler.HandleCreateOrGetCart(w1, req1)

	var cart cartWithItemsResponse
	json.NewDecoder(w1.Body).Decode(&cart)

	addBody := `{"itemId": "` + item.ID + `", "quantity": 1, "modifiers": []}`
	req2 := httptest.NewRequest(http.MethodPost, "/api/cart/"+cart.ID+"/line-items", bytes.NewBufferString(addBody))
	req2.SetPathValue("cartId", cart.ID)
	w2 := httptest.NewRecorder()
	cartHandler.HandleAddLineItem(w2, req2)

	// Create order
	orderBody := `{
		"cartId": "` + cart.ID + `",
		"locationId": "` + location.ID + `",
		"orderType": "asap",
		"paymentProvider": "stub"
	}`
	req3 := httptest.NewRequest(http.MethodPost, "/api/orders", bytes.NewBufferString(orderBody))
	w3 := httptest.NewRecorder()

	h.HandleCreateOrder(w3, req3)

	if w3.Code != http.StatusCreated {
		t.Fatalf("expected status 201, got %d: %s", w3.Code, w3.Body.String())
	}

	var order orderWithItemsResponse
	json.NewDecoder(w3.Body).Decode(&order)

	if order.CustomerID != customer.ID {
		t.Errorf("expected customerId %s, got %s", customer.ID, order.CustomerID)
	}
	if order.BusinessID != business.ID {
		t.Errorf("expected businessId %s, got %s", business.ID, order.BusinessID)
	}
	if order.LocationID != location.ID {
		t.Errorf("expected locationId %s, got %s", location.ID, order.LocationID)
	}
	if order.OrderType != "asap" {
		t.Errorf("expected orderType 'asap', got %s", order.OrderType)
	}
	// MO-024: the confirmation carries the same summary fields as the list.
	if order.BusinessName != "Test Burger Joint" || order.LocationName != "Main Street" || order.ItemCount != 1 {
		t.Errorf("summary fields: business=%q location=%q itemCount=%d",
			order.BusinessName, order.LocationName, order.ItemCount)
	}
	if order.Status != "pending" {
		t.Errorf("expected status 'pending', got %s", order.Status)
	}
	if order.PaymentStatus != "captured" {
		t.Errorf("expected paymentStatus 'captured', got %s", order.PaymentStatus)
	}
	if len(order.LineItems) != 1 {
		t.Errorf("expected 1 line item, got %d", len(order.LineItems))
	}

	// No quoteId → deprecated path: tax comes from the TaxProvider using the
	// location's rate (9% of 995 = 89.55 → 90, half-up), not a hardcoded rate.
	if got := w3.Header().Get("Deprecation"); got != "true" {
		t.Errorf("expected Deprecation: true header on the no-quoteId path, got %q", got)
	}
	if order.SubtotalMinorUnits != 995 || order.TaxMinorUnits != 90 || order.TipMinorUnits != 0 || order.TotalMinorUnits != 1085 {
		t.Errorf("totals: subtotal=%d tax=%d tip=%d total=%d, want 995/90/0/1085",
			order.SubtotalMinorUnits, order.TaxMinorUnits, order.TipMinorUnits, order.TotalMinorUnits)
	}
	if order.TaxProvider == nil || *order.TaxProvider != "manual" {
		t.Errorf("expected taxProvider manual, got %v", order.TaxProvider)
	}
}

func TestCreateOrder_OrderAhead(t *testing.T) {
	h, database := setupTestOrderHandler(t)
	cartHandler := NewCartHandler(database)

	// Seed test data
	customer, _ := db.CreateCustomer(database, "Riley")
	business, _ := db.CreateBusiness(database, "Test Sushi Bar", nil)
	location, _ := db.CreateLocation(database, business.ID, "Downtown", nil)
	// New locations have no tax rate; the no-quoteId path needs one.
	mustExec(t, database, `UPDATE locations SET tax_rate_milli_percent = 9000 WHERE id = ?`, location.ID)
	menu, _ := db.CreateProductMenu(database, business.ID, "Dinner", nil, true, 0)
	category, _ := db.CreateCategory(database, menu.ID, "Rolls", nil, true, 0)
	item, _ := db.CreateItem(database, category.ID, "California Roll", nil, 1295, "USD", nil, nil, true, false, 0)

	// Create cart and add item
	req1 := httptest.NewRequest(http.MethodPost, "/api/customer/"+customer.ID+"/business/"+business.ID+"/cart", nil)
	req1.SetPathValue("customerId", customer.ID)
	req1.SetPathValue("businessId", business.ID)
	w1 := httptest.NewRecorder()
	cartHandler.HandleCreateOrGetCart(w1, req1)

	var cart cartWithItemsResponse
	json.NewDecoder(w1.Body).Decode(&cart)

	addBody := `{"itemId": "` + item.ID + `", "quantity": 2, "modifiers": []}`
	req2 := httptest.NewRequest(http.MethodPost, "/api/cart/"+cart.ID+"/line-items", bytes.NewBufferString(addBody))
	req2.SetPathValue("cartId", cart.ID)
	w2 := httptest.NewRecorder()
	cartHandler.HandleAddLineItem(w2, req2)

	// Create order-ahead order. Since MO-010 the time must be a valid future
	// slot (15-minute grid, after the earliest slot, within 7 days), so pin
	// the handler clock and pick a slot two hours later. The location has no
	// hours configured, so any time of day is inside hours.
	h.now = func() time.Time { return time.Date(2026, 12, 5, 20, 21, 0, 0, time.UTC) }
	orderBody := `{
		"cartId": "` + cart.ID + `",
		"locationId": "` + location.ID + `",
		"orderType": "order-ahead",
		"requestedPickupTime": "2026-12-05T22:30:00Z",
		"paymentProvider": "stub"
	}`
	req3 := httptest.NewRequest(http.MethodPost, "/api/orders", bytes.NewBufferString(orderBody))
	w3 := httptest.NewRecorder()

	h.HandleCreateOrder(w3, req3)

	if w3.Code != http.StatusCreated {
		t.Fatalf("expected status 201, got %d: %s", w3.Code, w3.Body.String())
	}

	var order orderWithItemsResponse
	json.NewDecoder(w3.Body).Decode(&order)

	if order.OrderType != "order-ahead" {
		t.Errorf("expected orderType 'order-ahead', got %s", order.OrderType)
	}
	if order.RequestedPickupTime == nil {
		t.Error("expected requestedPickupTime to be set")
	}
}

// =============================================================================
// GET /api/order/{orderId} — Get Order
// =============================================================================

func TestGetOrder_Success(t *testing.T) {
	h, database := setupTestOrderHandler(t)
	cartHandler := NewCartHandler(database)

	// Seed test data and create order
	customer, _ := db.CreateCustomer(database, "Sam")
	business, _ := db.CreateBusiness(database, "Test Taco Stand", nil)
	location, _ := db.CreateLocation(database, business.ID, "Food Court", nil)
	// New locations have no tax rate; the no-quoteId path needs one.
	mustExec(t, database, `UPDATE locations SET tax_rate_milli_percent = 9000 WHERE id = ?`, location.ID)
	menu, _ := db.CreateProductMenu(database, business.ID, "Menu", nil, true, 0)
	category, _ := db.CreateCategory(database, menu.ID, "Tacos", nil, true, 0)
	item, _ := db.CreateItem(database, category.ID, "Fish Taco", nil, 495, "USD", nil, nil, true, false, 0)

	req1 := httptest.NewRequest(http.MethodPost, "/api/customer/"+customer.ID+"/business/"+business.ID+"/cart", nil)
	req1.SetPathValue("customerId", customer.ID)
	req1.SetPathValue("businessId", business.ID)
	w1 := httptest.NewRecorder()
	cartHandler.HandleCreateOrGetCart(w1, req1)

	var cart cartWithItemsResponse
	json.NewDecoder(w1.Body).Decode(&cart)

	addBody := `{"itemId": "` + item.ID + `", "quantity": 3, "modifiers": []}`
	req2 := httptest.NewRequest(http.MethodPost, "/api/cart/"+cart.ID+"/line-items", bytes.NewBufferString(addBody))
	req2.SetPathValue("cartId", cart.ID)
	w2 := httptest.NewRecorder()
	cartHandler.HandleAddLineItem(w2, req2)

	orderBody := `{
		"cartId": "` + cart.ID + `",
		"locationId": "` + location.ID + `",
		"orderType": "asap",
		"paymentProvider": "stub"
	}`
	req3 := httptest.NewRequest(http.MethodPost, "/api/orders", bytes.NewBufferString(orderBody))
	w3 := httptest.NewRecorder()
	h.HandleCreateOrder(w3, req3)

	var createdOrder orderWithItemsResponse
	json.NewDecoder(w3.Body).Decode(&createdOrder)

	// Get order
	req4 := httptest.NewRequest(http.MethodGet, "/api/order/"+createdOrder.ID, nil)
	req4.SetPathValue("orderId", createdOrder.ID)
	w4 := httptest.NewRecorder()

	h.HandleGetOrder(w4, req4)

	if w4.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", w4.Code, w4.Body.String())
	}

	var fetchedOrder orderWithItemsResponse
	json.NewDecoder(w4.Body).Decode(&fetchedOrder)

	if fetchedOrder.ID != createdOrder.ID {
		t.Errorf("expected order ID %s, got %s", createdOrder.ID, fetchedOrder.ID)
	}
}

// =============================================================================
// PUT /api/order/{orderId}/status — Update Order Status
// =============================================================================

func TestUpdateOrderStatus_Success(t *testing.T) {
	h, database := setupTestOrderHandler(t)
	cartHandler := NewCartHandler(database)

	// Seed test data and create order
	customer, _ := db.CreateCustomer(database, "Jamie")
	business, _ := db.CreateBusiness(database, "Test Diner", nil)
	location, _ := db.CreateLocation(database, business.ID, "Highway 101", nil)
	// New locations have no tax rate; the no-quoteId path needs one.
	mustExec(t, database, `UPDATE locations SET tax_rate_milli_percent = 9000 WHERE id = ?`, location.ID)
	menu, _ := db.CreateProductMenu(database, business.ID, "Breakfast", nil, true, 0)
	category, _ := db.CreateCategory(database, menu.ID, "Pancakes", nil, true, 0)
	item, _ := db.CreateItem(database, category.ID, "Buttermilk Stack", nil, 795, "USD", nil, nil, true, false, 0)

	req1 := httptest.NewRequest(http.MethodPost, "/api/customer/"+customer.ID+"/business/"+business.ID+"/cart", nil)
	req1.SetPathValue("customerId", customer.ID)
	req1.SetPathValue("businessId", business.ID)
	w1 := httptest.NewRecorder()
	cartHandler.HandleCreateOrGetCart(w1, req1)

	var cart cartWithItemsResponse
	json.NewDecoder(w1.Body).Decode(&cart)

	addBody := `{"itemId": "` + item.ID + `", "quantity": 1, "modifiers": []}`
	req2 := httptest.NewRequest(http.MethodPost, "/api/cart/"+cart.ID+"/line-items", bytes.NewBufferString(addBody))
	req2.SetPathValue("cartId", cart.ID)
	w2 := httptest.NewRecorder()
	cartHandler.HandleAddLineItem(w2, req2)

	orderBody := `{
		"cartId": "` + cart.ID + `",
		"locationId": "` + location.ID + `",
		"orderType": "asap",
		"paymentProvider": "stub"
	}`
	req3 := httptest.NewRequest(http.MethodPost, "/api/orders", bytes.NewBufferString(orderBody))
	w3 := httptest.NewRecorder()
	h.HandleCreateOrder(w3, req3)

	var order orderWithItemsResponse
	json.NewDecoder(w3.Body).Decode(&order)

	// Update order status to confirmed
	updateBody := `{"status": "confirmed"}`
	req4 := httptest.NewRequest(http.MethodPut, "/api/order/"+order.ID+"/status", bytes.NewBufferString(updateBody))
	req4.SetPathValue("orderId", order.ID)
	w4 := httptest.NewRecorder()

	h.HandleUpdateOrderStatus(w4, req4)

	if w4.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", w4.Code, w4.Body.String())
	}

	var updatedOrder orderWithItemsResponse
	json.NewDecoder(w4.Body).Decode(&updatedOrder)

	if updatedOrder.Status != "confirmed" {
		t.Errorf("expected status 'confirmed', got %s", updatedOrder.Status)
	}
}

// =============================================================================
// PUT /api/order/{orderId}/cancel — Cancel Order
// =============================================================================

func TestCancelOrder_Success(t *testing.T) {
	h, database := setupTestOrderHandler(t)
	cartHandler := NewCartHandler(database)

	// Seed test data and create order
	customer, _ := db.CreateCustomer(database, "Drew")
	business, _ := db.CreateBusiness(database, "Test Food Truck", nil)
	location, _ := db.CreateLocation(database, business.ID, "Park Location", nil)
	// New locations have no tax rate; the no-quoteId path needs one.
	mustExec(t, database, `UPDATE locations SET tax_rate_milli_percent = 9000 WHERE id = ?`, location.ID)
	menu, _ := db.CreateProductMenu(database, business.ID, "Street Food", nil, true, 0)
	category, _ := db.CreateCategory(database, menu.ID, "Sandwiches", nil, true, 0)
	item, _ := db.CreateItem(database, category.ID, "Pulled Pork", nil, 1095, "USD", nil, nil, true, false, 0)

	req1 := httptest.NewRequest(http.MethodPost, "/api/customer/"+customer.ID+"/business/"+business.ID+"/cart", nil)
	req1.SetPathValue("customerId", customer.ID)
	req1.SetPathValue("businessId", business.ID)
	w1 := httptest.NewRecorder()
	cartHandler.HandleCreateOrGetCart(w1, req1)

	var cart cartWithItemsResponse
	json.NewDecoder(w1.Body).Decode(&cart)

	addBody := `{"itemId": "` + item.ID + `", "quantity": 1, "modifiers": []}`
	req2 := httptest.NewRequest(http.MethodPost, "/api/cart/"+cart.ID+"/line-items", bytes.NewBufferString(addBody))
	req2.SetPathValue("cartId", cart.ID)
	w2 := httptest.NewRecorder()
	cartHandler.HandleAddLineItem(w2, req2)

	orderBody := `{
		"cartId": "` + cart.ID + `",
		"locationId": "` + location.ID + `",
		"orderType": "asap",
		"paymentProvider": "stub"
	}`
	req3 := httptest.NewRequest(http.MethodPost, "/api/orders", bytes.NewBufferString(orderBody))
	w3 := httptest.NewRecorder()
	h.HandleCreateOrder(w3, req3)

	var order orderWithItemsResponse
	json.NewDecoder(w3.Body).Decode(&order)

	// Cancel order
	req4 := httptest.NewRequest(http.MethodPut, "/api/order/"+order.ID+"/cancel", nil)
	req4.SetPathValue("orderId", order.ID)
	w4 := httptest.NewRecorder()

	h.HandleCancelOrder(w4, req4)

	if w4.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", w4.Code, w4.Body.String())
	}

	var cancelledOrder orderWithItemsResponse
	json.NewDecoder(w4.Body).Decode(&cancelledOrder)

	if cancelledOrder.Status != "cancelled" {
		t.Errorf("expected status 'cancelled', got %s", cancelledOrder.Status)
	}
	if cancelledOrder.PaymentStatus != "refunded" {
		t.Errorf("expected paymentStatus 'refunded', got %s", cancelledOrder.PaymentStatus)
	}
}

// =============================================================================
// MO-019: orders priced from the checkout quote, with tips
//
// These tests reuse quoteFixture (checkout_quote_test.go): a café at 9.5%
// (grocery 0%) selling the contract's worked-example items, with a
// FakeProvider for tax and a fixed clock.
// =============================================================================

// recordingPaymentProvider records every payment intent so tests can check
// the charged amount equals the order total.
type recordingPaymentProvider struct {
	amounts     []int
	currencies  []string
	captures    int
	refunds     []int
	failCapture bool
}

func (p *recordingPaymentProvider) CreatePaymentIntent(amount int, currency string, _ map[string]string) (string, error) {
	p.amounts = append(p.amounts, amount)
	p.currencies = append(p.currencies, currency)
	return "pi_test_" + strconv.Itoa(len(p.amounts)), nil
}

func (p *recordingPaymentProvider) CapturePayment(string) error {
	if p.failCapture {
		return errors.New("card declined")
	}
	p.captures++
	return nil
}

func (p *recordingPaymentProvider) RefundPayment(_ string, amount int) error {
	p.refunds = append(p.refunds, amount)
	return nil
}

// orderFixture is a quoteFixture plus an OrderHandler that shares its tax
// provider and clock, and charges through a recordingPaymentProvider.
type orderFixture struct {
	*quoteFixture
	orders *OrderHandler
	pay    *recordingPaymentProvider
}

func newOrderFixture(t *testing.T) *orderFixture {
	t.Helper()
	qf := newQuoteFixture(t)
	h := NewOrderHandler(qf.db)
	h.Tax = qf.fake
	h.now = func() time.Time { return qf.now }
	pay := &recordingPaymentProvider{}
	h.PaymentProviders["stub"] = pay
	return &orderFixture{quoteFixture: qf, orders: h, pay: pay}
}

// place POSTs /api/orders for the fixture cart + location. extra fields
// (quoteId, tipMinorUnits, …) are merged into the body; a nil value removes
// the field.
func (f *orderFixture) place(t *testing.T, extra map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{
		"cartId":          f.cartID,
		"locationId":      f.locationID,
		"orderType":       "asap",
		"paymentProvider": "stub",
	}
	for k, v := range extra {
		if v == nil {
			delete(body, k)
		} else {
			body[k] = v
		}
	}
	raw, _ := json.Marshal(body)
	return f.placeRaw(t, string(raw))
}

func (f *orderFixture) placeRaw(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/orders", bytes.NewBufferString(body))
	w := httptest.NewRecorder()
	f.orders.HandleCreateOrder(w, req)
	return w
}

// expectCode asserts an error response's status and machine-readable code.
func expectCode(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("expected %d %s, got %d: %s", status, code, w.Code, w.Body.String())
	}
	if got := decodeErr(t, w.Body.Bytes())["code"]; got != code {
		t.Fatalf("expected code %s, got %v (%s)", code, got, w.Body.String())
	}
}

// expectNothingCharged asserts no payment intent was created or captured and
// the quote is still unused.
func (f *orderFixture) expectNothingCharged(t *testing.T, quoteID string) {
	t.Helper()
	if len(f.pay.amounts) != 0 || f.pay.captures != 0 {
		t.Errorf("expected no charge, got intents=%v captures=%d", f.pay.amounts, f.pay.captures)
	}
	if quoteID == "" {
		return
	}
	var usedAt sql.NullTime
	if err := f.db.QueryRow(`SELECT used_at FROM checkout_quotes WHERE id = ?`, quoteID).Scan(&usedAt); err != nil {
		t.Fatalf("load quote: %v", err)
	}
	if usedAt.Valid {
		t.Errorf("expected quote %s to stay unused", quoteID)
	}
}

func decodeOrder(t *testing.T, w *httptest.ResponseRecorder) orderWithItemsResponse {
	t.Helper()
	var o orderWithItemsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &o); err != nil {
		t.Fatalf("decode order: %v (%s)", err, w.Body.String())
	}
	return o
}

// The contract's worked example end to end: 2 lattes + beans, 15% tip.
// subtotal 2650 + tax 100 + fees 0 = 2750 before tip; + 398 tip = 3148.
func TestCreateOrder_WithQuoteAndTip_ContractWorkedExample(t *testing.T) {
	f := newOrderFixture(t)
	f.addLine(t, f.latteID, 2)
	f.addLine(t, f.beansID, 1)
	q := f.quote(t)

	w := f.place(t, map[string]any{"quoteId": q.QuoteID, "tipMinorUnits": 398})
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Deprecation"); got != "" {
		t.Errorf("expected no Deprecation header with a quoteId, got %q", got)
	}
	o := decodeOrder(t, w)

	if o.SubtotalMinorUnits != 2650 || o.TaxMinorUnits != 100 || o.FeesMinorUnits != 0 ||
		o.TipMinorUnits != 398 || o.TotalMinorUnits != 3148 {
		t.Fatalf("totals: subtotal=%d tax=%d fees=%d tip=%d total=%d, want 2650/100/0/398/3148",
			o.SubtotalMinorUnits, o.TaxMinorUnits, o.FeesMinorUnits, o.TipMinorUnits, o.TotalMinorUnits)
	}
	if o.TotalMinorUnits != q.TotalBeforeTipMinorUnits+398 {
		t.Errorf("total %d != quote.totalBeforeTip %d + tip 398", o.TotalMinorUnits, q.TotalBeforeTipMinorUnits)
	}
	wantBreakdown := []taxBreakdownEntryResp{{Label: "Sales tax (9.5%)", RatePercent: 9.5, AmountMinorUnits: 100}}
	if !reflect.DeepEqual(o.TaxBreakdown, wantBreakdown) {
		t.Errorf("taxBreakdown = %+v, want %+v", o.TaxBreakdown, wantBreakdown)
	}
	if o.TaxProvider == nil || *o.TaxProvider != "manual" {
		t.Errorf("taxProvider = %v, want manual", o.TaxProvider)
	}

	// The payment intent is for exactly the order total.
	if !reflect.DeepEqual(f.pay.amounts, []int{3148}) || f.pay.captures != 1 {
		t.Errorf("payment intents = %v (captures %d), want [3148] captured once", f.pay.amounts, f.pay.captures)
	}
	if f.pay.currencies[0] != "USD" {
		t.Errorf("payment currency = %s, want USD", f.pay.currencies[0])
	}

	// Line items are snapshotted, with per-line tax copied from the quote.
	if len(o.LineItems) != 2 {
		t.Fatalf("expected 2 line items, got %d", len(o.LineItems))
	}
	lineTax := map[string]int{}
	rows, _ := f.db.Query(`SELECT item_id, tax_minor_units FROM order_line_items WHERE order_id = ?`, o.ID)
	for rows.Next() {
		var itemID string
		var tx int
		rows.Scan(&itemID, &tx)
		lineTax[itemID] = tx
	}
	rows.Close()
	if lineTax[f.latteID] != 100 || lineTax[f.beansID] != 0 {
		t.Errorf("per-line tax snapshot = %v, want latte 100 / beans 0", lineTax)
	}

	// The order row remembers the quote (one order per quote).
	var quoteID, provider, breakdown string
	var tip, fees int
	f.db.QueryRow(`SELECT quote_id, tax_provider, tax_breakdown, tip_minor_units, fees_minor_units FROM orders WHERE id = ?`, o.ID).
		Scan(&quoteID, &provider, &breakdown, &tip, &fees)
	if quoteID != q.QuoteID || provider != "manual" || tip != 398 || fees != 0 {
		t.Errorf("order row: quote_id=%s provider=%s tip=%d fees=%d", quoteID, provider, tip, fees)
	}

	// GET order, customer history and the kiosk live list all show the tip.
	req := httptest.NewRequest(http.MethodGet, "/api/order/"+o.ID, nil)
	req.SetPathValue("orderId", o.ID)
	gw := httptest.NewRecorder()
	f.orders.HandleGetOrder(gw, req)
	got := decodeOrder(t, gw)
	if got.TipMinorUnits != 398 || got.TotalMinorUnits != 3148 || !reflect.DeepEqual(got.TaxBreakdown, wantBreakdown) {
		t.Errorf("GET order: tip=%d total=%d breakdown=%+v", got.TipMinorUnits, got.TotalMinorUnits, got.TaxBreakdown)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/location/"+f.locationID+"/orders", nil)
	req.SetPathValue("locationId", f.locationID)
	lw := httptest.NewRecorder()
	f.orders.HandleListLocationOrders(lw, req)
	var kiosk []orderWithItemsResponse
	json.Unmarshal(lw.Body.Bytes(), &kiosk)
	if len(kiosk) != 1 || kiosk[0].TipMinorUnits != 398 || kiosk[0].FeesMinorUnits != 0 || len(kiosk[0].TaxBreakdown) != 1 {
		t.Errorf("kiosk live orders = %+v, want one order with tip 398", kiosk)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/customer/"+o.CustomerID+"/orders", nil)
	req.SetPathValue("customerId", o.CustomerID)
	cw := httptest.NewRecorder()
	f.orders.HandleListCustomerOrders(cw, req)
	var history []orderWithItemsResponse
	json.Unmarshal(cw.Body.Bytes(), &history)
	if len(history) != 1 || history[0].TipMinorUnits != 398 {
		t.Errorf("customer orders = %+v, want one order with tip 398", history)
	}
}

// No tip sent → tip 0 and total = totalBeforeTip.
func TestCreateOrder_WithQuoteNoTip(t *testing.T) {
	f := newOrderFixture(t)
	f.addLine(t, f.latteID, 1) // 525, tax floor((525*9500+50000)/100000) = 50
	q := f.quote(t)

	w := f.place(t, map[string]any{"quoteId": q.QuoteID})
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	o := decodeOrder(t, w)
	if o.TipMinorUnits != 0 || o.TotalMinorUnits != q.TotalBeforeTipMinorUnits || o.TotalMinorUnits != 575 {
		t.Errorf("tip=%d total=%d, want 0 / 575", o.TipMinorUnits, o.TotalMinorUnits)
	}
	if !reflect.DeepEqual(f.pay.amounts, []int{575}) {
		t.Errorf("payment intents = %v, want [575]", f.pay.amounts)
	}
}

// The quote's tax is used even if the location rate changed since: the
// quoted tax is honored until the quote expires (contract).
func TestCreateOrder_UsesQuotedTaxNotCurrentRate(t *testing.T) {
	f := newOrderFixture(t)
	f.addLine(t, f.latteID, 2)
	q := f.quote(t) // 1050 @ 9.5% → 100
	mustExec(t, f.db, `UPDATE locations SET tax_rate_milli_percent = 20000 WHERE id = ?`, f.locationID)

	w := f.place(t, map[string]any{"quoteId": q.QuoteID})
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	if o := decodeOrder(t, w); o.TaxMinorUnits != 100 || o.TotalMinorUnits != 1150 {
		t.Errorf("tax=%d total=%d, want the quoted 100 / 1150", o.TaxMinorUnits, o.TotalMinorUnits)
	}
}

// Cart changed after the quote → 409 QUOTE_STALE, nothing charged.
func TestCreateOrder_StaleFingerprint(t *testing.T) {
	f := newOrderFixture(t)
	f.addLine(t, f.latteID, 1)
	q := f.quote(t)
	f.addLine(t, f.beansID, 1) // cart changed

	w := f.place(t, map[string]any{"quoteId": q.QuoteID, "tipMinorUnits": 100})
	expectCode(t, w, http.StatusConflict, codeQuoteStale)
	f.expectNothingCharged(t, q.QuoteID)
}

// A menu price change after the quote also makes it stale.
func TestCreateOrder_StaleAfterPriceChange(t *testing.T) {
	f := newOrderFixture(t)
	f.addLine(t, f.latteID, 1)
	q := f.quote(t)
	mustExec(t, f.db, `UPDATE items SET price_minor_units = 600 WHERE id = ?`, f.latteID)

	expectCode(t, f.place(t, map[string]any{"quoteId": q.QuoteID}), http.StatusConflict, codeQuoteStale)
	f.expectNothingCharged(t, q.QuoteID)
}

// Expired quote (15 minutes) → 409 QUOTE_STALE.
func TestCreateOrder_ExpiredQuote(t *testing.T) {
	f := newOrderFixture(t)
	f.addLine(t, f.latteID, 1)
	q := f.quote(t)

	// Exactly at expiresAt is already expired.
	f.orders.now = func() time.Time { return f.now.Add(quoteTTL) }
	expectCode(t, f.place(t, map[string]any{"quoteId": q.QuoteID}), http.StatusConflict, codeQuoteStale)
	f.expectNothingCharged(t, q.QuoteID)

	// One second before expiry still works.
	f.orders.now = func() time.Time { return f.now.Add(quoteTTL - time.Second) }
	if w := f.place(t, map[string]any{"quoteId": q.QuoteID}); w.Code != http.StatusCreated {
		t.Fatalf("expected 201 just before expiry, got %d: %s", w.Code, w.Body.String())
	}
}

// Unknown quote, wrong location → 409 QUOTE_STALE; another cart's quote →
// 400 QUOTE_CART_MISMATCH.
func TestCreateOrder_QuoteIdentityChecks(t *testing.T) {
	f := newOrderFixture(t)
	f.addLine(t, f.latteID, 1)
	q := f.quote(t)

	expectCode(t, f.place(t, map[string]any{"quoteId": "00000000-0000-0000-0000-000000000000"}),
		http.StatusConflict, codeQuoteStale)

	otherLoc, _ := db.CreateLocation(f.db, f.businessID, "Second St", nil)
	expectCode(t, f.place(t, map[string]any{"quoteId": q.QuoteID, "locationId": otherLoc.ID}),
		http.StatusConflict, codeQuoteStale)

	// A second customer's cart in the same shop, with its own quote.
	other, _ := db.CreateCustomer(f.db, "Riley")
	req := httptest.NewRequest(http.MethodPost, "/cart", nil)
	req.SetPathValue("customerId", other.ID)
	req.SetPathValue("businessId", f.businessID)
	cw := httptest.NewRecorder()
	f.carts.HandleCreateOrGetCart(cw, req)
	var otherCart cartWithItemsResponse
	json.NewDecoder(cw.Body).Decode(&otherCart)
	body, _ := json.Marshal(map[string]any{"itemId": f.latteID, "quantity": 1})
	req = httptest.NewRequest(http.MethodPost, "/line-items", bytes.NewReader(body))
	req.SetPathValue("cartId", otherCart.ID)
	f.carts.HandleAddLineItem(httptest.NewRecorder(), req)
	code, raw := f.quoteRaw(t, otherCart.ID, `{"locationId":"`+f.locationID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("other quote: %d %s", code, raw)
	}
	var otherQuote checkoutQuoteResp
	json.Unmarshal(raw, &otherQuote)

	expectCode(t, f.place(t, map[string]any{"quoteId": otherQuote.QuoteID}),
		http.StatusBadRequest, codeQuoteCartMismatch)
	f.expectNothingCharged(t, q.QuoteID)
}

// Double submit with the same quote → 409 QUOTE_ALREADY_USED, charged once.
func TestCreateOrder_ReusedQuote(t *testing.T) {
	f := newOrderFixture(t)
	f.addLine(t, f.latteID, 1)
	q := f.quote(t)

	if w := f.place(t, map[string]any{"quoteId": q.QuoteID}); w.Code != http.StatusCreated {
		t.Fatalf("first order: %d %s", w.Code, w.Body.String())
	}
	expectCode(t, f.place(t, map[string]any{"quoteId": q.QuoteID}), http.StatusConflict, codeQuoteAlreadyUsed)
	if len(f.pay.amounts) != 1 {
		t.Errorf("expected exactly one charge, got %v", f.pay.amounts)
	}
}

// A quote marked used (e.g. a concurrent request claimed it) whose cart still
// exists → 409 QUOTE_ALREADY_USED.
func TestCreateOrder_QuoteMarkedUsed(t *testing.T) {
	f := newOrderFixture(t)
	f.addLine(t, f.latteID, 1)
	q := f.quote(t)
	mustExec(t, f.db, `UPDATE checkout_quotes SET used_at = ? WHERE id = ?`, f.now, q.QuoteID)

	expectCode(t, f.place(t, map[string]any{"quoteId": q.QuoteID}), http.StatusConflict, codeQuoteAlreadyUsed)
	if len(f.pay.amounts) != 0 {
		t.Errorf("expected no charge, got %v", f.pay.amounts)
	}
}

// Invalid tips → 400 TIP_INVALID (contract), nothing charged, quote unused.
func TestCreateOrder_InvalidTips(t *testing.T) {
	f := newOrderFixture(t)
	f.addLine(t, f.latteID, 2) // subtotal 1050 → max tip = max(1050, 10000) = 10000
	q := f.quote(t)
	if q.MaxTipMinorUnits != 10000 {
		t.Fatalf("maxTip = %d, want 10000", q.MaxTipMinorUnits)
	}

	for name, tip := range map[string]string{
		"negative":       `-1`,
		"not an integer": `1.5`,
		"over the cap":   `10001`,
		"string":         `"abc"`,
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"cartId":"` + f.cartID + `","locationId":"` + f.locationID +
				`","orderType":"asap","paymentProvider":"stub","quoteId":"` + q.QuoteID + `","tipMinorUnits":` + tip + `}`
			w := f.placeRaw(t, body)
			if name == "string" {
				// A JSON string where a number belongs fails body decoding.
				if w.Code != http.StatusBadRequest {
					t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
				}
			} else {
				expectCode(t, w, http.StatusBadRequest, codeTipInvalid)
			}
			f.expectNothingCharged(t, q.QuoteID)
		})
	}

	// Exactly the cap is allowed.
	w := f.place(t, map[string]any{"quoteId": q.QuoteID, "tipMinorUnits": 10000})
	if w.Code != http.StatusCreated {
		t.Fatalf("tip at cap: expected 201, got %d: %s", w.Code, w.Body.String())
	}
	if o := decodeOrder(t, w); o.TotalMinorUnits != q.TotalBeforeTipMinorUnits+10000 {
		t.Errorf("total = %d, want %d", o.TotalMinorUnits, q.TotalBeforeTipMinorUnits+10000)
	}
}

// When the subtotal is over $100 the cap is the subtotal.
func TestCreateOrder_TipCapIsSubtotalWhenLarger(t *testing.T) {
	f := newOrderFixture(t)
	f.addLine(t, f.beansID, 7) // 11200
	q := f.quote(t)

	expectCode(t, f.place(t, map[string]any{"quoteId": q.QuoteID, "tipMinorUnits": 11201}),
		http.StatusBadRequest, codeTipInvalid)
	if w := f.place(t, map[string]any{"quoteId": q.QuoteID, "tipMinorUnits": 11200}); w.Code != http.StatusCreated {
		t.Fatalf("tip = subtotal: expected 201, got %d: %s", w.Code, w.Body.String())
	}
}

// No quoteId (deprecated for one release): the server quotes internally with
// the TaxProvider, accepts a tip, and flags the response.
func TestCreateOrder_LegacyNoQuoteID(t *testing.T) {
	f := newOrderFixture(t)
	f.addLine(t, f.latteID, 2)
	f.addLine(t, f.beansID, 1)

	w := f.place(t, map[string]any{"tipMinorUnits": 398})
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Deprecation"); got != "true" {
		t.Errorf("expected Deprecation: true, got %q", got)
	}
	o := decodeOrder(t, w)
	if o.SubtotalMinorUnits != 2650 || o.TaxMinorUnits != 100 || o.TipMinorUnits != 398 || o.TotalMinorUnits != 3148 {
		t.Errorf("totals: %d/%d/%d/%d, want 2650/100/398/3148",
			o.SubtotalMinorUnits, o.TaxMinorUnits, o.TipMinorUnits, o.TotalMinorUnits)
	}
	if len(f.fake.Requests) != 1 {
		t.Errorf("expected the tax provider to be called once, got %d", len(f.fake.Requests))
	}
	if !reflect.DeepEqual(f.pay.amounts, []int{3148}) {
		t.Errorf("payment intents = %v, want [3148]", f.pay.amounts)
	}
	// It is linked to a server-made quote, so it can't be replayed either.
	var quoteID sql.NullString
	f.db.QueryRow(`SELECT quote_id FROM orders WHERE id = ?`, o.ID).Scan(&quoteID)
	if !quoteID.Valid || quoteID.String == "" {
		t.Error("expected the legacy order to record its internal quote_id")
	}
}

// Legacy path: provider failure → 502 TAX_UNAVAILABLE (never 0 tax), no charge.
func TestCreateOrder_LegacyTaxUnavailable(t *testing.T) {
	f := newOrderFixture(t)
	f.addLine(t, f.latteID, 1)
	f.fake.Err = errors.New("stripe down")

	expectCode(t, f.place(t, nil), http.StatusBadGateway, codeTaxUnavailable)
	f.expectNothingCharged(t, "")
}

// Legacy path: tip limit applies too.
func TestCreateOrder_LegacyTipOverCap(t *testing.T) {
	f := newOrderFixture(t)
	f.addLine(t, f.latteID, 1)
	expectCode(t, f.place(t, map[string]any{"tipMinorUnits": 10001}), http.StatusBadRequest, codeTipInvalid)
	f.expectNothingCharged(t, "")
}

// Request / cart checks come first and use the contract's codes.
func TestCreateOrder_RequestAndCartErrors(t *testing.T) {
	f := newOrderFixture(t)

	expectCode(t, f.placeRaw(t, `not json`), http.StatusBadRequest, codeInvalidRequest)
	expectCode(t, f.place(t, map[string]any{"cartId": nil}), http.StatusBadRequest, codeInvalidRequest)
	expectCode(t, f.place(t, map[string]any{"cartId": "nope"}), http.StatusNotFound, codeCartNotFound)
	// Cart exists but is empty.
	expectCode(t, f.place(t, nil), http.StatusUnprocessableEntity, codeCartEmpty)
}

// A failed payment doesn't consume the quote; retrying with it works.
func TestCreateOrder_PaymentFailureReleasesQuote(t *testing.T) {
	f := newOrderFixture(t)
	f.addLine(t, f.latteID, 1)
	q := f.quote(t)

	f.pay.failCapture = true
	if w := f.place(t, map[string]any{"quoteId": q.QuoteID}); w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 payment failed, got %d: %s", w.Code, w.Body.String())
	}
	var usedAt sql.NullTime
	f.db.QueryRow(`SELECT used_at FROM checkout_quotes WHERE id = ?`, q.QuoteID).Scan(&usedAt)
	if usedAt.Valid {
		t.Fatal("quote should be released after a failed payment")
	}

	f.pay.failCapture = false
	if w := f.place(t, map[string]any{"quoteId": q.QuoteID}); w.Code != http.StatusCreated {
		t.Fatalf("retry: expected 201, got %d: %s", w.Code, w.Body.String())
	}
}

// stripeLikeTaxProvider reports itself as "stripe", returns a calculation ID,
// and records tax transactions — enough to exercise the post-payment hook.
type stripeLikeTaxProvider struct {
	*tax.FakeProvider
	recorded []string // "calculationID→reference"
}

func (p *stripeLikeTaxProvider) Calculate(ctx context.Context, req tax.TaxRequest) (tax.TaxResult, error) {
	res, err := p.FakeProvider.Calculate(ctx, req)
	res.CalculationID = "taxcalc_test_123"
	return res, err
}

func (p *stripeLikeTaxProvider) RecordTransaction(_ context.Context, calculationID, reference string) error {
	p.recorded = append(p.recorded, calculationID+"→"+reference)
	return nil
}

// Stripe tax: after payment, the calculation is recorded as a transaction
// with the order ID as reference. Manual: nothing is recorded.
func TestCreateOrder_RecordsStripeTaxTransaction(t *testing.T) {
	f := newOrderFixture(t)
	stripe := &stripeLikeTaxProvider{FakeProvider: &tax.FakeProvider{ProviderName: tax.ProviderStripe}}
	f.quotes.Tax = stripe
	f.orders.Tax = stripe
	f.addLine(t, f.latteID, 1)
	q := f.quote(t)

	w := f.place(t, map[string]any{"quoteId": q.QuoteID})
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	o := decodeOrder(t, w)
	if want := []string{"taxcalc_test_123→" + o.ID}; !reflect.DeepEqual(stripe.recorded, want) {
		t.Errorf("recorded = %v, want %v", stripe.recorded, want)
	}
	if o.TaxProvider == nil || *o.TaxProvider != "stripe" {
		t.Errorf("taxProvider = %v, want stripe", o.TaxProvider)
	}
}

func TestCreateOrder_ManualProviderRecordsNothing(t *testing.T) {
	f := newOrderFixture(t)
	manual := &stripeLikeTaxProvider{FakeProvider: &tax.FakeProvider{}} // name "manual"
	f.quotes.Tax = manual
	f.orders.Tax = manual
	f.addLine(t, f.latteID, 1)
	q := f.quote(t)

	if w := f.place(t, map[string]any{"quoteId": q.QuoteID}); w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	if len(manual.recorded) != 0 {
		t.Errorf("manual provider should record nothing, got %v", manual.recorded)
	}
}

// =============================================================================
// GET /api/customer/{customerId}/orders — Orders screen list (MO-024)
// =============================================================================

// listFixture seeds a customer with orders at known times so ordering and
// paging can be asserted exactly.
type listFixture struct {
	h          *OrderHandler
	db         *sql.DB
	customerID string
	otherID    string
	businessID string
	locationID string
	itemID     string
	base       time.Time
}

func newListFixture(t *testing.T) *listFixture {
	t.Helper()
	h, database := setupTestOrderHandler(t)
	customer, _ := db.CreateCustomer(database, "Robin")
	other, _ := db.CreateCustomer(database, "Sam")
	business, _ := db.CreateBusiness(database, "Brew & Bytes Coffee", nil)
	location, _ := db.CreateLocation(database, business.ID, "Downtown", nil)
	mustExec(t, database, `UPDATE locations SET street = '123 Main St', street2 = 'Suite 4',
		city = 'Springfield', state = 'IL', postal_code = '62701' WHERE id = ?`, location.ID)
	menu, _ := db.CreateProductMenu(database, business.ID, "Menu", nil, true, 0)
	cat, _ := db.CreateCategory(database, menu.ID, "Drinks", nil, true, 0)
	item, _ := db.CreateItem(database, cat.ID, "Latte", nil, 500, "USD", nil, nil, true, false, 0)
	return &listFixture{h: h, db: database, customerID: customer.ID, otherID: other.ID,
		businessID: business.ID, locationID: location.ID, itemID: item.ID,
		base: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
}

// seedOrder inserts an order created `minutes` after base, with the given
// status, optional pickup time, and one line per quantity in qtys.
func (f *listFixture) seedOrder(t *testing.T, id, customerID, status string, minutes int, pickup *time.Time, qtys ...int) {
	t.Helper()
	created := f.base.Add(time.Duration(minutes) * time.Minute)
	orderType := "asap"
	if pickup != nil {
		orderType = "order-ahead"
	}
	mustExec(t, f.db, `INSERT INTO orders (id, customer_id, business_id, location_id, order_type, requested_pickup_time,
		status, subtotal_minor_units, tax_minor_units, total_minor_units, payment_provider, payment_intent_id,
		payment_status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 500, 0, 500, 'stub', 'pi', 'captured', ?, ?)`,
		id, customerID, f.businessID, f.locationID, orderType, pickup, status, created, created)
	for i, q := range qtys {
		mustExec(t, f.db, `INSERT INTO order_line_items (id, order_id, item_id, item_name, item_price_minor_units,
			quantity, line_item_total_minor_units, created_at) VALUES (?, ?, ?, 'Latte', 500, ?, ?, ?)`,
			id+"-li"+strconv.Itoa(i), id, f.itemID, q, 500*q, created)
	}
}

// list calls the handler with a raw query string and returns the recorder.
func (f *listFixture) list(t *testing.T, customerID, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/customer/"+customerID+"/orders?"+query, nil)
	req.SetPathValue("customerId", customerID)
	w := httptest.NewRecorder()
	f.h.HandleListCustomerOrders(w, req)
	return w
}

// listArray expects a 200 bare-array response and returns the order IDs.
func (f *listFixture) listArray(t *testing.T, query string) ([]string, []orderWithItemsResponse) {
	t.Helper()
	w := f.list(t, f.customerID, query)
	if w.Code != http.StatusOK {
		t.Fatalf("GET ?%s: status %d: %s", query, w.Code, w.Body.String())
	}
	var orders []orderWithItemsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &orders); err != nil {
		t.Fatalf("GET ?%s: expected a JSON array: %v (%s)", query, err, w.Body.String())
	}
	return orderIDs(orders), orders
}

// listPage expects a 200 envelope response.
func (f *listFixture) listPage(t *testing.T, query string) ([]string, *string) {
	t.Helper()
	w := f.list(t, f.customerID, query)
	if w.Code != http.StatusOK {
		t.Fatalf("GET ?%s: status %d: %s", query, w.Code, w.Body.String())
	}
	var page struct {
		Orders     []orderWithItemsResponse `json:"orders"`
		NextCursor *string                  `json:"nextCursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatalf("GET ?%s: expected an envelope: %v (%s)", query, err, w.Body.String())
	}
	if page.Orders == nil {
		t.Fatalf("GET ?%s: orders must be [], not null/missing: %s", query, w.Body.String())
	}
	return orderIDs(page.Orders), page.NextCursor
}

func orderIDs(orders []orderWithItemsResponse) []string {
	ids := []string{}
	for _, o := range orders {
		ids = append(ids, o.ID)
	}
	return ids
}

// seedMixed: two active orders (with pickup times that invert creation
// order) and three past orders, plus one order for another customer.
func (f *listFixture) seedMixed(t *testing.T) {
	soon := f.base.Add(30 * time.Minute)
	later := f.base.Add(90 * time.Minute)
	f.seedOrder(t, "past-1", f.customerID, "completed", 1, nil, 1)
	f.seedOrder(t, "past-2", f.customerID, "cancelled", 2, nil, 1)
	f.seedOrder(t, "past-3", f.customerID, "completed", 3, nil, 2, 1)
	f.seedOrder(t, "active-later", f.customerID, "pending", 4, &later, 1)
	f.seedOrder(t, "active-soon", f.customerID, "ready", 5, &soon, 3)
	f.seedOrder(t, "other-cust", f.otherID, "pending", 6, nil, 1)
}

func TestListCustomerOrders_ScopeAndStatusFilters(t *testing.T) {
	f := newListFixture(t)
	f.seedMixed(t)

	tests := []struct {
		name  string
		query string
		want  []string
	}{
		// Legacy (no new params): newest first, exactly as before.
		{"legacy no params", "", []string{"active-soon", "active-later", "past-3", "past-2", "past-1"}},
		{"legacy status", "status=completed", []string{"past-3", "past-1"}},
		// Active: soonest pickup first, not creation order.
		{"scope active", "scope=active", []string{"active-soon", "active-later"}},
		{"scope past", "scope=past", []string{"past-3", "past-2", "past-1"}},
		// all = active first (soonest pickup), then past newest first.
		{"scope all", "scope=all", []string{"active-soon", "active-later", "past-3", "past-2", "past-1"}},
		{"empty scope means all", "scope=", []string{"active-soon", "active-later", "past-3", "past-2", "past-1"}},
		// status wins over scope, even when they contradict.
		{"status overrides scope", "scope=active&status=cancelled", []string{"past-2"}},
		{"status within scope", "scope=past&status=completed", []string{"past-3", "past-1"}},
		{"unknown status matches nothing", "scope=all&status=bogus", []string{}},
		{"businessId filter still works", "scope=all&businessId=nope", []string{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := f.listArray(t, tc.query)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("?%s: got %v, want %v", tc.query, got, tc.want)
			}
		})
	}
}

func TestListCustomerOrders_BadParams(t *testing.T) {
	f := newListFixture(t)
	for _, q := range []string{"scope=soon", "limit=0", "limit=-1", "limit=abc", "cursor=!!!", "cursor=bm9waXBl"} {
		t.Run(q, func(t *testing.T) {
			if w := f.list(t, f.customerID, q); w.Code != http.StatusBadRequest {
				t.Errorf("?%s: expected 400, got %d: %s", q, w.Code, w.Body.String())
			}
		})
	}
}

func TestListCustomerOrders_PagingPastOrders(t *testing.T) {
	f := newListFixture(t)
	for i := 1; i <= 5; i++ {
		f.seedOrder(t, "p"+strconv.Itoa(i), f.customerID, "completed", i, nil, 1)
	}

	ids, next := f.listPage(t, "scope=past&limit=2")
	if !reflect.DeepEqual(ids, []string{"p5", "p4"}) || next == nil {
		t.Fatalf("page 1: got %v next=%v", ids, next)
	}

	// New orders arriving between pages must not shift later pages.
	f.seedOrder(t, "p6", f.customerID, "completed", 10, nil, 1)
	f.seedOrder(t, "p7", f.customerID, "cancelled", 11, nil, 1)

	ids, next = f.listPage(t, "scope=past&limit=2&cursor="+*next)
	if !reflect.DeepEqual(ids, []string{"p3", "p2"}) || next == nil {
		t.Fatalf("page 2: got %v next=%v", ids, next)
	}
	ids, next = f.listPage(t, "scope=past&limit=2&cursor="+*next)
	if !reflect.DeepEqual(ids, []string{"p1"}) || next != nil {
		t.Fatalf("page 3: got %v next=%v (want [p1], nil)", ids, next)
	}
}

func TestListCustomerOrders_PagingTiesOnCreatedAt(t *testing.T) {
	// Same created_at for every order: the id tiebreaker keeps paging exact.
	f := newListFixture(t)
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		f.seedOrder(t, id, f.customerID, "completed", 0, nil, 1)
	}
	var all []string
	query := "scope=past&limit=2"
	for range 5 {
		ids, next := f.listPage(t, query)
		all = append(all, ids...)
		if next == nil {
			break
		}
		query = "scope=past&limit=2&cursor=" + *next
	}
	if want := []string{"e", "d", "c", "b", "a"}; !reflect.DeepEqual(all, want) {
		t.Errorf("got %v, want %v", all, want)
	}
}

func TestListCustomerOrders_ScopeAllPagingKeepsAllActive(t *testing.T) {
	f := newListFixture(t)
	f.seedMixed(t)

	// limit=1 must not cut off either active order on the first page.
	ids, next := f.listPage(t, "limit=1")
	if want := []string{"active-soon", "active-later", "past-3"}; !reflect.DeepEqual(ids, want) || next == nil {
		t.Fatalf("page 1: got %v next=%v, want %v + cursor", ids, next, want)
	}
	// Later pages contain only past orders.
	ids, next = f.listPage(t, "limit=1&cursor="+*next)
	if !reflect.DeepEqual(ids, []string{"past-2"}) || next == nil {
		t.Fatalf("page 2: got %v next=%v", ids, next)
	}
	ids, next = f.listPage(t, "limit=1&cursor="+*next)
	if !reflect.DeepEqual(ids, []string{"past-1"}) || next != nil {
		t.Fatalf("page 3: got %v next=%v", ids, next)
	}

	// scope=active with a limit: all active orders, no further pages.
	ids, next = f.listPage(t, "scope=active&limit=1")
	if !reflect.DeepEqual(ids, []string{"active-soon", "active-later"}) || next != nil {
		t.Errorf("scope=active&limit=1: got %v next=%v", ids, next)
	}
}

func TestListCustomerOrders_NamesAndItemCount(t *testing.T) {
	f := newListFixture(t)
	f.seedMixed(t)

	_, orders := f.listArray(t, "scope=past")
	o := orders[0] // past-3: lines of 2 + 1
	if o.ID != "past-3" {
		t.Fatalf("expected past-3 first, got %s", o.ID)
	}
	if o.BusinessName != "Brew & Bytes Coffee" || o.LocationName != "Downtown" {
		t.Errorf("names: got %q / %q", o.BusinessName, o.LocationName)
	}
	if o.LocationAddress == nil || *o.LocationAddress != "123 Main St, Suite 4, Springfield, IL 62701" {
		t.Errorf("locationAddress: got %v", o.LocationAddress)
	}
	if o.ItemCount != 3 {
		t.Errorf("itemCount: got %d, want 3", o.ItemCount)
	}
	if o.StatusUpdatedAt == "" || o.StatusUpdatedAt != o.UpdatedAt {
		t.Errorf("statusUpdatedAt %q should equal updatedAt %q", o.StatusUpdatedAt, o.UpdatedAt)
	}

	// The single-order GET returns the same summary fields.
	req := httptest.NewRequest(http.MethodGet, "/api/order/past-3", nil)
	req.SetPathValue("orderId", "past-3")
	w := httptest.NewRecorder()
	f.h.HandleGetOrder(w, req)
	single := decodeOrder(t, w)
	if single.BusinessName != o.BusinessName || single.LocationName != o.LocationName ||
		single.ItemCount != 3 || !reflect.DeepEqual(single.LocationAddress, o.LocationAddress) {
		t.Errorf("single GET mismatch: %+v", single)
	}
}

func TestListCustomerOrders_DeletedLocation(t *testing.T) {
	f := newListFixture(t)
	f.seedOrder(t, "orphan", f.customerID, "completed", 1, nil, 1)

	// Foreign keys would cascade-delete the order, so turn them off on one
	// connection to simulate a location row that has gone missing.
	ctx := context.Background()
	conn, err := f.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM locations WHERE id = ?`, f.locationID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=ON`); err != nil {
		t.Fatal(err)
	}

	ids, orders := f.listArray(t, "scope=past")
	if !reflect.DeepEqual(ids, []string{"orphan"}) {
		t.Fatalf("got %v, want [orphan]", ids)
	}
	if orders[0].LocationName != "" || orders[0].LocationAddress != nil {
		t.Errorf("deleted location should give empty name / null address, got %q / %v",
			orders[0].LocationName, orders[0].LocationAddress)
	}
	if orders[0].BusinessName != "Brew & Bytes Coffee" {
		t.Errorf("business name should still be present, got %q", orders[0].BusinessName)
	}
}

func TestListCustomerOrders_EmptyAndIsolation(t *testing.T) {
	f := newListFixture(t)
	f.seedOrder(t, "theirs", f.otherID, "pending", 1, nil, 1)

	tests := []struct {
		name, query, want string
	}{
		{"legacy", "", `[]`},
		{"scope", "scope=all", `[]`},
		{"paged", "limit=5", `{"orders":[],"nextCursor":null}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := f.list(t, f.customerID, tc.query)
			if w.Code != http.StatusOK {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			if got := string(bytes.TrimSpace(w.Body.Bytes())); got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}

	// And the other customer does see their own order.
	w := f.list(t, f.otherID, "scope=active")
	var orders []orderWithItemsResponse
	json.Unmarshal(w.Body.Bytes(), &orders)
	if len(orders) != 1 || orders[0].ID != "theirs" {
		t.Errorf("other customer: got %v", orderIDs(orders))
	}
}

func TestFormatLocationAddress(t *testing.T) {
	ns := func(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }
	tests := []struct {
		name                                    string
		addr, street, street2, city, st, postal string
		want                                    *string
	}{
		{"structured", "", "1 A St", "", "Town", "CA", "90000", ptr("1 A St, Town, CA 90000")},
		{"structured wins over legacy", "old text", "1 A St", "Apt 2", "Town", "", "", ptr("1 A St, Apt 2, Town")},
		{"legacy only", "  42 Legacy Rd  ", "", "", "", "", "", ptr("42 Legacy Rd")},
		{"nothing", "", "", "", "", "", "", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatLocationAddress(ns(tc.addr), ns(tc.street), ns(tc.street2), ns(tc.city), ns(tc.st), ns(tc.postal))
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", deref(got), deref(tc.want))
			}
		})
	}
}

func ptr(s string) *string { return &s }

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}
