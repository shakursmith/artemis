package handlers

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/pantheon/artemis/db"
	"github.com/pantheon/artemis/tax"
)

// quoteFixture is a café at 9.5% / grocery 0% with the contract's worked
// example items: Latte $5.25 (prepared_food) and Coffee Beans (12 oz) $16.00
// (grocery), plus a customer cart.
type quoteFixture struct {
	db         *sql.DB
	carts      *CartHandler
	quotes     *CheckoutQuoteHandler
	fake       *tax.FakeProvider
	businessID string
	locationID string
	cartID     string
	categoryID string
	latteID    string
	beansID    string
	now        time.Time
}

func newQuoteFixture(t *testing.T) *quoteFixture {
	t.Helper()
	database := newTaxTestDB(t)
	businessID, locationID := newTaxTestLocation(t, database)
	mustExec(t, database, `UPDATE locations SET tax_rate_milli_percent = 9500, grocery_tax_rate_milli_percent = 0 WHERE id = ?`, locationID)

	menu, _ := db.CreateProductMenu(database, businessID, "All Day", nil, true, 0)
	category, _ := db.CreateCategory(database, menu.ID, "Coffee", nil, true, 0)
	latte, err := db.CreateItem(database, category.ID, "Latte", nil, 525, "USD", nil, nil, true, false, 0)
	if err != nil {
		t.Fatalf("create latte: %v", err)
	}
	beans, _ := db.CreateItem(database, category.ID, "Coffee Beans (12 oz)", nil, 1600, "USD", nil, nil, true, false, 1)
	mustExec(t, database, `UPDATE items SET tax_category = 'grocery' WHERE id = ?`, beans.ID)

	customer, _ := db.CreateCustomer(database, "Quinn")
	carts := NewCartHandler(database)
	req := httptest.NewRequest(http.MethodPost, "/cart", nil)
	req.SetPathValue("customerId", customer.ID)
	req.SetPathValue("businessId", businessID)
	w := httptest.NewRecorder()
	carts.HandleCreateOrGetCart(w, req)
	var cart cartWithItemsResponse
	json.NewDecoder(w.Body).Decode(&cart)

	// FakeProvider delegates to the real manual provider unless told to fail.
	fake := &tax.FakeProvider{}
	quotes := NewCheckoutQuoteHandler(database, fake)
	fixed := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	quotes.now = func() time.Time { return fixed }

	return &quoteFixture{db: database, carts: carts, quotes: quotes, fake: fake,
		businessID: businessID, locationID: locationID, cartID: cart.ID, categoryID: category.ID,
		latteID: latte.ID, beansID: beans.ID, now: fixed}
}

// addLine adds an item to the cart and returns the new line ID.
func (f *quoteFixture) addLine(t *testing.T, itemID string, qty int) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"itemId": itemID, "quantity": qty})
	req := httptest.NewRequest(http.MethodPost, "/api/cart/"+f.cartID+"/line-items", bytes.NewReader(body))
	req.SetPathValue("cartId", f.cartID)
	w := httptest.NewRecorder()
	f.carts.HandleAddLineItem(w, req)
	if w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("add line: %d %s", w.Code, w.Body.String())
	}
	var li cartLineItemResp
	json.NewDecoder(w.Body).Decode(&li)
	return li.ID
}

// quoteRaw POSTs a quote request and returns the status and raw body.
func (f *quoteFixture) quoteRaw(t *testing.T, cartID, body string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/cart/"+cartID+"/quote", bytes.NewBufferString(body))
	req.SetPathValue("cartId", cartID)
	w := httptest.NewRecorder()
	f.quotes.HandleCreateQuote(w, req)
	return w.Code, w.Body.Bytes()
}

