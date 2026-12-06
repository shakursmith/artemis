package pickup

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/pantheon/artemis/db"
)

// =============================================================================
// Fixtures
// =============================================================================

// mustUTC parses an RFC 3339 timestamp or fails the test.
func mustUTC(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("bad timestamp %q: %v", s, err)
	}
	return v
}

func ptrTime(t time.Time) *time.Time { return &t }

func strPtr(s string) *string { return &s }

// everyDay builds an OpeningHours JSON blob with the same ranges every day.
func everyDay(ranges ...db.TimeRange) string {
	dh := &db.DayHours{Ranges: ranges}
	b, _ := json.Marshal(db.OpeningHours{
		Monday: dh, Tuesday: dh, Wednesday: dh, Thursday: dh, Friday: dh, Saturday: dh, Sunday: dh,
	})
	return string(b)
}

// location builds a Location with a timezone and optional hours/special hours.
func location(tz string, openingHours string, special ...db.SpecialHours) *db.Location {
	loc := &db.Location{ID: "loc-1"}
	if tz != "" {
		loc.Timezone = strPtr(tz)
	}
	if openingHours != "" {
		loc.OpeningHours = strPtr(openingHours)
	}
	if len(special) > 0 {
		b, _ := json.Marshal(special)
		loc.SpecialHours = strPtr(string(b))
	}
	return loc
}

// The contract's worked-example cart: latte (5 min) × 2 + sandwich (15) × 1
// → base 15, volume 4, prep 19.
var workedCart = []Line{{PrepTimeMinutes: 5, Quantity: 2}, {PrepTimeMinutes: 15, Quantity: 1}}

// LA shop open 07:00–17:00 every day (2026-12-05 is a Saturday, PST = UTC−8).
func laShop() *db.Location {
	return location("America/Los_Angeles", everyDay(db.TimeRange{Open: "07:00", Close: "17:00"}))
}

// fmtPtr renders an optional time for error messages / comparisons.
func fmtPtr(t *time.Time) string {
	if t == nil {
		return "<nil>"
	}
	return t.UTC().Format(time.RFC3339)
}

// =============================================================================
// Prep minutes (base + volume)
// =============================================================================

