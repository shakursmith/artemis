// Package pickup implements the pickup-time estimate, earliest scheduled
// slot, scheduled-time validation and slot listing defined in
// contracts/pickup.yaml (MO-009 contract, MO-010 implementation).
//
// Everything here is a PURE function of its inputs — cart lines, the
// location's pickup settings, the location's hours/timezone, and `now`.
// There is no database access and no call to time.Now(), so every rule can
// be unit-tested with fixed clocks (see estimate_test.go). Handlers load the
// data, call into this package, and format the result.
package pickup

import (
	"errors"
	"sort"
	"time"

	"github.com/pantheon/artemis/db"
)

// Tunable constants. The contract asks for these to live in ONE place.
const (
	DefaultPrepMinutes        = 15 // item prep time when none is set
	VolumeMinutesPerExtraUnit = 2  // extra minutes per unit beyond the first
	VolumeCapMinutes          = 20 // max total volume minutes
	ReadyRoundingMinutes      = 5  // estimatedReadyAt rounds up to this
	ReadyRangeWidthMinutes    = 10 // rangeHighAt = rangeLowAt + this
	SlotMinutes               = 15 // scheduled pickup slot size
	MaxScheduleAheadDays      = 7  // furthest a scheduled pickup can be
)

// Reasons a Standard (asap) order is unavailable (`unavailableReason`).
const (
	ReasonPaused      = "paused"
	ReasonClosed      = "closed"
	ReasonClosingSoon = "closing_soon"
)

// Reasons a scheduled (order-ahead) time is rejected (POST /orders 422).
const (
	ReasonNotOnSlotBoundary   = "not_on_slot_boundary"
	ReasonBeforeEarliestSlot  = "before_earliest_slot"
	ReasonOutsideOpeningHours = "outside_opening_hours"
	ReasonTooFarAhead         = "too_far_ahead"
)

// ErrNoLines is returned when there are no counted (available) lines.
// Handlers map it to 400 CART_EMPTY.
var ErrNoLines = errors.New("cart has no available items")

// Line is one counted cart line: the item's prep time and the quantity.
// Callers pass only lines with isAvailable == true.
type Line struct {
	PrepTimeMinutes int
	Quantity        int
}

// Estimate is the result of the algorithm (PickupEstimate in the contract).
// Times are absolute instants; the handler formats them as UTC.
type Estimate struct {
	EstimatedPrepMinutes  int
	BusyBufferMinutes     int // buffer actually applied (0 when busy mode is off)
	EstimatedReadyAt      time.Time
	RangeLowAt            time.Time
	RangeHighAt           time.Time
	StandardAvailable     bool
	UnavailableReason     string     // "" when StandardAvailable
	PickupPausedUntil     *time.Time // set only while currently paused
	EarliestScheduledSlot *time.Time // nil when nothing is bookable in 7 days
}

// Calculate runs the contract's pickup estimate algorithm.
//
//	base   = max(prepTimeMinutes over lines)
//	volume = min(2 × (totalQuantity − 1), 20)
//	prep   = base + volume
//	buffer = busyModeEnabled ? busyBufferMinutes : 0
//	ready  = ceil5(now + prep + buffer)
//	range  = [ready, ready + 10 min]
//
// then standard availability (paused > closed > closing_soon) and the
// earliest scheduled slot.
func Calculate(lines []Line, settings db.PickupSettings, location *db.Location, now time.Time) (Estimate, error) {
	prep, err := PrepMinutes(lines)
	if err != nil {
		return Estimate{}, err
	}
	return calculateWithPrep(prep, settings, location, now), nil
}

// PrepMinutes computes `prep` = base + volume for a set of counted lines.
func PrepMinutes(lines []Line) (int, error) {
	base, totalQty := 0, 0
	for _, l := range lines {
		if l.Quantity <= 0 {
			continue // defensive: a zero-quantity line contributes nothing
		}
		p := l.PrepTimeMinutes
		if p <= 0 {
			p = DefaultPrepMinutes // defensive: unset prep time
		}
		if p > base {
			base = p // the longest item drives the order
		}
		totalQty += l.Quantity
	}
	if totalQty == 0 {
		return 0, ErrNoLines
	}
	volume := VolumeMinutesPerExtraUnit * (totalQty - 1)
	if volume > VolumeCapMinutes {
		volume = VolumeCapMinutes
	}
	return base + volume, nil
}

// DefaultEstimate is used by pickup-slots when no cart is given: a single
// item at DefaultPrepMinutes plus the busy buffer.
func DefaultEstimate(settings db.PickupSettings, location *db.Location, now time.Time) Estimate {
	return calculateWithPrep(DefaultPrepMinutes, settings, location, now)
}

