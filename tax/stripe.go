package tax

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultStripeBaseURL is the live Stripe API. Tests point the provider at an
// httptest server instead.
const DefaultStripeBaseURL = "https://api.stripe.com"

// stripeTaxCodes maps our tax categories to Stripe product tax codes — the one
// place this mapping lives. Verified against https://docs.stripe.com/tax/tax-codes:
//
//   - txcd_40060003 "Food for Immediate Consumption" — heated foods, heated or
//     dispensed beverages, food sold with utensils (café drinks + pastries).
//   - txcd_40040000 "Food for Non-Immediate Consumption" — grocery food
//     (bagged beans, packaged snacks).
//   - txcd_00000000 "Nontaxable".
var stripeTaxCodes = map[Category]string{
	CategoryPreparedFood: "txcd_40060003",
	CategoryGrocery:      "txcd_40040000",
	CategoryNonTaxable:   "txcd_00000000",
}

// StripeTaxCode returns the Stripe tax code for a category.
func StripeTaxCode(c Category) (string, bool) {
	code, ok := stripeTaxCodes[c]
	return code, ok
}

// StripeTaxProvider calculates tax with the Stripe Tax Calculations API
// (POST /v1/tax/calculations). It uses a plain HTTP client rather than
// stripe-go to avoid a large dependency for a single endpoint.
//
// Every order is an in-store pickup, so the location's address is sent as
// both the customer address and the ship-from address. Lines are
// tax_behavior=exclusive (menu prices don't include tax).
//
// GOTCHA: Stripe only calculates tax where the account has added a tax
// registration. Everywhere else it returns 0 tax WITHOUT an error. Add the
// registration in the Stripe dashboard before switching TAX_PROVIDER=stripe.
type StripeTaxProvider struct {
	SecretKey  string
	BaseURL    string // defaults to DefaultStripeBaseURL
	HTTPClient *http.Client
}

// NewStripeTaxProvider builds a provider with a 10s timeout so a slow Stripe
// call fails the quote (502) instead of hanging checkout.
func NewStripeTaxProvider(secretKey string) *StripeTaxProvider {
	return &StripeTaxProvider{
		SecretKey:  secretKey,
		BaseURL:    DefaultStripeBaseURL,
		HTTPClient: &http.Client{Timeout: 10 * time.Second},
	}
}

// Name implements TaxProvider.
func (p *StripeTaxProvider) Name() string { return ProviderStripe }

// stripeCalculation is the subset of the tax.calculation object we read.
type stripeCalculation struct {
	ID                 string `json:"id"`
	TaxAmountExclusive int    `json:"tax_amount_exclusive"`
	LineItems          struct {
		Data []struct {
			Reference string `json:"reference"`
			AmountTax int    `json:"amount_tax"`
		} `json:"data"`
		HasMore bool `json:"has_more"`
	} `json:"line_items"`
	TaxBreakdown []struct {
		Amount         int `json:"amount"`
		TaxRateDetails struct {
			PercentageDecimal string `json:"percentage_decimal"`
			TaxType           string `json:"tax_type"`
		} `json:"tax_rate_details"`
	} `json:"tax_breakdown"`
}