func TestPrepMinutes(t *testing.T) {
	tests := []struct {
		name  string
		lines []Line
		want  int
	}{
		{"single item", []Line{{PrepTimeMinutes: 3, Quantity: 1}}, 3},
		{"several items, max wins", []Line{{5, 1}, {12, 1}, {3, 1}}, 12 + 2*2},
		{"worked example", workedCart, 19},
		{"volume term", []Line{{5, 4}}, 5 + 2*3},
		{"volume cap at 20", []Line{{5, 50}}, 5 + 20},
		{"volume exactly at cap", []Line{{5, 11}}, 5 + 20},
		{"zero prep falls back to default", []Line{{0, 1}}, DefaultPrepMinutes},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := PrepMinutes(tt.lines)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("PrepMinutes = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestCalculate_NoLines(t *testing.T) {
	for _, lines := range [][]Line{nil, {{PrepTimeMinutes: 5, Quantity: 0}}} {
		if _, err := Calculate(lines, db.PickupSettings{}, laShop(), time.Now()); err != ErrNoLines {
			t.Errorf("Calculate(%v) err = %v, want ErrNoLines", lines, err)
		}
	}
}

// =============================================================================
// Full estimate (table-driven, includes every worked example in the contract)
// =============================================================================

func TestCalculate(t *testing.T) {
	type want struct {
		prep, buffer int
		ready        string // estimatedReadyAt (rangeLowAt), UTC
		high         string // rangeHighAt
		available    bool
		reason       string
		paused       string // pickupPausedUntil, "" = nil
		earliest     string // earliestScheduledSlot, "" = nil
	}

	// Shop that closes at 12:45 today (Sat) and opens 07:00 tomorrow.
	closesEarly := location("America/Los_Angeles",
		everyDay(db.TimeRange{Open: "07:00", Close: "17:00"}),
		db.SpecialHours{Date: "2026-12-05", Reason: "Early close", Hours: &db.DayHours{Ranges: []db.TimeRange{{Open: "07:00", Close: "12:45"}}}},
	)

	tests := []struct {
		name     string
		lines    []Line
		settings db.PickupSettings
		loc      *db.Location
		now      string
		want     want
	}{
		{
			name:  "worked example, busy off",
			lines: workedCart, loc: laShop(), now: "2026-12-05T20:21:00Z",
			want: want{19, 0, "2026-12-05T20:40:00Z", "2026-12-05T20:50:00Z", true, "", "", "2026-12-05T20:45:00Z"},
		},
		{
			name:  "worked example, busy on buffer 10",
			lines: workedCart, loc: laShop(), now: "2026-12-05T20:21:00Z",
			settings: db.PickupSettings{BusyModeEnabled: true, BusyBufferMinutes: 10},
			want:     want{19, 10, "2026-12-05T20:50:00Z", "2026-12-05T21:00:00Z", true, "", "", "2026-12-05T21:00:00Z"},
		},
		{
			name:  "busy buffer kept but ignored when busy mode off",
			lines: workedCart, loc: laShop(), now: "2026-12-05T20:21:00Z",
			settings: db.PickupSettings{BusyModeEnabled: false, BusyBufferMinutes: 30},
			want:     want{19, 0, "2026-12-05T20:40:00Z", "2026-12-05T20:50:00Z", true, "", "", "2026-12-05T20:45:00Z"},
		},
		{
			name:  "worked example, closing soon → earliest rolls to tomorrow 07:30",
			lines: workedCart, loc: closesEarly, now: "2026-12-05T20:21:00Z",
			settings: db.PickupSettings{BusyModeEnabled: true, BusyBufferMinutes: 10},
			want:     want{19, 10, "2026-12-05T20:50:00Z", "2026-12-05T21:00:00Z", false, ReasonClosingSoon, "", "2026-12-06T15:30:00Z"},
		},
		{
			name:  "worked example, paused until 13:10",
			lines: workedCart, loc: laShop(), now: "2026-12-05T20:21:00Z",
			settings: db.PickupSettings{BusyBufferMinutes: 10, PickupPausedUntil: ptrTime(time.Date(2026, 12, 5, 21, 10, 0, 0, time.UTC))},
			want:     want{19, 0, "2026-12-05T20:40:00Z", "2026-12-05T20:50:00Z", false, ReasonPaused, "2026-12-05T21:10:00Z", "2026-12-05T21:15:00Z"},
		},
		{
			name:  "pause in the past is ignored",
			lines: workedCart, loc: laShop(), now: "2026-12-05T20:21:00Z",
			settings: db.PickupSettings{PickupPausedUntil: ptrTime(time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC))},
			want:     want{19, 0, "2026-12-05T20:40:00Z", "2026-12-05T20:50:00Z", true, "", "", "2026-12-05T20:45:00Z"},
		},
		{
			name:  "pause wins over closed",
			lines: workedCart, loc: laShop(), now: "2026-12-05T14:00:00Z", // 06:00 local, closed
			settings: db.PickupSettings{PickupPausedUntil: ptrTime(time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC))}, // 08:00 local
			// candidate = max(06:20, 08:00) = 08:00 → R opens 07:00 (> now) so start = max(08:00, 07:19) → 08:00
			want: want{19, 0, "2026-12-05T14:20:00Z", "2026-12-05T14:30:00Z", false, ReasonPaused, "2026-12-05T16:00:00Z", "2026-12-05T16:00:00Z"},
		},
		{
			name:  "worked example, closed now opens soon (open+prep rule)",
			lines: workedCart, loc: laShop(), now: "2026-12-05T14:50:00Z",
			want: want{19, 0, "2026-12-05T15:10:00Z", "2026-12-05T15:20:00Z", false, ReasonClosed, "", "2026-12-05T15:30:00Z"},
		},
		{
			name:  "closed after hours → tomorrow open+prep",
			lines: []Line{{3, 1}}, loc: laShop(), now: "2026-12-06T03:00:00Z", // 19:00 local Sat
			// Sun 07:00 + 3 = 07:03 → 07:15 local = 15:15Z
			want: want{3, 0, "2026-12-06T03:05:00Z", "2026-12-06T03:15:00Z", false, ReasonClosed, "", "2026-12-06T15:15:00Z"},
		},
		{
			name:  "ready exactly at close is closing soon",
			lines: []Line{{14, 1}}, loc: laShop(), now: "2026-12-06T00:46:00Z", // 16:46 → ready 17:00
			want: want{14, 0, "2026-12-06T01:00:00Z", "2026-12-06T01:10:00Z", false, ReasonClosingSoon, "", "2026-12-06T15:15:00Z"},
		},
		{
			name:  "ready 16:55 available; ceil15 = 17:00 spills to tomorrow",
			lines: []Line{{9, 1}}, loc: laShop(), now: "2026-12-06T00:46:00Z", // 16:55
			want: want{9, 0, "2026-12-06T00:55:00Z", "2026-12-06T01:05:00Z", true, "", "", "2026-12-06T15:15:00Z"},
		},
		{
			name:  "rounding: seconds push to the next 5-minute mark",
			lines: workedCart, loc: laShop(), now: "2026-12-05T20:21:01Z", // 12:40:01 → 12:45
			want: want{19, 0, "2026-12-05T20:45:00Z", "2026-12-05T20:55:00Z", true, "", "", "2026-12-05T20:45:00Z"},
		},
		{
			name:  "earliest slot rounds up to 15 minutes",
			lines: []Line{{3, 1}}, loc: laShop(), now: "2026-12-05T20:00:00Z", // ready 12:05 → slot 12:15
			want: want{3, 0, "2026-12-05T20:05:00Z", "2026-12-05T20:15:00Z", true, "", "", "2026-12-05T20:15:00Z"},
		},
		{
			name:  "closed all day (special hours null) → next day",
			lines: []Line{{3, 1}},
			loc: location("America/Los_Angeles", everyDay(db.TimeRange{Open: "07:00", Close: "17:00"}),
				db.SpecialHours{Date: "2026-12-05", Reason: "Holiday", Hours: nil}),
			now:  "2026-12-05T20:00:00Z",
			want: want{3, 0, "2026-12-05T20:05:00Z", "2026-12-05T20:15:00Z", false, ReasonClosed, "", "2026-12-06T15:15:00Z"},
		},
		{
			name:  "no hours configured: never closed, earliest = ceil15(ready)",
			lines: []Line{{3, 1}}, loc: location("America/Los_Angeles", ""), now: "2026-12-05T11:00:00Z", // 03:00 local
			want: want{3, 0, "2026-12-05T11:05:00Z", "2026-12-05T11:15:00Z", true, "", "", "2026-12-05T11:15:00Z"},
		},
		{
			name:  "no hours, no timezone (UTC fallback)",
			lines: workedCart, loc: location("", ""), now: "2026-12-05T23:50:00Z",
			// ready 00:09 → 00:10 next day; earliest 00:15
			want: want{19, 0, "2026-12-06T00:10:00Z", "2026-12-06T00:20:00Z", true, "", "", "2026-12-06T00:15:00Z"},
		},
		{
			name:  "invalid timezone falls back to UTC",
			lines: workedCart, loc: location("Not/AZone", everyDay(db.TimeRange{Open: "07:00", Close: "17:00"})), now: "2026-12-05T12:21:00Z",
			want: want{19, 0, "2026-12-05T12:40:00Z", "2026-12-05T12:50:00Z", true, "", "", "2026-12-05T12:45:00Z"},
		},
		{
			name:  "never open in the next week → earliest nil",
			lines: []Line{{3, 1}}, loc: location("UTC", "{}"), now: "2026-12-05T12:00:00Z",
			want: want{3, 0, "2026-12-05T12:05:00Z", "2026-12-05T12:15:00Z", false, ReasonClosed, "", ""},
		},
		{
			name:  "paused for more than 7 days → earliest nil",
			lines: []Line{{3, 1}}, loc: laShop(), now: "2026-12-05T20:00:00Z",
			settings: db.PickupSettings{PickupPausedUntil: ptrTime(time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC))},
			want:     want{3, 0, "2026-12-05T20:05:00Z", "2026-12-05T20:15:00Z", false, ReasonPaused, "2026-12-13T20:00:00Z", ""},
		},
		{
			name:  "earliest slot after a pause that ends after close → next day",
			lines: []Line{{3, 1}}, loc: laShop(), now: "2026-12-05T20:00:00Z",
			settings: db.PickupSettings{PickupPausedUntil: ptrTime(time.Date(2026, 12, 6, 2, 0, 0, 0, time.UTC))}, // 18:00 local
			want:     want{3, 0, "2026-12-05T20:05:00Z", "2026-12-05T20:15:00Z", false, ReasonPaused, "2026-12-06T02:00:00Z", "2026-12-06T15:15:00Z"},
		},
		{
			name:  "overnight range open across midnight (bar 18:00–02:00)",
			lines: []Line{{10, 1}},
			loc:   location("America/Los_Angeles", everyDay(db.TimeRange{Open: "18:00", Close: "02:00"})),
			now:   "2026-12-06T08:30:00Z", // 00:30 local Sunday, inside Saturday's range
			// ready 00:40, close 02:00 → available; earliest 00:45
			want: want{10, 0, "2026-12-06T08:40:00Z", "2026-12-06T08:50:00Z", true, "", "", "2026-12-06T08:45:00Z"},
		},
		{
			name:  "overnight range closing soon rolls to the evening",
			lines: []Line{{10, 1}},
			loc:   location("America/Los_Angeles", everyDay(db.TimeRange{Open: "18:00", Close: "02:00"})),
			now:   "2026-12-06T09:55:00Z", // 01:55 local → ready 02:05 ≥ 02:00
			// next range opens Sun 18:00 → 18:10 → 18:15 local = 02:15Z Mon
			want: want{10, 0, "2026-12-06T10:05:00Z", "2026-12-06T10:15:00Z", false, ReasonClosingSoon, "", "2026-12-07T02:15:00Z"},
		},
		{
			name:  "split shift: earliest moves to the afternoon range",
			lines: []Line{{10, 1}},
			loc:   location("UTC", everyDay(db.TimeRange{Open: "07:00", Close: "11:00"}, db.TimeRange{Open: "13:00", Close: "17:00"})),
			now:   "2026-12-05T10:50:00Z",
			// ready 11:00 ≥ close → closing soon; 13:00 + 10 → 13:15
			want: want{10, 0, "2026-12-05T11:00:00Z", "2026-12-05T11:10:00Z", false, ReasonClosingSoon, "", "2026-12-05T13:15:00Z"},
		},
		{
			name:  "half-hour timezone (Asia/Kolkata, UTC+5:30)",
			lines: workedCart,
			loc:   location("Asia/Kolkata", everyDay(db.TimeRange{Open: "07:00", Close: "17:00"})),
			now:   "2026-12-05T06:51:00Z", // 12:21 local
			want:  want{19, 0, "2026-12-05T07:10:00Z", "2026-12-05T07:20:00Z", true, "", "", "2026-12-05T07:15:00Z"},
		},
		{
			name:  "45-minute timezone (Asia/Kathmandu, UTC+5:45) slots on local grid",
			lines: []Line{{3, 1}},
			loc:   location("Asia/Kathmandu", ""),
			now:   "2026-12-05T06:16:00Z", // 12:01 local → ready 12:04 → 12:05; slot 12:15 local = 06:30Z
			want:  want{3, 0, "2026-12-05T06:20:00Z", "2026-12-05T06:30:00Z", true, "", "", "2026-12-05T06:30:00Z"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Calculate(tt.lines, tt.settings, tt.loc, mustUTC(t, tt.now))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			w := tt.want
			if got.EstimatedPrepMinutes != w.prep {
				t.Errorf("prep = %d, want %d", got.EstimatedPrepMinutes, w.prep)
			}
			if got.BusyBufferMinutes != w.buffer {
				t.Errorf("buffer = %d, want %d", got.BusyBufferMinutes, w.buffer)
			}
			if !got.EstimatedReadyAt.Equal(mustUTC(t, w.ready)) || !got.RangeLowAt.Equal(got.EstimatedReadyAt) {
				t.Errorf("ready = %s (low %s), want %s", got.EstimatedReadyAt.UTC().Format(time.RFC3339), got.RangeLowAt.UTC().Format(time.RFC3339), w.ready)
			}
			if !got.RangeHighAt.Equal(mustUTC(t, w.high)) {
				t.Errorf("high = %s, want %s", got.RangeHighAt.UTC().Format(time.RFC3339), w.high)
			}
			if got.StandardAvailable != w.available || got.UnavailableReason != w.reason {
				t.Errorf("available/reason = %v/%q, want %v/%q", got.StandardAvailable, got.UnavailableReason, w.available, w.reason)
			}
			if fmtPtr(got.PickupPausedUntil) != orNil(w.paused) {
				t.Errorf("paused = %s, want %s", fmtPtr(got.PickupPausedUntil), orNil(w.paused))
			}
			if fmtPtr(got.EarliestScheduledSlot) != orNil(w.earliest) {
				t.Errorf("earliest = %s, want %s", fmtPtr(got.EarliestScheduledSlot), orNil(w.earliest))
			}
		})
	}
}