func calculateWithPrep(prep int, settings db.PickupSettings, location *db.Location, now time.Time) Estimate {
	tz := db.LocationTimezone(location)
	sched := newSchedule(location, tz, now)

	buffer := 0
	if settings.BusyModeEnabled {
		buffer = settings.BusyBufferMinutes
	}
	ready := ceilTo(now.Add(minutes(prep+buffer)), tz, ReadyRoundingMinutes)

	est := Estimate{
		EstimatedPrepMinutes: prep,
		BusyBufferMinutes:    buffer,
		EstimatedReadyAt:     ready,
		RangeLowAt:           ready,
		RangeHighAt:          ready.Add(minutes(ReadyRangeWidthMinutes)),
		StandardAvailable:    true,
	}

	paused := settings.IsPaused(now)
	if paused {
		p := *settings.PickupPausedUntil
		est.PickupPausedUntil = &p
	}

	// Standard availability — first match wins.
	switch {
	case paused:
		est.StandardAvailable, est.UnavailableReason = false, ReasonPaused
	case sched.todayConfigured && sched.openNow() == nil:
		est.StandardAvailable, est.UnavailableReason = false, ReasonClosed
	case sched.todayConfigured && !ready.Before(sched.openNow().close):
		// Ready time is not strictly before the close of the range open now.
		est.StandardAvailable, est.UnavailableReason = false, ReasonClosingSoon
	}

	// Earliest scheduled slot.
	candidate := ready
	if paused && settings.PickupPausedUntil.After(candidate) {
		candidate = *settings.PickupPausedUntil
	}
	est.EarliestScheduledSlot = sched.earliestSlot(candidate, prep)
	return est
}

// ValidateScheduledTime checks an order-ahead requestedPickupTime against the
// contract rules, in order, returning the first failed reason ("" = valid):
//
//  1. on a 15-minute boundary in the location's timezone (seconds = 0)
//  2. at or after the estimate's earliestScheduledSlot
//  3. inside opening hours (special hours apply; none configured = any time)
//  4. at most 7 days from now
func ValidateScheduledTime(t time.Time, est Estimate, location *db.Location, now time.Time) string {
	tz := db.LocationTimezone(location)
	sched := newSchedule(location, tz, now)

	if !IsOnSlotBoundary(t, tz) {
		return ReasonNotOnSlotBoundary
	}
	if est.EarliestScheduledSlot != nil && t.Before(*est.EarliestScheduledSlot) {
		return ReasonBeforeEarliestSlot
	}
	if !sched.insideHours(t) {
		return ReasonOutsideOpeningHours
	}
	if t.After(now.Add(maxAhead())) {
		return ReasonTooFarAhead
	}
	// No earliest slot means nothing in the window is bookable. Anything that
	// survived rules 3 and 4 must therefore be before the (non-existent)
	// earliest slot, i.e. too early for the kitchen.
	if est.EarliestScheduledSlot == nil {
		return ReasonBeforeEarliestSlot
	}
	return ""
}

// SlotsForDate lists every slot on the location-local calendar date `date`
// (YYYY-MM-DD, already parsed) that POST /orders would accept for an
// order-ahead order given `est`. Ascending; empty (non-nil) when none.
func SlotsForDate(year int, month time.Month, day int, est Estimate, location *db.Location, now time.Time) []time.Time {
	slots := []time.Time{}
	if est.EarliestScheduledSlot == nil {
		return slots
	}
	tz := db.LocationTimezone(location)
	sched := newSchedule(location, tz, now)

	start := time.Date(year, month, day, 0, 0, 0, 0, tz)
	end := time.Date(year, month, day+1, 0, 0, 0, 0, tz)
	limit := now.Add(maxAhead())
	// Step in absolute 15-minute increments from local midnight. Every
	// real-world UTC offset is a multiple of 15 minutes, so this stays on the
	// local slot grid even across a DST change.
	for t := start; t.Before(end); t = t.Add(minutes(SlotMinutes)) {
		if t.Before(*est.EarliestScheduledSlot) || t.After(limit) {
			continue
		}
		if IsOnSlotBoundary(t, tz) && sched.insideHours(t) {
			slots = append(slots, t.UTC())
		}
	}
	return slots
}

// IsOnSlotBoundary reports whether t falls exactly on a 15-minute mark of
// the local wall clock (seconds and sub-seconds zero).
func IsOnSlotBoundary(t time.Time, tz *time.Location) bool {
	lt := t.In(tz)
	return lt.Minute()%SlotMinutes == 0 && lt.Second() == 0 && lt.Nanosecond() == 0
}

// =============================================================================
// Rounding helpers
// =============================================================================

func minutes(n int) time.Duration { return time.Duration(n) * time.Minute }

func maxAhead() time.Duration { return time.Duration(MaxScheduleAheadDays) * 24 * time.Hour }

// ceilTo rounds t UP to the next `step`-minute mark of the local wall clock.
// Seconds count: 12:40:00 stays 12:40, 12:40:01 becomes 12:45.
//
// We truncate to the whole minute on the absolute timeline (fine because
// every timezone offset is a whole number of minutes), then add however many
// minutes are needed to reach the next local multiple of `step`.
func ceilTo(t time.Time, tz *time.Location, step int) time.Time {
	lt := t.In(tz)
	hasSeconds := lt.Second() != 0 || lt.Nanosecond() != 0
	rem := lt.Minute() % step
	base := t.Truncate(time.Minute)
	switch {
	case rem == 0 && !hasSeconds:
		return base
	case rem == 0:
		return base.Add(minutes(step))
	default:
		return base.Add(minutes(step - rem))
	}
}