// stripeErrorBody is Stripe's standard error envelope.
type stripeErrorBody struct {
	Error struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// buildForm encodes req as Stripe's form parameters. Split out so tests can
// assert on the exact mapping.
func (p *StripeTaxProvider) buildForm(req TaxRequest) (url.Values, error) {
	form := url.Values{}
	form.Set("currency", strings.ToLower(req.CurrencyCode))

	// In-store pickup: the store's address is where the customer takes the goods.
	addr := req.Address
	setAddr := func(prefix string) {
		form.Set(prefix+"[line1]", addr.Line1)
		if addr.Line2 != "" {
			form.Set(prefix+"[line2]", addr.Line2)
		}
		form.Set(prefix+"[city]", addr.City)
		form.Set(prefix+"[state]", addr.State)
		form.Set(prefix+"[postal_code]", addr.PostalCode)
		form.Set(prefix+"[country]", addr.Country)
	}
	setAddr("customer_details[address]")
	form.Set("customer_details[address_source]", "shipping")
	setAddr("ship_from_details[address]")

	for i, line := range req.Lines {
		code, ok := StripeTaxCode(line.Category)
		if !ok {
			return nil, fmt.Errorf("line %s: no Stripe tax code for category %q", line.ID, line.Category)
		}
		prefix := fmt.Sprintf("line_items[%d]", i)
		// amount is the LINE TOTAL (unit price × quantity), per Stripe docs.
		form.Set(prefix+"[amount]", strconv.Itoa(line.AmountMinorUnits))
		form.Set(prefix+"[quantity]", strconv.Itoa(max(line.Quantity, 1)))
		form.Set(prefix+"[reference]", line.ID)
		form.Set(prefix+"[tax_code]", code)
		form.Set(prefix+"[tax_behavior]", "exclusive")
	}

	// line_items is not returned unless expanded; we need per-line tax.
	form.Set("expand[]", "line_items")
	return form, nil
}

// Calculate implements TaxProvider.
func (p *StripeTaxProvider) Calculate(ctx context.Context, req TaxRequest) (TaxResult, error) {
	if p.SecretKey == "" {
		return TaxResult{}, fmt.Errorf("stripe tax: STRIPE_SECRET_KEY is not set")
	}
	if req.Address.Country == "" {
		return TaxResult{}, fmt.Errorf("stripe tax: location has no country in its address")
	}
	// Stripe allows at most 100 line items per calculation.
	if len(req.Lines) > 100 {
		return TaxResult{}, fmt.Errorf("stripe tax: %d lines exceeds Stripe's 100 line limit", len(req.Lines))
	}

	form, err := p.buildForm(req)
	if err != nil {
		return TaxResult{}, err
	}

	base := p.BaseURL
	if base == "" {
		base = DefaultStripeBaseURL
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(base, "/")+"/v1/tax/calculations", strings.NewReader(form.Encode()))
	if err != nil {
		return TaxResult{}, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+p.SecretKey)
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	client := p.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return TaxResult{}, fmt.Errorf("stripe tax: request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return TaxResult{}, fmt.Errorf("stripe tax: reading response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var se stripeErrorBody
		_ = json.Unmarshal(body, &se)
		return TaxResult{}, fmt.Errorf("stripe tax: HTTP %d %s: %s", resp.StatusCode, se.Error.Code, se.Error.Message)
	}

	var calc stripeCalculation
	if err := json.Unmarshal(body, &calc); err != nil {
		return TaxResult{}, fmt.Errorf("stripe tax: decoding response: %w", err)
	}
	return mapStripeCalculation(req, calc)
}

// mapStripeCalculation turns Stripe's response into a TaxResult, checking that
// every request line came back and the numbers add up. Any inconsistency is an
// error (→ 502) rather than a guess.
func mapStripeCalculation(req TaxRequest, calc stripeCalculation) (TaxResult, error) {
	if calc.LineItems.HasMore {
		return TaxResult{}, fmt.Errorf("stripe tax: line_items truncated (has_more)")
	}
	taxByRef := make(map[string]int, len(calc.LineItems.Data))
	for _, li := range calc.LineItems.Data {
		taxByRef[li.Reference] = li.AmountTax
	}

	res := TaxResult{Provider: ProviderStripe, CalculationID: calc.ID, Lines: make([]LineTax, 0, len(req.Lines))}
	for _, line := range req.Lines {
		t, ok := taxByRef[line.ID]
		if !ok {
			return TaxResult{}, fmt.Errorf("stripe tax: response is missing line %s", line.ID)
		}
		res.Lines = append(res.Lines, LineTax{ID: line.ID, TaxMinorUnits: t})
		res.TotalTaxMinorUnits += t
	}
	if res.TotalTaxMinorUnits != calc.TaxAmountExclusive {
		return TaxResult{}, fmt.Errorf("stripe tax: line tax sums to %d but tax_amount_exclusive is %d",
			res.TotalTaxMinorUnits, calc.TaxAmountExclusive)
	}

	// Breakdown: one entry per Stripe breakdown row with a non-zero amount
	// (Stripe also lists 0-amount rows, e.g. "not_collecting" jurisdictions).
	res.Breakdown = []BreakdownEntry{}
	sum := 0
	for _, b := range calc.TaxBreakdown {
		if b.Amount == 0 {
			continue
		}
		rate := parseStripePercent(b.TaxRateDetails.PercentageDecimal)
		res.Breakdown = append(res.Breakdown, BreakdownEntry{
			Label:            fmt.Sprintf("%s (%s%%)", stripeTaxTypeLabel(b.TaxRateDetails.TaxType), FormatPercent(rate)),
			RateMilliPercent: rate,
			AmountMinorUnits: b.Amount,
		})
		sum += b.Amount
	}
	// The contract promises breakdown entries add up to the total. If Stripe's
	// rows don't (e.g. inclusive rows mixed in), fall back to one summary row
	// at the effective rate so the screen still adds up.
	if sum != res.TotalTaxMinorUnits {
		res.Breakdown = []BreakdownEntry{}
		if res.TotalTaxMinorUnits > 0 {
			subtotal := 0
			for _, l := range req.Lines {
				subtotal += l.AmountMinorUnits
			}
			rate := 0
			if subtotal > 0 {
				rate = int(math.Round(float64(res.TotalTaxMinorUnits) * 100000 / float64(subtotal)))
			}
			res.Breakdown = append(res.Breakdown, BreakdownEntry{
				Label:            fmt.Sprintf("Sales tax (%s%%)", FormatPercent(rate)),
				RateMilliPercent: rate,
				AmountMinorUnits: res.TotalTaxMinorUnits,
			})
		}
	}
	return res, nil
}

// parseStripePercent converts Stripe's percentage_decimal string ("9.5",
// "10.25") to milli-percent, rounding to the nearest thousandth.
func parseStripePercent(s string) int {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return int(math.Round(f * 1000))
}

// stripeTaxTypeLabel turns Stripe's tax_type ("sales_tax") into a label ("Sales tax").
func stripeTaxTypeLabel(t string) string {
	switch t {
	case "", "sales_tax":
		return "Sales tax"
	case "vat":
		return "VAT"
	case "gst":
		return "GST"
	case "hst":
		return "HST"
	case "pst":
		return "PST"
	case "qst":
		return "QST"
	}
	s := strings.ReplaceAll(t, "_", " ")
	return strings.ToUpper(s[:1]) + s[1:]
}