func orNil(s string) string {
	if s == "" {
		return "<nil>"
	}
	return s
}

// =============================================================================
// DST
// =============================================================================

// US DST ends 2026-11-01 at 02:00 local (clocks go back to 01:00).
// A shop open 00:00–23:00 local. At 00:50 PDT (07:50Z) with 30 min prep the
// ready time is 01:20 PDT (08:20Z); slots are on the local 15-minute grid.
func TestCalculate_DSTFallBack(t *testing.T) {
	loc := location("America/Los_Angeles", everyDay(db.TimeRange{Open: "00:00", Close: "23:00"}))
	got, err := Calculate([]Line{{30, 1}}, db.PickupSettings{}, loc, mustUTC(t, "2026-11-01T07:50:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "2026-11-01T08:20:00Z"; got.EstimatedReadyAt.UTC().Format(time.RFC3339) != want {
		t.Errorf("ready = %s, want %s", got.EstimatedReadyAt.UTC().Format(time.RFC3339), want)
	}
	if want := "2026-11-01T08:30:00Z"; fmtPtr(got.EarliestScheduledSlot) != want {
		t.Errorf("earliest = %s, want %s", fmtPtr(got.EarliestScheduledSlot), want)
	}
	if !got.StandardAvailable {
		t.Errorf("expected available, got %q", got.UnavailableReason)
	}
}

// US DST starts 2026-03-08 at 02:00 local (clocks jump to 03:00). Closed now
// (Saturday 23:30 PST); Sunday opens 07:00 PDT = 14:00Z (not 15:00Z).
func TestCalculate_DSTSpringForwardAcrossMidnight(t *testing.T) {
	loc := location("America/Los_Angeles", everyDay(db.TimeRange{Open: "07:00", Close: "17:00"}))
	got, err := Calculate([]Line{{12, 1}}, db.PickupSettings{}, loc, mustUTC(t, "2026-03-08T07:30:00Z")) // Sat 23:30 PST
	if err != nil {
		t.Fatal(err)
	}
	if got.UnavailableReason != ReasonClosed {
		t.Errorf("reason = %q, want closed", got.UnavailableReason)
	}
	// 07:00 PDT + 12 = 07:12 → 07:15 PDT = 14:15Z
	if want := "2026-03-08T14:15:00Z"; fmtPtr(got.EarliestScheduledSlot) != want {
		t.Errorf("earliest = %s, want %s", fmtPtr(got.EarliestScheduledSlot), want)
	}
}

// =============================================================================
// Scheduled-time validation
// =============================================================================

func TestValidateScheduledTime(t *testing.T) {
	now := mustUTC(t, "2026-12-05T20:21:00Z") // 12:21 PST
	loc := laShop()
	est, err := Calculate(workedCart, db.PickupSettings{}, loc, now) // earliest 20:45Z
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		at   string
		want string
	}{
		{"valid: the earliest slot", "2026-12-05T20:45:00Z", ""},
		{"valid: with an offset", "2026-12-05T13:00:00-08:00", ""},
		{"valid: tomorrow morning", "2026-12-06T15:30:00Z", ""},
		{"9 minutes past now+7d", "2026-12-12T20:30:00Z", ReasonTooFarAhead},
		{"off grid", "2026-12-05T20:50:00Z", ReasonNotOnSlotBoundary},
		{"seconds set", "2026-12-05T21:00:30Z", ReasonNotOnSlotBoundary},
		{"too early", "2026-12-05T20:30:00Z", ReasonBeforeEarliestSlot},
		{"in the past", "2026-12-04T20:30:00Z", ReasonBeforeEarliestSlot},
		{"outside hours (after close)", "2026-12-06T01:15:00Z", ReasonOutsideOpeningHours}, // 17:15 local
		{"at close is outside (half-open)", "2026-12-06T01:00:00Z", ReasonOutsideOpeningHours},
		{"more than 7 days out", "2026-12-12T21:00:00Z", ReasonTooFarAhead},
		{"8 days out and outside hours → hours first", "2026-12-13T05:00:00Z", ReasonOutsideOpeningHours},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := tt.want
			if got := ValidateScheduledTime(mustUTC(t, tt.at), est, loc, now); got != want {
				t.Errorf("ValidateScheduledTime(%s) = %q, want %q", tt.at, got, want)
			}
		})
	}
}