// quote requests a quote for the fixture cart at the fixture location and
// requires a 200.
func (f *quoteFixture) quote(t *testing.T) checkoutQuoteResp {
	t.Helper()
	code, body := f.quoteRaw(t, f.cartID, `{"locationId":"`+f.locationID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("quote: expected 200, got %d: %s", code, body)
	}
	var q checkoutQuoteResp
	if err := json.Unmarshal(body, &q); err != nil {
		t.Fatalf("decode quote: %v", err)
	}
	return q
}

func decodeErr(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("decode error body %s: %v", body, err)
	}
	return m
}

func (f *quoteFixture) countQuotes(t *testing.T) int {
	t.Helper()
	var n int
	f.db.QueryRow(`SELECT COUNT(*) FROM checkout_quotes WHERE cart_id = ?`, f.cartID).Scan(&n)
	return n
}

// =============================================================================
// Happy path — the contract's worked example, to the cent
// =============================================================================

func TestQuote_ContractWorkedExample(t *testing.T) {
	f := newQuoteFixture(t)
	latteLine := f.addLine(t, f.latteID, 2)
	beansLine := f.addLine(t, f.beansID, 1)

	q := f.quote(t)

	wantLines := []quoteLineResp{
		{LineItemID: latteLine, ItemName: "Latte", Quantity: 2, TaxCategory: "prepared_food", LineSubtotalMinorUnits: 1050, TaxMinorUnits: 100},
		{LineItemID: beansLine, ItemName: "Coffee Beans (12 oz)", Quantity: 1, TaxCategory: "grocery", LineSubtotalMinorUnits: 1600, TaxMinorUnits: 0},
	}
	if !reflect.DeepEqual(q.Lines, wantLines) {
		t.Errorf("lines = %+v\nwant   %+v", q.Lines, wantLines)
	}
	if q.SubtotalMinorUnits != 2650 || q.TaxMinorUnits != 100 || q.FeesMinorUnits != 0 || q.TotalBeforeTipMinorUnits != 2750 {
		t.Errorf("totals = subtotal %d tax %d fees %d total %d; want 2650/100/0/2750",
			q.SubtotalMinorUnits, q.TaxMinorUnits, q.FeesMinorUnits, q.TotalBeforeTipMinorUnits)
	}
	wantBreakdown := []taxBreakdownEntryResp{{Label: "Sales tax (9.5%)", RatePercent: 9.5, AmountMinorUnits: 100}}
	if !reflect.DeepEqual(q.TaxBreakdown, wantBreakdown) {
		t.Errorf("breakdown = %+v, want %+v", q.TaxBreakdown, wantBreakdown)
	}
	wantTips := []tipSuggestionResp{{10, 265}, {15, 398}, {20, 530}}
	if !reflect.DeepEqual(q.TipSuggestions, wantTips) {
		t.Errorf("tips = %+v, want %+v", q.TipSuggestions, wantTips)
	}
	if q.MaxTipMinorUnits != 10000 {
		t.Errorf("maxTip = %d, want 10000", q.MaxTipMinorUnits)
	}
	if q.CurrencyCode != "USD" || q.TaxProvider != "manual" || q.CartID != f.cartID || q.LocationID != f.locationID {
		t.Errorf("unexpected ids/currency/provider: %+v", q)
	}
	if q.ExpiresAt != "2026-12-05T18:15:00Z" {
		t.Errorf("expiresAt = %s, want now + 15 minutes", q.ExpiresAt)
	}
	if len(q.CartFingerprint) != 64 {
		t.Errorf("fingerprint %q should be 64 hex chars (SHA-256)", q.CartFingerprint)
	}
	if q.Fees == nil || len(q.Fees) != 0 {
		t.Errorf("fees should be an empty array, got %v", q.Fees)
	}

	// The provider got the location's rates and the right categories.
	if len(f.fake.Requests) != 1 {
		t.Fatalf("provider called %d times, want 1", len(f.fake.Requests))
	}
	if got := f.fake.Requests[0].Lines[1].Category; got != tax.CategoryGrocery {
		t.Errorf("beans category sent to provider = %s, want grocery", got)
	}

	// The quote is persisted with the same numbers.
	var (
		fp, provider, linesJSON, payload string
		subtotal, taxAmt, fees, total    int
		calcID                           sql.NullString
		expiresAt                        time.Time
		usedAt                           sql.NullTime
	)
	err := f.db.QueryRow(`SELECT cart_fingerprint, tax_provider, lines, payload, subtotal_minor_units, tax_minor_units,
		fees_minor_units, total_before_tip_minor_units, provider_calculation_id, expires_at, used_at
		FROM checkout_quotes WHERE id = ?`, q.QuoteID).Scan(&fp, &provider, &linesJSON, &payload,
		&subtotal, &taxAmt, &fees, &total, &calcID, &expiresAt, &usedAt)
	if err != nil {
		t.Fatalf("load saved quote: %v", err)
	}
	if fp != q.CartFingerprint || provider != "manual" || subtotal != 2650 || taxAmt != 100 || fees != 0 || total != 2750 {
		t.Errorf("saved quote mismatch: fp=%s provider=%s %d/%d/%d/%d", fp, provider, subtotal, taxAmt, fees, total)
	}
	if calcID.Valid {
		t.Errorf("manual quotes have no provider calculation id, got %q", calcID.String)
	}
	if !expiresAt.Equal(f.now.Add(15 * time.Minute)) {
		t.Errorf("saved expires_at = %v", expiresAt)
	}
	if usedAt.Valid {
		t.Error("a new quote must not be marked used")
	}
	var savedLines []quoteLineResp
	json.Unmarshal([]byte(linesJSON), &savedLines)
	if !reflect.DeepEqual(savedLines, wantLines) {
		t.Errorf("saved lines = %+v", savedLines)
	}
}

