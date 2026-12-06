package push

import (
	"testing"
	"time"
)

func TestShortOrderID(t *testing.T) {
	cases := map[string]string{
		"a1b2c3d4-e5f6-7890-abcd-ef1234567890": "#A1B2",
		"ab":                                   "#AB",
		"":                                     "#",
	}
	for in, want := range cases {
		if got := ShortOrderID(in); got != want {
			t.Errorf("ShortOrderID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFormatMoney(t *testing.T) {
	cases := []struct {
		minor    int
		currency string
		want     string
	}{
		{2400, "USD", "$24.00"},
		{5, "usd", "$0.05"},
		{2400, "", "$24.00"}, // missing currency → USD
		{1999, "EUR", "€19.99"},
		{1500, "JPY", "1500 JPY"},
		{1234, "CHF", "12.34 CHF"},
		{-250, "USD", "-$2.50"},
	}
	for _, c := range cases {
		if got := FormatMoney(c.minor, c.currency); got != c.want {
			t.Errorf("FormatMoney(%d, %q) = %q, want %q", c.minor, c.currency, got, c.want)
		}
	}
}

func TestFormatItemCount(t *testing.T) {
	if FormatItemCount(1) != "1 item" || FormatItemCount(3) != "3 items" || FormatItemCount(0) != "0 items" {
		t.Error("item count pluralization is wrong")
	}
}

// TestFormatPickupTime: times are shown in the location's timezone, with
// the weekday only when the pickup isn't today (in that timezone).
func TestFormatPickupTime(t *testing.T) {
	chicago, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skip("tzdata unavailable")
	}
	// Thu 2026-12-03 18:45 UTC = 12:45 PM in Chicago.
	pickup := time.Date(2026, 12, 3, 18, 45, 0, 0, time.UTC)
	sameDay := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
	if got := FormatPickupTime(pickup, sameDay, chicago); got != "12:45 PM" {
		t.Errorf("same day = %q", got)
	}
	// 2026-12-04 03:00 UTC is still Dec 3 in Chicago → still "today".
	lateUTC := time.Date(2026, 12, 4, 3, 0, 0, 0, time.UTC)
	if got := FormatPickupTime(pickup, lateUTC, chicago); got != "12:45 PM" {
		t.Errorf("same local day across UTC midnight = %q", got)
	}
	dayBefore := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)
	if got := FormatPickupTime(pickup, dayBefore, chicago); got != "Thu 12:45 PM" {
		t.Errorf("other day = %q", got)
	}
	if got := FormatClock(pickup, nil); got != "6:45 PM" {
		t.Errorf("nil loc → UTC, got %q", got)
	}
}

func TestReasonText(t *testing.T) {
	if got := ReasonText("item_unavailable", "ignored"); got != "An item in your order is unavailable." {
		t.Errorf("item_unavailable = %q", got)
	}
	if got := ReasonText("other", "  Out of oat milk "); got != "Out of oat milk" {
		t.Errorf("other uses the note, got %q", got)
	}
	if got := ReasonText("other", ""); got != "" {
		t.Errorf("other without note = %q, want empty", got)
	}
	if got := ReasonText("no_response", ""); got != "The shop didn't respond in time." {
		t.Errorf("no_response = %q", got)
	}
}