func TestValidateScheduledTime_SevenDayBoundaryInclusive(t *testing.T) {
	now := mustUTC(t, "2026-12-05T20:15:00Z") // on the grid
	loc := laShop()
	est, _ := Calculate([]Line{{3, 1}}, db.PickupSettings{}, loc, now)
	if got := ValidateScheduledTime(now.Add(7*24*time.Hour), est, loc, now); got != "" {
		t.Errorf("exactly now+7d should be valid, got %q", got)
	}
}

func TestValidateScheduledTime_NoEarliestSlot(t *testing.T) {
	now := mustUTC(t, "2026-12-05T20:00:00Z")
	loc := laShop()
	settings := db.PickupSettings{PickupPausedUntil: ptrTime(now.Add(10 * 24 * time.Hour))}
	est, _ := Calculate([]Line{{3, 1}}, settings, loc, now)
	if est.EarliestScheduledSlot != nil {
		t.Fatalf("expected no earliest slot, got %s", fmtPtr(est.EarliestScheduledSlot))
	}
	// Inside hours and within 7 days, but during the long pause.
	if got := ValidateScheduledTime(mustUTC(t, "2026-12-06T18:00:00Z"), est, loc, now); got != ReasonBeforeEarliestSlot {
		t.Errorf("got %q, want before_earliest_slot", got)
	}
}