func TestQuote_EachCallMakesANewQuote(t *testing.T) {
	f := newQuoteFixture(t)
	f.addLine(t, f.latteID, 1)
	q1, q2 := f.quote(t), f.quote(t)
	if q1.QuoteID == q2.QuoteID {
		t.Error("every call should create a new quote id")
	}
	if q1.CartFingerprint != q2.CartFingerprint {
		t.Error("same cart should give the same fingerprint")
	}
	if n := f.countQuotes(t); n != 2 {
		t.Errorf("saved %d quotes, want 2", n)
	}
}

// =============================================================================
// Rates and categories
// =============================================================================

func TestQuote_LocationRateChangeChangesNextQuote(t *testing.T) {
	f := newQuoteFixture(t)
	f.addLine(t, f.latteID, 2) // 1050

	before := f.quote(t)
	if before.TaxMinorUnits != 100 {
		t.Fatalf("tax at 9.5%% = %d, want 100", before.TaxMinorUnits)
	}

	// Owner changes the rate through the real endpoint.
	settings := NewTaxSettingsHandler(f.db, "manual")
	if code, body := doTaxSettings(t, settings, http.MethodPut, f.locationID, `{"taxRatePercent":10.25}`); code != http.StatusOK {
		t.Fatalf("PUT tax settings: %d %v", code, body)
	}

	after := f.quote(t)
	// 1050 * 10.25% = 107.625 → 108
	if after.TaxMinorUnits != 108 || after.TotalBeforeTipMinorUnits != 1158 {
		t.Errorf("after rate change: tax %d total %d, want 108 / 1158", after.TaxMinorUnits, after.TotalBeforeTipMinorUnits)
	}
	if after.TaxBreakdown[0].Label != "Sales tax (10.25%)" || after.TaxBreakdown[0].RatePercent != 10.25 {
		t.Errorf("breakdown = %+v", after.TaxBreakdown)
	}
	// A tax-rate change is not a cart change: the fingerprint is the same.
	if before.CartFingerprint != after.CartFingerprint {
		t.Error("location rate changes must not change the cart fingerprint")
	}
}

