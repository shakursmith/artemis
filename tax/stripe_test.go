package tax

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// stripeTestRequest is a café cart at a Seattle store, used by every Stripe test.
func stripeTestRequest() TaxRequest {
	return TaxRequest{
		CurrencyCode: "USD",
		Address: Address{
			Line1: "123 Pike St", City: "Seattle", State: "WA", PostalCode: "98101", Country: "US",
		},
		Lines: []Line{
			{ID: "line-latte", AmountMinorUnits: 1050, Quantity: 2, Category: CategoryPreparedFood},
			{ID: "line-beans", AmountMinorUnits: 1600, Quantity: 1, Category: CategoryGrocery},
			{ID: "line-card", AmountMinorUnits: 2500, Quantity: 1, Category: CategoryNonTaxable},
		},
	}
}

// fakeStripe starts an httptest server that records the request form and
// replies with status/body. No live Stripe calls are made.
func fakeStripe(t *testing.T, status int, body string) (*StripeTaxProvider, *url.Values, *http.Header) {
	t.Helper()
	var gotForm url.Values
	var gotHeader http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/tax/calculations" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		gotForm, _ = url.ParseQuery(string(raw))
		gotHeader = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	p := NewStripeTaxProvider("sk_test_123")
	p.BaseURL = srv.URL
	return p, &gotForm, &gotHeader
}

const stripeOKBody = `{
  "id": "taxcalc_test_1",
  "object": "tax.calculation",
  "amount_total": 5250,
  "tax_amount_exclusive": 100,
  "tax_amount_inclusive": 0,
  "line_items": {"object": "list", "has_more": false, "data": [
    {"reference": "line-latte", "amount": 1050, "amount_tax": 100},
    {"reference": "line-beans", "amount": 1600, "amount_tax": 0},
    {"reference": "line-card",  "amount": 2500, "amount_tax": 0}
  ]},
  "tax_breakdown": [
    {"amount": 68, "inclusive": false, "taxability_reason": "standard_rated",
     "tax_rate_details": {"country": "US", "state": "WA", "percentage_decimal": "6.5", "tax_type": "sales_tax"}},
    {"amount": 32, "inclusive": false, "taxability_reason": "standard_rated",
     "tax_rate_details": {"country": "US", "state": "WA", "percentage_decimal": "3.0", "tax_type": "sales_tax"}},
    {"amount": 0, "inclusive": false, "taxability_reason": "product_exempt",
     "tax_rate_details": {"country": "US", "state": "WA", "percentage_decimal": "0.0", "tax_type": "sales_tax"}}
  ]
}`

func TestStripeTaxProvider_RequestMapping(t *testing.T) {
	p, form, header := fakeStripe(t, http.StatusOK, stripeOKBody)
	if _, err := p.Calculate(context.Background(), stripeTestRequest()); err != nil {
		t.Fatalf("Calculate: %v", err)
	}

	if got := header.Get("Authorization"); got != "Bearer sk_test_123" {
		t.Errorf("Authorization = %q", got)
	}
	if got := header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
		t.Errorf("Content-Type = %q", got)
	}

	want := map[string]string{
		"currency":                                "usd",
		"customer_details[address][line1]":        "123 Pike St",
		"customer_details[address][city]":         "Seattle",
		"customer_details[address][state]":        "WA",
		"customer_details[address][postal_code]":  "98101",
		"customer_details[address][country]":      "US",
		"customer_details[address_source]":        "shipping",
		"ship_from_details[address][postal_code]": "98101",
		"ship_from_details[address][country]":     "US",
		"line_items[0][amount]":                   "1050", // line total, not unit price
		"line_items[0][quantity]":                 "2",
		"line_items[0][reference]":                "line-latte",
		"line_items[0][tax_code]":                 "txcd_40060003",
		"line_items[0][tax_behavior]":             "exclusive",
		"line_items[1][tax_code]":                 "txcd_40040000",
		"line_items[2][tax_code]":                 "txcd_00000000",
		"expand[]":                                "line_items",
	}
	for k, v := range want {
		if got := form.Get(k); got != v {
			t.Errorf("form[%s] = %q, want %q", k, got, v)
		}
	}
	// line2 is omitted when empty.
	if _, ok := (*form)["customer_details[address][line2]"]; ok {
		t.Error("empty line2 should not be sent")
	}
}

