package db

import (
	"encoding/json"
	"fmt"
	"time"
)

// IsOpenNow computes whether a location is currently open based on its timezone,
// regular opening hours, and special hours overrides.
//
// Algorithm:
// 1. Determine the current time in the location's timezone (defaults to server timezone if not set)
// 2. Check if there's a special hours override for today's date
// 3. If special hours exist for today, use those hours; otherwise use regular opening hours
// 4. Check if the current time falls within any of the day's time ranges
//
// Returns true if the location is open now, false otherwise.
// Returns false if opening hours are not configured or if there's an error parsing the data.
func IsOpenNow(location *Location) bool {
	// Current time in the location's timezone (UTC fallback)
	now := time.Now().In(LocationTimezone(location))
	currentTime := now.Format("15:04")

	// Special hours for today win over the weekday's regular hours
	dayHours, _ := DayHoursForDate(location, now)

	// If no hours configured or closed all day (nil or empty ranges), return false
	if dayHours == nil || len(dayHours.Ranges) == 0 {
		return false
	}

	// Check if current time falls within any of the day's time ranges
	for _, timeRange := range dayHours.Ranges {
		if isTimeInRange(currentTime, timeRange.Open, timeRange.Close) {
			return true
		}
	}

	return false
}

// LocationTimezone returns the location's IANA timezone, falling back to UTC
// when it is unset or invalid. Shared by IsOpenNow and the pickup estimator
// (MO-010) so both agree on what "local time" means.
func LocationTimezone(location *Location) *time.Location {
	if location == nil || location.Timezone == nil || *location.Timezone == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(*location.Timezone)
	if err != nil {
		return time.UTC
	}
	return loc
}

// DayHoursForDate resolves the hours that apply to the calendar date of
// `localDate` (which should already be in the location's timezone):
// that date's specialHours entry if one exists, otherwise the weekday's
// regular openingHours.
//
// configured is false only when there are no regular opening hours AND no
// special entry for the date — i.e. the owner never set hours. Callers that
// follow contracts/pickup.yaml treat that as "no hours constraint at all".
// A nil/empty DayHours with configured=true means "closed all day".
func DayHoursForDate(location *Location, localDate time.Time) (hours *DayHours, configured bool) {
	date := localDate.Format("2006-01-02")

	// Special hours override for this date
	if location.SpecialHours != nil && *location.SpecialHours != "" {
		var specialHours []SpecialHours
		if err := json.Unmarshal([]byte(*location.SpecialHours), &specialHours); err == nil {
			for _, sh := range specialHours {
				if sh.Date == date {
					return sh.Hours, true
				}
			}
		}
	}

	// No regular hours at all → unconfigured
	if location.OpeningHours == nil || *location.OpeningHours == "" {
		return nil, false
	}

	// Regular hours are set; an unparseable blob counts as closed (same as
	// IsOpenNow has always done).
	var openingHours OpeningHours
	if err := json.Unmarshal([]byte(*location.OpeningHours), &openingHours); err != nil {
		return nil, true
	}
	switch localDate.Weekday() {
	case time.Monday:
		return openingHours.Monday, true
	case time.Tuesday:
		return openingHours.Tuesday, true
	case time.Wednesday:
		return openingHours.Wednesday, true
	case time.Thursday:
		return openingHours.Thursday, true
	case time.Friday:
		return openingHours.Friday, true
	case time.Saturday:
		return openingHours.Saturday, true
	default:
		return openingHours.Sunday, true
	}
}

// ParseClockMinutes converts "HH:MM" into minutes since midnight
// (exported wrapper around parseTimeToMinutes for the pickup package).
func ParseClockMinutes(clock string) (int, error) {
	return parseTimeToMinutes(clock)
}

// isTimeInRange checks if the given time falls within the open-close range.
// All times are in HH:MM format (24-hour).
// Handles ranges that span midnight (e.g., 22:00 to 02:00).
func isTimeInRange(current, open, close string) bool {
	// Parse times as HH:MM
	currentMinutes, err := parseTimeToMinutes(current)
	if err != nil {
		return false
	}
	openMinutes, err := parseTimeToMinutes(open)
	if err != nil {
		return false
	}
	closeMinutes, err := parseTimeToMinutes(close)
	if err != nil {
		return false
	}

	// Handle normal range (open < close)
	if openMinutes < closeMinutes {
		return currentMinutes >= openMinutes && currentMinutes < closeMinutes
	}

	// Handle overnight range (close < open, spans midnight)
	// Example: 22:00 to 02:00 means open from 22:00-23:59 OR 00:00-02:00
	return currentMinutes >= openMinutes || currentMinutes < closeMinutes
}

// parseTimeToMinutes converts a time string in HH:MM format to minutes since midnight.
// Example: "09:30" -> 570 (9*60 + 30)
func parseTimeToMinutes(timeStr string) (int, error) {
	var hours, minutes int
	_, err := fmt.Sscanf(timeStr, "%d:%d", &hours, &minutes)
	if err != nil {
		return 0, err
	}
	if hours < 0 || hours > 23 || minutes < 0 || minutes > 59 {
		return 0, fmt.Errorf("invalid time: %s", timeStr)
	}
	return hours*60 + minutes, nil
}