func TestQuote_GroceryAndNonTaxable(t *testing.T) {
	f := newQuoteFixture(t)
	mustExec(t, f.db, `UPDATE locations SET grocery_tax_rate_milli_percent = 2000 WHERE id = ?`, f.locationID)
	card, _ := db.CreateItem(f.db, f.categoryID, "Gift Card", nil, 2500, "USD", nil, nil, true, false, 2)
	mustExec(t, f.db, `UPDATE items SET tax_category = 'non_taxable' WHERE id = ?`, card.ID)

	f.addLine(t, f.latteID, 2) // 1050 @ 9.5% → 100
	f.addLine(t, f.beansID, 1) // 1600 @ 2%   → 32
	f.addLine(t, card.ID, 1)   // 2500 @ 0%   → 0

	q := f.quote(t)
	gotTax := []int{q.Lines[0].TaxMinorUnits, q.Lines[1].TaxMinorUnits, q.Lines[2].TaxMinorUnits}
	if !reflect.DeepEqual(gotTax, []int{100, 32, 0}) {
		t.Errorf("line tax = %v, want [100 32 0]", gotTax)
	}
	if q.Lines[2].TaxCategory != "non_taxable" {
		t.Errorf("gift card category = %s", q.Lines[2].TaxCategory)
	}
	if q.SubtotalMinorUnits != 5150 || q.TaxMinorUnits != 132 || q.TotalBeforeTipMinorUnits != 5282 {
		t.Errorf("totals = %d / %d / %d", q.SubtotalMinorUnits, q.TaxMinorUnits, q.TotalBeforeTipMinorUnits)
	}
	wantBreakdown := []taxBreakdownEntryResp{
		{Label: "Sales tax (9.5%)", RatePercent: 9.5, AmountMinorUnits: 100},
		{Label: "Sales tax – grocery (2%)", RatePercent: 2, AmountMinorUnits: 32},
	}
	if !reflect.DeepEqual(q.TaxBreakdown, wantBreakdown) {
		t.Errorf("breakdown = %+v", q.TaxBreakdown)
	}
	// Subtotal > $100 → max tip is the subtotal.
	if q.MaxTipMinorUnits != 10000 {
		t.Errorf("maxTip = %d", q.MaxTipMinorUnits)
	}
}

func TestQuote_MaxTipIsSubtotalWhenLarger(t *testing.T) {
	f := newQuoteFixture(t)
	f.addLine(t, f.beansID, 10) // 16000
	q := f.quote(t)
	if q.MaxTipMinorUnits != 16000 {
		t.Errorf("maxTip = %d, want 16000", q.MaxTipMinorUnits)
	}
}

// =============================================================================
// Error paths
// =============================================================================

func TestQuote_EmptyCart(t *testing.T) {
	f := newQuoteFixture(t)
	code, body := f.quoteRaw(t, f.cartID, `{"locationId":"`+f.locationID+`"}`)
	if code != http.StatusUnprocessableEntity || decodeErr(t, body)["code"] != "CART_EMPTY" {
		t.Fatalf("got %d %s, want 422 CART_EMPTY", code, body)
	}
}

func TestQuote_UnavailableItem(t *testing.T) {
	f := newQuoteFixture(t)
	f.addLine(t, f.latteID, 1)
	beansLine := f.addLine(t, f.beansID, 1)
	mustExec(t, f.db, `UPDATE items SET is_sold_out = 1 WHERE id = ?`, f.beansID)

	code, body := f.quoteRaw(t, f.cartID, `{"locationId":"`+f.locationID+`"}`)
	if code != http.StatusConflict {
		t.Fatalf("status %d, want 409: %s", code, body)
	}
	e := decodeErr(t, body)
	if e["code"] != "CART_HAS_UNAVAILABLE_ITEMS" {
		t.Errorf("code = %v", e["code"])
	}
	ids, _ := e["unavailableLineItemIds"].([]any)
	if len(ids) != 1 || ids[0] != beansLine {
		t.Errorf("unavailableLineItemIds = %v, want [%s]", ids, beansLine)
	}
	if len(f.fake.Requests) != 0 {
		t.Error("provider must not be called for an unavailable cart")
	}
}