// =============================================================================
// Slots
// =============================================================================

func TestSlotsForDate(t *testing.T) {
	now := mustUTC(t, "2026-12-05T20:21:00Z") // 12:21 PST, earliest 12:45
	loc := laShop()
	est, _ := Calculate(workedCart, db.PickupSettings{}, loc, now)

	t.Run("today starts at the earliest slot and ends before close", func(t *testing.T) {
		slots := SlotsForDate(2026, time.December, 5, est, loc, now)
		// 12:45 .. 16:45 inclusive = 17 slots
		if len(slots) != 17 {
			t.Fatalf("got %d slots, want 17: %v", len(slots), slots)
		}
		if slots[0].Format(time.RFC3339) != "2026-12-05T20:45:00Z" {
			t.Errorf("first = %s", slots[0].Format(time.RFC3339))
		}
		if last := slots[len(slots)-1].Format(time.RFC3339); last != "2026-12-06T00:45:00Z" {
			t.Errorf("last = %s (overnight UTC date expected)", last)
		}
	})

	t.Run("tomorrow is a full day 07:00–16:45", func(t *testing.T) {
		slots := SlotsForDate(2026, time.December, 6, est, loc, now)
		if len(slots) != 40 {
			t.Fatalf("got %d slots, want 40", len(slots))
		}
		if slots[0].Format(time.RFC3339) != "2026-12-06T15:00:00Z" {
			t.Errorf("first = %s", slots[0].Format(time.RFC3339))
		}
	})

	t.Run("past day and beyond 7 days are empty", func(t *testing.T) {
		if s := SlotsForDate(2026, time.December, 4, est, loc, now); len(s) != 0 {
			t.Errorf("past day: %v", s)
		}
		if s := SlotsForDate(2026, time.December, 13, est, loc, now); len(s) != 0 {
			t.Errorf("day 8: %v", s)
		}
	})

	t.Run("every listed slot validates", func(t *testing.T) {
		for d := 5; d <= 12; d++ {
			for _, s := range SlotsForDate(2026, time.December, d, est, loc, now) {
				if r := ValidateScheduledTime(s, est, loc, now); r != "" {
					t.Errorf("slot %s rejected: %s", s.Format(time.RFC3339), r)
				}
			}
		}
	})
}

func TestCeilTo(t *testing.T) {
	tz := time.UTC
	tests := []struct {
		in, want string
		step     int
	}{
		{"2026-12-05T12:40:00Z", "2026-12-05T12:40:00Z", 5},
		{"2026-12-05T12:40:01Z", "2026-12-05T12:45:00Z", 5},
		{"2026-12-05T12:41:00Z", "2026-12-05T12:45:00Z", 5},
		{"2026-12-05T12:45:00Z", "2026-12-05T12:45:00Z", 15},
		{"2026-12-05T12:46:00Z", "2026-12-05T13:00:00Z", 15},
		{"2026-12-05T23:59:30Z", "2026-12-06T00:00:00Z", 15},
	}
	for _, tt := range tests {
		if got := ceilTo(mustUTC(t, tt.in), tz, tt.step).Format(time.RFC3339); got != tt.want {
			t.Errorf("ceilTo(%s, %d) = %s, want %s", tt.in, tt.step, got, tt.want)
		}
	}
}