func TestStripeTaxProvider_ResponseMapping(t *testing.T) {
	p, _, _ := fakeStripe(t, http.StatusOK, stripeOKBody)
	res, err := p.Calculate(context.Background(), stripeTestRequest())
	if err != nil {
		t.Fatalf("Calculate: %v", err)
	}
	if res.Provider != ProviderStripe || res.CalculationID != "taxcalc_test_1" {
		t.Errorf("provider/id = %q/%q", res.Provider, res.CalculationID)
	}
	if res.TotalTaxMinorUnits != 100 {
		t.Errorf("total = %d, want 100", res.TotalTaxMinorUnits)
	}
	wantLines := []int{100, 0, 0}
	for i, l := range res.Lines {
		if l.TaxMinorUnits != wantLines[i] {
			t.Errorf("line %d tax = %d, want %d", i, l.TaxMinorUnits, wantLines[i])
		}
	}
	// The 0-amount breakdown row is dropped; the rest map to labelled entries.
	if len(res.Breakdown) != 2 {
		t.Fatalf("breakdown = %+v, want 2 entries", res.Breakdown)
	}
	if b := res.Breakdown[0]; b.Label != "Sales tax (6.5%)" || b.RateMilliPercent != 6500 || b.AmountMinorUnits != 68 {
		t.Errorf("breakdown[0] = %+v", b)
	}
	if b := res.Breakdown[1]; b.Label != "Sales tax (3%)" || b.RateMilliPercent != 3000 {
		t.Errorf("breakdown[1] = %+v", b)
	}
}

func TestStripeTaxProvider_HTTPErrorIsAnError(t *testing.T) {
	p, _, _ := fakeStripe(t, http.StatusBadRequest,
		`{"error":{"type":"invalid_request_error","code":"customer_tax_location_invalid","message":"bad address"}}`)
	_, err := p.Calculate(context.Background(), stripeTestRequest())
	if err == nil || !strings.Contains(err.Error(), "customer_tax_location_invalid") {
		t.Fatalf("err = %v, want Stripe error code in message", err)
	}
}

func TestStripeTaxProvider_MissingLineIsAnError(t *testing.T) {
	p, _, _ := fakeStripe(t, http.StatusOK, `{"id":"taxcalc_x","tax_amount_exclusive":0,
		"line_items":{"has_more":false,"data":[{"reference":"line-latte","amount_tax":0}]},"tax_breakdown":[]}`)
	if _, err := p.Calculate(context.Background(), stripeTestRequest()); err == nil {
		t.Fatal("expected an error when Stripe omits a line")
	}
}

func TestStripeTaxProvider_TotalMismatchIsAnError(t *testing.T) {
	p, _, _ := fakeStripe(t, http.StatusOK, `{"id":"taxcalc_x","tax_amount_exclusive":999,
		"line_items":{"has_more":false,"data":[
		  {"reference":"line-latte","amount_tax":100},{"reference":"line-beans","amount_tax":0},{"reference":"line-card","amount_tax":0}]},
		"tax_breakdown":[]}`)
	if _, err := p.Calculate(context.Background(), stripeTestRequest()); err == nil {
		t.Fatal("expected an error when line tax doesn't sum to tax_amount_exclusive")
	}
}

func TestStripeTaxProvider_BreakdownFallbackWhenRowsDontSum(t *testing.T) {
	// Lines total 100, but the breakdown rows only add to 90.
	p, _, _ := fakeStripe(t, http.StatusOK, `{"id":"taxcalc_x","tax_amount_exclusive":100,
		"line_items":{"has_more":false,"data":[
		  {"reference":"line-latte","amount_tax":100},{"reference":"line-beans","amount_tax":0},{"reference":"line-card","amount_tax":0}]},
		"tax_breakdown":[{"amount":90,"tax_rate_details":{"percentage_decimal":"9.0","tax_type":"sales_tax"}}]}`)
	res, err := p.Calculate(context.Background(), stripeTestRequest())
	if err != nil {
		t.Fatalf("Calculate: %v", err)
	}
	if len(res.Breakdown) != 1 || res.Breakdown[0].AmountMinorUnits != 100 {
		t.Fatalf("breakdown = %+v, want one 100 entry", res.Breakdown)
	}
}

func TestStripeTaxProvider_NetworkErrorIsAnError(t *testing.T) {
	p := NewStripeTaxProvider("sk_test_123")
	p.BaseURL = "http://127.0.0.1:1" // nothing listens here
	if _, err := p.Calculate(context.Background(), stripeTestRequest()); err == nil {
		t.Fatal("expected a network error")
	}
}

func TestStripeTaxProvider_RequiresKeyAndCountry(t *testing.T) {
	if _, err := (&StripeTaxProvider{}).Calculate(context.Background(), stripeTestRequest()); err == nil {
		t.Error("expected an error with no secret key")
	}
	req := stripeTestRequest()
	req.Address.Country = ""
	if _, err := NewStripeTaxProvider("sk_test").Calculate(context.Background(), req); err == nil {
		t.Error("expected an error with no country")
	}
}

func TestStripeTaxCode_EveryCategoryMapped(t *testing.T) {
	for _, c := range []Category{CategoryPreparedFood, CategoryGrocery, CategoryNonTaxable} {
		if code, ok := StripeTaxCode(c); !ok || !strings.HasPrefix(code, "txcd_") {
			t.Errorf("category %s has no Stripe tax code", c)
		}
	}
}