func TestQuote_ProviderFailureIs502NotZeroTax(t *testing.T) {
	f := newQuoteFixture(t)
	f.addLine(t, f.latteID, 1)
	f.fake.Err = errors.New("stripe timed out")

	code, body := f.quoteRaw(t, f.cartID, `{"locationId":"`+f.locationID+`"}`)
	if code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502: %s", code, body)
	}
	e := decodeErr(t, body)
	if e["code"] != "TAX_UNAVAILABLE" || e["error"] != "Tax could not be calculated. Please try again." {
		t.Errorf("body = %v", e)
	}
	if _, hasTax := e["taxMinorUnits"]; hasTax {
		t.Error("an error response must not contain a quote")
	}
	if n := f.countQuotes(t); n != 0 {
		t.Errorf("no quote should be saved on provider failure, found %d", n)
	}
}

func TestQuote_LocationWithoutRateIs502(t *testing.T) {
	f := newQuoteFixture(t)
	f.addLine(t, f.latteID, 1)
	mustExec(t, f.db, `UPDATE locations SET tax_rate_milli_percent = NULL WHERE id = ?`, f.locationID)
	// Use the real manual provider to prove the end-to-end behavior.
	f.quotes.Tax = tax.NewManualRateProvider()

	code, body := f.quoteRaw(t, f.cartID, `{"locationId":"`+f.locationID+`"}`)
	if code != http.StatusBadGateway || decodeErr(t, body)["code"] != "TAX_UNAVAILABLE" {
		t.Fatalf("got %d %s, want 502 TAX_UNAVAILABLE", code, body)
	}
}

func TestQuote_InconsistentProviderResultIs502(t *testing.T) {
	f := newQuoteFixture(t)
	line := f.addLine(t, f.latteID, 1)
	// Breakdown doesn't add up to the total → refuse to show it.
	f.fake.Result = &tax.TaxResult{
		Provider:           "manual",
		Lines:              []tax.LineTax{{ID: line, TaxMinorUnits: 50}},
		TotalTaxMinorUnits: 50,
		Breakdown:          []tax.BreakdownEntry{{Label: "x", RateMilliPercent: 9500, AmountMinorUnits: 40}},
	}
	if code, body := f.quoteRaw(t, f.cartID, `{"locationId":"`+f.locationID+`"}`); code != http.StatusBadGateway {
		t.Fatalf("got %d %s, want 502", code, body)
	}
}

func TestQuote_RequestErrors(t *testing.T) {
	f := newQuoteFixture(t)
	f.addLine(t, f.latteID, 1)

	// A location from another business.
	otherBiz, _ := db.CreateBusiness(f.db, "Other Café", nil)
	otherLoc, _ := db.CreateLocation(f.db, otherBiz.ID, "Elsewhere", nil)

	cases := []struct {
		name, cartID, body string
		wantStatus         int
		wantCode           string
	}{
		{"malformed body", f.cartID, `{`, 400, "INVALID_REQUEST"},
		{"missing locationId", f.cartID, `{}`, 400, "INVALID_REQUEST"},
		{"unknown cart", "no-such-cart", `{"locationId":"` + f.locationID + `"}`, 404, "CART_NOT_FOUND"},
		{"unknown location", f.cartID, `{"locationId":"no-such-location"}`, 404, "LOCATION_NOT_FOUND"},
		{"other business's location", f.cartID, `{"locationId":"` + otherLoc.ID + `"}`, 400, "INVALID_REQUEST"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, body := f.quoteRaw(t, c.cartID, c.body)
			if code != c.wantStatus || decodeErr(t, body)["code"] != c.wantCode {
				t.Errorf("got %d %s, want %d %s", code, body, c.wantStatus, c.wantCode)
			}
		})
	}
}

