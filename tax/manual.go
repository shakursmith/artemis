package tax

import (
	"context"
	"fmt"
)

// ManualRateProvider taxes each line at the location's own rate for the
// line's category:
//
//	| category      | rate                         |
//	|---------------|------------------------------|
//	| prepared_food | Rates.PreparedFoodMilliPercent |
//	| grocery       | Rates.GroceryMilliPercent      |
//	| non_taxable   | 0                              |
//
// Tax is rounded half-up per line and the total is the plain sum of lines,
// so the numbers the customer sees always add up.
type ManualRateProvider struct{}

// NewManualRateProvider returns the default provider.
func NewManualRateProvider() *ManualRateProvider { return &ManualRateProvider{} }

// Name implements TaxProvider.
func (p *ManualRateProvider) Name() string { return ProviderManual }

// Calculate implements TaxProvider.
func (p *ManualRateProvider) Calculate(_ context.Context, req TaxRequest) (TaxResult, error) {
	// A location without a main rate can't be quoted at all — even a cart of
	// only grocery items — so an owner notices and sets it.
	if req.Rates.PreparedFoodMilliPercent == nil {
		return TaxResult{}, ErrRateNotConfigured
	}
	prepared := *req.Rates.PreparedFoodMilliPercent

	res := TaxResult{Provider: ProviderManual, Lines: make([]LineTax, 0, len(req.Lines))}

	// Breakdown groups line tax by rate. We keep insertion order (first line
	// at a rate wins) so output is deterministic, and remember whether any
	// prepared-food line used the rate to choose the label.
	type bucket struct {
		rate        int
		amount      int
		hasPrepared bool
	}
	var buckets []*bucket
	byRate := map[int]*bucket{}

	for _, line := range req.Lines {
		var rate int
		switch line.Category {
		case CategoryPreparedFood:
			rate = prepared
		case CategoryGrocery:
			rate = req.Rates.GroceryMilliPercent
		case CategoryNonTaxable:
			rate = 0
		default:
			// Should be impossible (DB has a CHECK constraint), but failing is
			// safer than silently taxing at the wrong rate.
			return TaxResult{}, fmt.Errorf("line %s: unknown tax category %q", line.ID, line.Category)
		}

		lineTax := LineTaxHalfUp(line.AmountMinorUnits, rate)
		res.Lines = append(res.Lines, LineTax{ID: line.ID, TaxMinorUnits: lineTax})
		res.TotalTaxMinorUnits += lineTax

		// Lines taxed at 0% never create a breakdown entry.
		if rate == 0 {
			continue
		}
		b, ok := byRate[rate]
		if !ok {
			b = &bucket{rate: rate}
			byRate[rate] = b
			buckets = append(buckets, b)
		}
		b.amount += lineTax
		if line.Category == CategoryPreparedFood {
			b.hasPrepared = true
		}
	}

	res.Breakdown = make([]BreakdownEntry, 0, len(buckets))
	for _, b := range buckets {
		// Contract labels: "Sales tax (9.5%)" for prepared food and
		// "Sales tax – grocery (2%)" for grocery. If grocery and prepared food
		// share a rate they share one entry, labelled as plain sales tax.
		label := fmt.Sprintf("Sales tax (%s%%)", FormatPercent(b.rate))
		if !b.hasPrepared {
			label = fmt.Sprintf("Sales tax – grocery (%s%%)", FormatPercent(b.rate))
		}
		res.Breakdown = append(res.Breakdown, BreakdownEntry{
			Label:            label,
			RateMilliPercent: b.rate,
			AmountMinorUnits: b.amount,
		})
	}
	return res, nil
}