// =============================================================================
// Opening-hours schedule
// =============================================================================

// openRange is one concrete open period on the absolute timeline,
// half-open: open at `open`, closed at `close`.
type openRange struct {
	open, close time.Time
	// unconstrained marks a whole local day with NO hours configured. Such a
	// day is open all day, never makes the shop "closed", and doesn't get
	// the open+prep rule (the kitchen isn't "opening" at midnight).
	unconstrained bool
}

// schedule holds the concrete open ranges around `now`, built from the
// location's hours via db.DayHoursForDate (the same special-hours-then-
// weekday resolution IsOpenNow uses).
type schedule struct {
	now             time.Time
	ranges          []openRange // sorted by open
	todayConfigured bool        // today's local date has hours configured
}

func newSchedule(location *db.Location, tz *time.Location, now time.Time) schedule {
	local := now.In(tz)
	y, m, d := local.Date()
	_, todayConfigured := db.DayHoursForDate(location, time.Date(y, m, d, 12, 0, 0, 0, tz))

	// Yesterday (its overnight range may still be open) through the end of
	// the 7-day window plus one day for an overnight range that ends after it.
	var ranges []openRange
	for offset := -1; offset <= MaxScheduleAheadDays+1; offset++ {
		ranges = append(ranges, rangesForDate(location, tz, y, m, d+offset)...)
	}
	sort.SliceStable(ranges, func(i, j int) bool { return ranges[i].open.Before(ranges[j].open) })
	return schedule{now: now, ranges: ranges, todayConfigured: todayConfigured}
}

// rangesForDate builds the open ranges for one local calendar date.
// time.Date normalises day overflow (e.g. Dec 32 → Jan 1).
func rangesForDate(location *db.Location, tz *time.Location, y int, m time.Month, d int) []openRange {
	// Noon is safely inside the date regardless of DST transitions.
	noon := time.Date(y, m, d, 12, 0, 0, 0, tz)
	hours, configured := db.DayHoursForDate(location, noon)
	if !configured {
		return []openRange{{
			open:          time.Date(y, m, d, 0, 0, 0, 0, tz),
			close:         time.Date(y, m, d+1, 0, 0, 0, 0, tz),
			unconstrained: true,
		}}
	}
	if hours == nil {
		return nil // closed all day
	}
	var out []openRange
	for _, tr := range hours.Ranges {
		openMin, err1 := db.ParseClockMinutes(tr.Open)
		closeMin, err2 := db.ParseClockMinutes(tr.Close)
		if err1 != nil || err2 != nil {
			continue // skip malformed ranges rather than failing the request
		}
		open := time.Date(y, m, d, openMin/60, openMin%60, 0, 0, tz)
		closeDay := d
		if closeMin <= openMin {
			closeDay = d + 1 // close <= open runs past midnight
		}
		close := time.Date(y, m, closeDay, closeMin/60, closeMin%60, 0, 0, tz)
		out = append(out, openRange{open: open, close: close})
	}
	return out
}

// contains applies the half-open rule: open <= t < close.
func (r openRange) contains(t time.Time) bool {
	return !t.Before(r.open) && t.Before(r.close)
}

// openNow returns the configured range open at s.now (the one closing last
// if several overlap), or nil when closed. Unconstrained days are ignored —
// callers only ask when today has hours configured.
func (s schedule) openNow() *openRange {
	var best *openRange
	for i := range s.ranges {
		r := &s.ranges[i]
		if r.unconstrained || !r.contains(s.now) {
			continue
		}
		if best == nil || r.close.After(best.close) {
			best = r
		}
	}
	return best
}

// insideHours reports whether t is inside any open range (including whole
// days with no hours configured).
func (s schedule) insideHours(t time.Time) bool {
	for _, r := range s.ranges {
		if r.contains(t) {
			return true
		}
	}
	return false
}

// earliestSlot implements "Earliest scheduled slot" from the contract:
// walk the open ranges in time order (only those closing after candidate);
// for a range that hasn't opened yet the kitchen can't start before opening,
// so start >= R.open + prep (the busy buffer is not carried forward). The
// first ceil15(start) that lands inside its range wins.
func (s schedule) earliestSlot(candidate time.Time, prep int) *time.Time {
	limit := s.now.Add(maxAhead())
	for _, r := range s.ranges {
		if !r.close.After(candidate) {
			continue
		}
		start := candidate
		if r.open.After(start) {
			// Can't pick up before the range opens. (For configured ranges the
			// open+prep term below is always later; this matters for
			// unconstrained days following a closed day.)
			start = r.open
		}
		if r.open.After(s.now) && !r.unconstrained {
			if kitchenReady := r.open.Add(minutes(prep)); kitchenReady.After(start) {
				start = kitchenReady
			}
		}
		slot := ceilTo(start, r.open.Location(), SlotMinutes)
		if slot.After(limit) {
			return nil // nothing bookable within the window
		}
		if r.contains(slot) {
			u := slot.UTC()
			return &u
		}
		// Spilled past R.close: try the next range.
	}
	return nil
}