// =============================================================================
// Stripe-style provider results are stored on the quote
// =============================================================================

func TestQuote_StoresProviderCalculationID(t *testing.T) {
	f := newQuoteFixture(t)
	line := f.addLine(t, f.latteID, 2)
	f.fake.ProviderName = "stripe"
	f.fake.Result = &tax.TaxResult{
		Provider:           "stripe",
		CalculationID:      "taxcalc_test_123",
		Lines:              []tax.LineTax{{ID: line, TaxMinorUnits: 105}},
		TotalTaxMinorUnits: 105,
		Breakdown: []tax.BreakdownEntry{
			{Label: "Sales tax (6.5%)", RateMilliPercent: 6500, AmountMinorUnits: 68},
			{Label: "Sales tax (3.5%)", RateMilliPercent: 3500, AmountMinorUnits: 37},
		},
	}

	q := f.quote(t)
	if q.TaxProvider != "stripe" || q.TaxMinorUnits != 105 || len(q.TaxBreakdown) != 2 {
		t.Errorf("quote = %+v", q)
	}
	var calcID string
	f.db.QueryRow(`SELECT provider_calculation_id FROM checkout_quotes WHERE id = ?`, q.QuoteID).Scan(&calcID)
	if calcID != "taxcalc_test_123" {
		t.Errorf("saved calculation id = %q", calcID)
	}
}

// =============================================================================
// Tips and fingerprint
// =============================================================================

func TestTipSuggestions_HalfUp(t *testing.T) {
	cases := []struct {
		subtotal int
		want     []int
	}{
		{2650, []int{265, 398, 530}}, // contract: 397.5 → 398
		{0, []int{0, 0, 0}},
		{5, []int{1, 1, 1}},         // 0.5 → 1, 0.75 → 1, 1.0 → 1
		{3, []int{0, 0, 1}},         // 0.3 → 0, 0.45 → 0, 0.6 → 1
		{1, []int{0, 0, 0}},         // 0.1, 0.15, 0.2
		{999, []int{100, 150, 200}}, // 99.9, 149.85, 199.8
	}
	for _, c := range cases {
		got := tipSuggestions(c.subtotal)
		for i, p := range []int{10, 15, 20} {
			if got[i].Percent != p || got[i].AmountMinorUnits != c.want[i] {
				t.Errorf("subtotal %d: %d%% → %d, want %d", c.subtotal, p, got[i].AmountMinorUnits, c.want[i])
			}
		}
	}
}

func TestQuote_FingerprintChangesWhenCartChanges(t *testing.T) {
	f := newQuoteFixture(t)
	latteLine := f.addLine(t, f.latteID, 1)
	base := f.quote(t).CartFingerprint

	steps := []struct {
		name   string
		mutate func()
	}{
		{"quantity change", func() {
			mustExec(t, f.db, `UPDATE cart_line_items SET quantity = 2 WHERE id = ?`, latteLine)
		}},
		{"menu price change", func() {
			mustExec(t, f.db, `UPDATE items SET price_minor_units = 550 WHERE id = ?`, f.latteID)
		}},
		{"tax category change", func() {
			mustExec(t, f.db, `UPDATE items SET tax_category = 'grocery' WHERE id = ?`, f.latteID)
		}},
		{"line added", func() { f.addLine(t, f.beansID, 1) }},
	}
	seen := map[string]string{base: "initial"}
	for _, s := range steps {
		s.mutate()
		fp := f.quote(t).CartFingerprint
		if prev, dup := seen[fp]; dup {
			t.Errorf("%s: fingerprint unchanged (same as after %s)", s.name, prev)
		}
		seen[fp] = s.name
	}
}

