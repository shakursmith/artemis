// Package tax calculates sales tax for checkout quotes.
//
// Tax is calculated by a TaxProvider (same pattern as PaymentProvider in
// handlers/payment_stub.go). Which provider runs is a server config choice:
//
//   - ManualRateProvider (default): uses the location's own rates
//     (locations.tax_rate_milli_percent / grocery_tax_rate_milli_percent),
//     picked per line from the item's tax category.
//   - StripeTaxProvider: calls the Stripe Tax Calculations API. Enabled with
//     TAX_PROVIDER=stripe + STRIPE_SECRET_KEY.
//   - FakeProvider: canned results / errors for tests.
//
// All money is integer minor units (cents for USD) and all rates are integer
// "milli-percent" (thousandths of a percent: 9.5% = 9500), so nothing in this
// package uses floating point for money. See "Rounding (exact rules)" in
// contracts/cart-checkout.yaml.
package tax

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
)

// Provider names, as returned in CheckoutQuote.taxProvider and stored on the
// quote / order rows.
const (
	ProviderManual = "manual"
	ProviderStripe = "stripe"
)

// Category is how an item is taxed (Item.taxCategory in the contracts).
type Category string

const (
	// CategoryPreparedFood — drinks, pastries, anything made in-store.
	// Taxed at the location's main rate. This is the default.
	CategoryPreparedFood Category = "prepared_food"
	// CategoryGrocery — bagged beans, packaged snacks. Taxed at the
	// location's grocery rate (often 0).
	CategoryGrocery Category = "grocery"
	// CategoryNonTaxable — gift cards, donations. Never taxed.
	CategoryNonTaxable Category = "non_taxable"
)

// DefaultCategory is used when a client omits taxCategory on create / import.
const DefaultCategory = CategoryPreparedFood

// ParseCategory validates a tax category string from a request or the DB.
// It returns false for anything outside the three known values (including "").
func ParseCategory(s string) (Category, bool) {
	switch Category(s) {
	case CategoryPreparedFood, CategoryGrocery, CategoryNonTaxable:
		return Category(s), true
	}
	return "", false
}

// MaxRateMilliPercent is the highest rate a location may store (20%).
const MaxRateMilliPercent = 20000

// ErrRateNotConfigured means the location has no tax rate set yet
// (taxRatePercent: null). The quote handler maps it to 502 TAX_UNAVAILABLE —
// we never guess tax.
var ErrRateNotConfigured = errors.New("location has no tax rate configured")

// Address is the location's street address. Orders are always picked up at
// the store, so this is where the sale happens for tax purposes.
type Address struct {
	Line1      string
	Line2      string
	City       string
	State      string
	PostalCode string
	Country    string // ISO 3166-1 alpha-2, e.g. "US"
}

// Rates are the location's tax settings, used by the manual provider.
type Rates struct {
	// PreparedFoodMilliPercent is the main rate. nil = not configured, which
	// makes every calculation fail with ErrRateNotConfigured.
	PreparedFoodMilliPercent *int
	// GroceryMilliPercent applies to CategoryGrocery lines (default 0).
	GroceryMilliPercent int
}

// Line is one cart line to tax.
type Line struct {
	// ID is the cart line item ID; results are keyed back to it.
	ID string
	// AmountMinorUnits is the line subtotal: (unit price + modifier deltas) * quantity.
	AmountMinorUnits int
	// Quantity is passed through to providers that want it (Stripe).
	Quantity int
	Category Category
}

// TaxRequest is everything a provider needs to price one cart.
type TaxRequest struct {
	CurrencyCode string // ISO 4217, e.g. "USD"
	Address      Address
	Rates        Rates
	Lines        []Line
}

// LineTax is the tax on one line.
type LineTax struct {
	ID            string
	TaxMinorUnits int
}

// BreakdownEntry is one row of the customer-facing tax summary
// (TaxBreakdownEntry in the contract).
type BreakdownEntry struct {
	Label            string
	RateMilliPercent int
	AmountMinorUnits int
}

// TaxResult is a provider's answer.
//
// Invariants every provider must keep (the quote handler re-checks them):
//   - Lines has one entry per request line, in the same order.
//   - TotalTaxMinorUnits == sum(Lines[].TaxMinorUnits).
//   - sum(Breakdown[].AmountMinorUnits) == TotalTaxMinorUnits.
type TaxResult struct {
	Provider           string
	CalculationID      string // Stripe calculation ID; "" for manual
	Lines              []LineTax
	Breakdown          []BreakdownEntry
	TotalTaxMinorUnits int
}

// TaxProvider calculates tax for a cart at a location.
type TaxProvider interface {
	// Name is the provider name ("manual" / "stripe") reported to clients.
	Name() string
	// Calculate prices req. Any error must block checkout (502
	// TAX_UNAVAILABLE); providers never return a 0-tax result to paper over
	// a failure.
	Calculate(ctx context.Context, req TaxRequest) (TaxResult, error)
}

// ---------------------------------------------------------------------------
// Rate helpers
// ---------------------------------------------------------------------------

// PercentToMilli converts a percentage from JSON (e.g. 9.5) to integer
// milli-percent (9500). It rejects values with more than 3 decimal places
// and anything outside 0–20%.
//
// JSON numbers arrive as float64, so 8.875 may really be 8.87499999…; we
// round to the nearest milli-percent and then check the float was already
// (almost exactly) on that boundary.
func PercentToMilli(p float64) (int, error) {
	if math.IsNaN(p) || math.IsInf(p, 0) {
		return 0, fmt.Errorf("must be a number")
	}
	if p < 0 || p > float64(MaxRateMilliPercent)/1000 {
		return 0, fmt.Errorf("must be between 0 and 20")
	}
	scaled := p * 1000
	rounded := math.Round(scaled)
	if math.Abs(scaled-rounded) > 1e-6 {
		return 0, fmt.Errorf("may have at most 3 decimal places")
	}
	return int(rounded), nil
}

// MilliToPercent converts milli-percent back to a percentage for JSON (9500 → 9.5).
func MilliToPercent(m int) float64 {
	return float64(m) / 1000
}

// FormatPercent renders a milli-percent rate for labels with trailing zeros
// trimmed: 9500 → "9.5", 10000 → "10", 8875 → "8.875".
func FormatPercent(m int) string {
	return strconv.FormatFloat(MilliToPercent(m), 'f', -1, 64)
}

// LineTaxHalfUp is the contract's per-line rounding rule:
//
//	floor((lineSubtotal * rateMilliPercent + 50000) / 100000)
//
// i.e. amount × rate%, rounded half-up to a whole minor unit. Amounts and
// rates are never negative, so Go's truncating integer division is floor.
// int64 keeps the intermediate product safe for very large lines.
func LineTaxHalfUp(amountMinorUnits, rateMilliPercent int) int {
	return int((int64(amountMinorUnits)*int64(rateMilliPercent) + 50000) / 100000)
}
