package tax

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func intPtr(v int) *int { return &v }

// TestManualRateProvider covers the contract's rounding rules, table-driven.
func TestManualRateProvider(t *testing.T) {
	tests := []struct {
		name          string
		rates         Rates
		lines         []Line
		wantLineTax   []int
		wantTotal     int
		wantBreakdown []BreakdownEntry
	}{
		{
			// The contract's worked example: 2 lattes @ 5.25 + beans @ 16.00 (grocery).
			name:  "contract worked example",
			rates: Rates{PreparedFoodMilliPercent: intPtr(9500), GroceryMilliPercent: 0},
			lines: []Line{
				{ID: "latte", AmountMinorUnits: 1050, Quantity: 2, Category: CategoryPreparedFood},
				{ID: "beans", AmountMinorUnits: 1600, Quantity: 1, Category: CategoryGrocery},
			},
			wantLineTax:   []int{100, 0}, // 1050 * 9.5% = 99.75 → 100
			wantTotal:     100,
			wantBreakdown: []BreakdownEntry{{Label: "Sales tax (9.5%)", RateMilliPercent: 9500, AmountMinorUnits: 100}},
		},
		{
			name:          "single rate single line",
			rates:         Rates{PreparedFoodMilliPercent: intPtr(8875)},
			lines:         []Line{{ID: "a", AmountMinorUnits: 1000, Quantity: 1, Category: CategoryPreparedFood}},
			wantLineTax:   []int{89}, // 88.75 → 89
			wantTotal:     89,
			wantBreakdown: []BreakdownEntry{{Label: "Sales tax (8.875%)", RateMilliPercent: 8875, AmountMinorUnits: 89}},
		},
		{
			// $0.05 at 9.5% = 0.475¢ → rounds down to 0 (below the half).
			name:          "half-up edge: 5 cents at 9.5% rounds down",
			rates:         Rates{PreparedFoodMilliPercent: intPtr(9500)},
			lines:         []Line{{ID: "a", AmountMinorUnits: 5, Quantity: 1, Category: CategoryPreparedFood}},
			wantLineTax:   []int{0},
			wantTotal:     0,
			wantBreakdown: []BreakdownEntry{{Label: "Sales tax (9.5%)", RateMilliPercent: 9500, AmountMinorUnits: 0}},
		},
		{
			// Exactly half a cent rounds UP: 100 * 0.5% = 0.5 → 1.
			name:          "half-up edge: exactly half rounds up",
			rates:         Rates{PreparedFoodMilliPercent: intPtr(500)},
			lines:         []Line{{ID: "a", AmountMinorUnits: 100, Quantity: 1, Category: CategoryPreparedFood}},
			wantLineTax:   []int{1},
			wantTotal:     1,
			wantBreakdown: []BreakdownEntry{{Label: "Sales tax (0.5%)", RateMilliPercent: 500, AmountMinorUnits: 1}},
		},
		{
			// Just under half: 99 * 0.5% = 0.495 → 0.
			name:          "half-up edge: just under half rounds down",
			rates:         Rates{PreparedFoodMilliPercent: intPtr(500)},
			lines:         []Line{{ID: "a", AmountMinorUnits: 99, Quantity: 1, Category: CategoryPreparedFood}},
			wantLineTax:   []int{0},
			wantTotal:     0,
			wantBreakdown: []BreakdownEntry{{Label: "Sales tax (0.5%)", RateMilliPercent: 500, AmountMinorUnits: 0}},
		},
		{
			// Per-line rounding: three lines of 0.475¢ each → 0 each. Rounding
			// the subtotal (15 * 9.5% = 1.425 → 1) would give a different answer.
			name:  "rounded per line, not on the subtotal",
			rates: Rates{PreparedFoodMilliPercent: intPtr(9500)},
			lines: []Line{
				{ID: "a", AmountMinorUnits: 5, Quantity: 1, Category: CategoryPreparedFood},
				{ID: "b", AmountMinorUnits: 5, Quantity: 1, Category: CategoryPreparedFood},
				{ID: "c", AmountMinorUnits: 5, Quantity: 1, Category: CategoryPreparedFood},
			},
			wantLineTax:   []int{0, 0, 0},
			wantTotal:     0,
			wantBreakdown: []BreakdownEntry{{Label: "Sales tax (9.5%)", RateMilliPercent: 9500, AmountMinorUnits: 0}},
		},
		{
			name:          "zero rate: no tax and no breakdown entry",
			rates:         Rates{PreparedFoodMilliPercent: intPtr(0)},
			lines:         []Line{{ID: "a", AmountMinorUnits: 1234, Quantity: 1, Category: CategoryPreparedFood}},
			wantLineTax:   []int{0},
			wantTotal:     0,
			wantBreakdown: []BreakdownEntry{},
		},
		{
			// Quantity is already folded into the amount: 3 × 425 = 1275 at 10%.
			name:          "quantity greater than one",
			rates:         Rates{PreparedFoodMilliPercent: intPtr(10000)},
			lines:         []Line{{ID: "a", AmountMinorUnits: 1275, Quantity: 3, Category: CategoryPreparedFood}},
			wantLineTax:   []int{128}, // 127.5 → 128
			wantTotal:     128,
			wantBreakdown: []BreakdownEntry{{Label: "Sales tax (10%)", RateMilliPercent: 10000, AmountMinorUnits: 128}},
		},
		{
			name:  "mixed categories with a non-zero grocery rate",
			rates: Rates{PreparedFoodMilliPercent: intPtr(9500), GroceryMilliPercent: 2250},
			lines: []Line{
				{ID: "latte", AmountMinorUnits: 1050, Quantity: 2, Category: CategoryPreparedFood},
				{ID: "beans", AmountMinorUnits: 1600, Quantity: 1, Category: CategoryGrocery},
				{ID: "card", AmountMinorUnits: 2500, Quantity: 1, Category: CategoryNonTaxable},
				{ID: "muffin", AmountMinorUnits: 375, Quantity: 1, Category: CategoryPreparedFood},
			},
			// latte 99.75→100, beans 36→36, card 0, muffin 35.625→36
			wantLineTax: []int{100, 36, 0, 36},
			wantTotal:   172,
			wantBreakdown: []BreakdownEntry{
				{Label: "Sales tax (9.5%)", RateMilliPercent: 9500, AmountMinorUnits: 136},
				{Label: "Sales tax – grocery (2.25%)", RateMilliPercent: 2250, AmountMinorUnits: 36},
			},
		},
		{
			// Grocery and prepared share a rate → one combined entry.
			name:  "same rate for grocery and prepared shares one entry",
			rates: Rates{PreparedFoodMilliPercent: intPtr(5000), GroceryMilliPercent: 5000},
			lines: []Line{
				{ID: "beans", AmountMinorUnits: 1000, Quantity: 1, Category: CategoryGrocery},
				{ID: "latte", AmountMinorUnits: 1000, Quantity: 1, Category: CategoryPreparedFood},
			},
			wantLineTax:   []int{50, 50},
			wantTotal:     100,
			wantBreakdown: []BreakdownEntry{{Label: "Sales tax (5%)", RateMilliPercent: 5000, AmountMinorUnits: 100}},
		},
		{
			name:          "non_taxable only",
			rates:         Rates{PreparedFoodMilliPercent: intPtr(9500)},
			lines:         []Line{{ID: "card", AmountMinorUnits: 5000, Quantity: 1, Category: CategoryNonTaxable}},
			wantLineTax:   []int{0},
			wantTotal:     0,
			wantBreakdown: []BreakdownEntry{},
		},
	}

	p := NewManualRateProvider()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := p.Calculate(context.Background(), TaxRequest{CurrencyCode: "USD", Rates: tt.rates, Lines: tt.lines})
			if err != nil {
				t.Fatalf("Calculate: %v", err)
			}
			if res.Provider != ProviderManual {
				t.Errorf("provider = %q, want manual", res.Provider)
			}
			if len(res.Lines) != len(tt.lines) {
				t.Fatalf("got %d lines, want %d", len(res.Lines), len(tt.lines))
			}
			for i, lt := range res.Lines {
				if lt.ID != tt.lines[i].ID {
					t.Errorf("line %d id = %q, want %q (order must match request)", i, lt.ID, tt.lines[i].ID)
				}
				if lt.TaxMinorUnits != tt.wantLineTax[i] {
					t.Errorf("line %s tax = %d, want %d", lt.ID, lt.TaxMinorUnits, tt.wantLineTax[i])
				}
			}
			if res.TotalTaxMinorUnits != tt.wantTotal {
				t.Errorf("total = %d, want %d", res.TotalTaxMinorUnits, tt.wantTotal)
			}
			if !reflect.DeepEqual(res.Breakdown, tt.wantBreakdown) {
				t.Errorf("breakdown = %+v, want %+v", res.Breakdown, tt.wantBreakdown)
			}
			// Invariant: breakdown always sums to the total.
			sum := 0
			for _, b := range res.Breakdown {
				sum += b.AmountMinorUnits
			}
			if sum != res.TotalTaxMinorUnits {
				t.Errorf("breakdown sums to %d, total is %d", sum, res.TotalTaxMinorUnits)
			}
		})
	}
}