func TestCartFingerprint_OrderIndependent(t *testing.T) {
	a := cartLineItemResp{ID: "a", ItemID: "i1", Quantity: 1, UnitPriceMinorUnits: 100,
		Modifiers: []selectedModifierResp{{ModifierID: "m2", PriceDeltaMinorUnits: 5}, {ModifierID: "m1", PriceDeltaMinorUnits: 10}}}
	b := cartLineItemResp{ID: "b", ItemID: "i2", Quantity: 3, UnitPriceMinorUnits: 200}
	aReordered := a
	aReordered.Modifiers = []selectedModifierResp{a.Modifiers[1], a.Modifiers[0]}
	cats := map[string]tax.Category{"a": tax.CategoryPreparedFood, "b": tax.CategoryGrocery}

	if cartFingerprint([]cartLineItemResp{a, b}, cats) != cartFingerprint([]cartLineItemResp{b, aReordered}, cats) {
		t.Error("fingerprint must not depend on line or modifier order")
	}
	changed := a
	changed.Modifiers = []selectedModifierResp{{ModifierID: "m2", PriceDeltaMinorUnits: 6}, a.Modifiers[1]}
	if cartFingerprint([]cartLineItemResp{a, b}, cats) == cartFingerprint([]cartLineItemResp{changed, b}, cats) {
		t.Error("a modifier price delta change must change the fingerprint")
	}
}

// =============================================================================
// Product catalog taxCategory (MO-018) — create / update / full menu / import.
// Lives here because product_catalog_test.go is outside this ticket's lane.
// =============================================================================

