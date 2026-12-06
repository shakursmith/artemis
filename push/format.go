package push

import (
	"fmt"
	"strings"
	"time"
)

// Formatting helpers for push copy (contract "Events and recipients").

// ShortOrderID is the order display number: "#" + the first 4 characters of
// the order ID, uppercased ("a1b2c3d4-…" → "#A1B2"). The app shows the same
// number on order cards so staff can match them.
func ShortOrderID(orderID string) string {
	short := orderID
	if len(short) > 4 {
		short = short[:4]
	}
	return "#" + strings.ToUpper(short)
}

// currencySymbols covers the currencies we're likely to see; anything else
// is shown as "24.00 EUR"-style with the ISO code.
var currencySymbols = map[string]string{
	"USD": "$", "CAD": "$", "AUD": "$", "NZD": "$",
	"EUR": "€", "GBP": "£",
}

// zeroDecimalCurrencies have no minor unit (1 JPY is the smallest amount).
var zeroDecimalCurrencies = map[string]bool{"JPY": true, "KRW": true}

// FormatMoney renders minor units in the order's currency: 2400 USD → "$24.00".
func FormatMoney(minor int, currency string) string {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	if currency == "" {
		currency = "USD"
	}
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	var amount string
	if zeroDecimalCurrencies[currency] {
		amount = fmt.Sprintf("%d", minor)
	} else {
		amount = fmt.Sprintf("%d.%02d", minor/100, minor%100)
	}
	if sym, ok := currencySymbols[currency]; ok {
		return sign + sym + amount
	}
	return sign + amount + " " + currency
}

// FormatItemCount is "1 item" / "3 items".
func FormatItemCount(n int) string {
	if n == 1 {
		return "1 item"
	}
	return fmt.Sprintf("%d items", n)
}

// FormatClock renders t as "12:45 PM" in loc.
func FormatClock(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return t.In(loc).Format("3:04 PM")
}

// FormatPickupTime renders a pickup time in the location's timezone:
// "12:45 PM" when it's today (relative to now, also in loc), otherwise with
// the short weekday, "Sat 12:45 PM" (order-ahead orders for another day).
func FormatPickupTime(t, now time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	lt, ln := t.In(loc), now.In(loc)
	if lt.Year() == ln.Year() && lt.YearDay() == ln.YearDay() {
		return lt.Format("3:04 PM")
	}
	return lt.Format("Mon 3:04 PM")
}

// reasonTexts is the customer-facing text per statusReason
// (contracts/cart-checkout.yaml, "Reasons and notes").
var reasonTexts = map[string]string{
	"item_unavailable": "An item in your order is unavailable.",
	"too_busy":         "The shop is too busy to take your order right now.",
	"closing_soon":     "The shop is closing soon.",
	"kitchen_issue":    "The shop is having a kitchen issue.",
	"customer_request": "Cancelled at your request.",
	"no_response":      "The shop didn't respond in time.",
}

// ReasonText is the customer-facing text for a cancel reason. For `other`
// it is the staff note. It returns "" when there's nothing to show (e.g. a
// legacy reason-less cancel stored as `other` with no note); the caller
// picks a fallback.
func ReasonText(reason, note string) string {
	if reason == "other" {
		return strings.TrimSpace(note)
	}
	return reasonTexts[reason]
}