func TestManualRateProvider_NoRateConfigured(t *testing.T) {
	_, err := NewManualRateProvider().Calculate(context.Background(), TaxRequest{
		Lines: []Line{{ID: "a", AmountMinorUnits: 100, Quantity: 1, Category: CategoryGrocery}},
	})
	if !errors.Is(err, ErrRateNotConfigured) {
		t.Fatalf("err = %v, want ErrRateNotConfigured", err)
	}
}

func TestManualRateProvider_UnknownCategory(t *testing.T) {
	_, err := NewManualRateProvider().Calculate(context.Background(), TaxRequest{
		Rates: Rates{PreparedFoodMilliPercent: intPtr(9500)},
		Lines: []Line{{ID: "a", AmountMinorUnits: 100, Quantity: 1, Category: "alcohol"}},
	})
	if err == nil {
		t.Fatal("expected an error for an unknown category")
	}
}

func TestPercentToMilli(t *testing.T) {
	ok := map[float64]int{0: 0, 9.5: 9500, 10.25: 10250, 8.875: 8875, 20: 20000, 0.001: 1}
	for in, want := range ok {
		got, err := PercentToMilli(in)
		if err != nil || got != want {
			t.Errorf("PercentToMilli(%v) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []float64{-0.1, 20.001, 25, 9.1234, 0.0005} {
		if _, err := PercentToMilli(bad); err == nil {
			t.Errorf("PercentToMilli(%v) should fail", bad)
		}
	}
}

func TestFormatPercent(t *testing.T) {
	cases := map[int]string{9500: "9.5", 10000: "10", 8875: "8.875", 0: "0", 1: "0.001"}
	for in, want := range cases {
		if got := FormatPercent(in); got != want {
			t.Errorf("FormatPercent(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestParseCategory(t *testing.T) {
	for _, s := range []string{"prepared_food", "grocery", "non_taxable"} {
		if _, ok := ParseCategory(s); !ok {
			t.Errorf("ParseCategory(%q) should be valid", s)
		}
	}
	for _, s := range []string{"", "food", "PREPARED_FOOD"} {
		if _, ok := ParseCategory(s); ok {
			t.Errorf("ParseCategory(%q) should be invalid", s)
		}
	}
}

func TestFakeProvider(t *testing.T) {
	boom := errors.New("boom")
	f := &FakeProvider{Err: boom}
	if _, err := f.Calculate(context.Background(), TaxRequest{}); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if len(f.Requests) != 1 {
		t.Fatalf("recorded %d requests, want 1", len(f.Requests))
	}
}