func doCatalog(t *testing.T, fn http.HandlerFunc, method, path string, pathVals map[string]string, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	for k, v := range pathVals {
		req.SetPathValue(k, v)
	}
	w := httptest.NewRecorder()
	fn(w, req)
	var out map[string]any
	json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func TestCatalog_TaxCategoryCreateUpdateRead(t *testing.T) {
	f := newQuoteFixture(t)
	h := NewProductCatalogHandler(f.db)
	cat := map[string]string{"categoryId": f.categoryID}

	// Omitted → prepared_food.
	code, item := doCatalog(t, h.HandleCreateItem, http.MethodPost, "/items", cat,
		`{"name":"Mocha","priceMinorUnits":600,"currencyCode":"USD","isAvailable":true}`)
	if code != http.StatusCreated || item["taxCategory"] != "prepared_food" {
		t.Fatalf("create default: %d %v", code, item)
	}

	// Explicit grocery.
	code, beans := doCatalog(t, h.HandleCreateItem, http.MethodPost, "/items", cat,
		`{"name":"Decaf Beans","priceMinorUnits":1500,"currencyCode":"USD","isAvailable":true,"taxCategory":"grocery"}`)
	if code != http.StatusCreated || beans["taxCategory"] != "grocery" {
		t.Fatalf("create grocery: %d %v", code, beans)
	}
	beansID := beans["id"].(string)

	// Invalid value → 400.
	if code, _ := doCatalog(t, h.HandleCreateItem, http.MethodPost, "/items", cat,
		`{"name":"Wine","priceMinorUnits":900,"currencyCode":"USD","taxCategory":"alcohol"}`); code != http.StatusBadRequest {
		t.Errorf("invalid taxCategory on create: %d, want 400", code)
	}

	// Update without taxCategory keeps grocery (older clients don't reset it).
	item2 := map[string]string{"itemId": beansID}
	code, upd := doCatalog(t, h.HandleUpdateItem, http.MethodPut, "/item", item2,
		`{"name":"Decaf Beans 12oz","priceMinorUnits":1550,"currencyCode":"USD","isAvailable":true}`)
	if code != http.StatusOK || upd["taxCategory"] != "grocery" || upd["name"] != "Decaf Beans 12oz" {
		t.Fatalf("update without taxCategory: %d %v", code, upd)
	}
	// Update with taxCategory changes it.
	code, upd = doCatalog(t, h.HandleUpdateItem, http.MethodPut, "/item", item2,
		`{"name":"Decaf Beans 12oz","priceMinorUnits":1550,"currencyCode":"USD","isAvailable":true,"taxCategory":"non_taxable"}`)
	if code != http.StatusOK || upd["taxCategory"] != "non_taxable" {
		t.Fatalf("update with taxCategory: %d %v", code, upd)
	}
	if code, _ := doCatalog(t, h.HandleUpdateItem, http.MethodPut, "/item", item2,
		`{"name":"x","priceMinorUnits":1,"currencyCode":"USD","taxCategory":"bogus"}`); code != http.StatusBadRequest {
		t.Errorf("invalid taxCategory on update: %d, want 400", code)
	}

	// GET item returns it.
	if _, got := doCatalog(t, h.HandleGetItem, http.MethodGet, "/item", item2, ""); got["taxCategory"] != "non_taxable" {
		t.Errorf("GET item taxCategory = %v", got["taxCategory"])
	}

	// List items includes it for every item (fixture beans are grocery).
	req := httptest.NewRequest(http.MethodGet, "/items", nil)
	req.SetPathValue("categoryId", f.categoryID)
	w := httptest.NewRecorder()
	h.HandleListItems(w, req)
	var list []map[string]any
	json.Unmarshal(w.Body.Bytes(), &list)
	byName := map[string]any{}
	for _, it := range list {
		byName[it["name"].(string)] = it["taxCategory"]
	}
	if byName["Latte"] != "prepared_food" || byName["Coffee Beans (12 oz)"] != "grocery" {
		t.Errorf("list taxCategory = %v", byName)
	}
}

func TestCatalog_BulkImportTaxCategory(t *testing.T) {
	f := newQuoteFixture(t)
	h := NewProductCatalogHandler(f.db)
	biz := map[string]string{"businessId": f.businessID}

	// Invalid category → per-row error with field itemTaxCategory.
	_, resp := doCatalog(t, h.HandleBulkMenuImport, http.MethodPost, "/bulk", biz, `{"menuName":"Retail","rows":[
		{"categoryName":"Retail","itemName":"Beans","itemPriceMinorUnits":1600,"itemCurrencyCode":"USD","itemTaxCategory":"food"}]}`)
	errs, _ := resp["errors"].([]any)
	if resp["success"] != false || len(errs) != 1 || errs[0].(map[string]any)["field"] != "itemTaxCategory" {
		t.Fatalf("invalid import: %v", resp)
	}

	// Valid import: explicit grocery + omitted default.
	_, resp = doCatalog(t, h.HandleBulkMenuImport, http.MethodPost, "/bulk", biz, `{"menuName":"Retail","rows":[
		{"categoryName":"Retail","itemName":"Bulk Beans","itemPriceMinorUnits":1600,"itemCurrencyCode":"USD","itemTaxCategory":"grocery"},
		{"categoryName":"Retail","itemName":"Bulk Mug","itemPriceMinorUnits":1200,"itemCurrencyCode":"USD"}]}`)
	if resp["success"] != true {
		t.Fatalf("valid import failed: %v", resp)
	}
	got := map[string]string{}
	rows, _ := f.db.Query(`SELECT name, tax_category FROM items WHERE name LIKE 'Bulk %'`)
	for rows.Next() {
		var n, c string
		rows.Scan(&n, &c)
		got[n] = c
	}
	rows.Close()
	if got["Bulk Beans"] != "grocery" || got["Bulk Mug"] != "prepared_food" {
		t.Errorf("imported categories = %v", got)
	}
}

func TestCatalog_FullMenuIncludesTaxCategory(t *testing.T) {
	f := newQuoteFixture(t)
	h := NewProductCatalogHandler(f.db)
	items, err := h.getItemsForCategory(f.categoryID)
	if err != nil {
		t.Fatalf("getItemsForCategory: %v", err)
	}
	for _, it := range items {
		want := "prepared_food"
		if it.ID == f.beansID {
			want = "grocery"
		}
		if it.TaxCategory != want {
			t.Errorf("%s taxCategory = %q, want %q", it.Name, it.TaxCategory, want)
		}
	}
}
