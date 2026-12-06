package db

import (
	"database/sql"
	"fmt"
	"time"
)

// =============================================================================
// Location pickup settings (MO-010, contracts/pickup.yaml)
// =============================================================================
//
// Busy mode, busy buffer and pause state are stored as columns on the
// locations table (see the MO-010 block in migrations.go for why). These
// helpers read and write just those three columns.

// PickupSettings is the stored state of a location's pickup controls.
type PickupSettings struct {
	LocationID        string
	BusyModeEnabled   bool
	BusyBufferMinutes int
	// PickupPausedUntil is nil when not paused. A time in the past also means
	// "not paused" — see IsPaused.
	PickupPausedUntil *time.Time
}

// IsPaused reports whether standard (asap) pickup is paused at `now`.
// Contract: pickupPausedUntil != null && pickupPausedUntil > now.
func (s PickupSettings) IsPaused(now time.Time) bool {
	return s.PickupPausedUntil != nil && s.PickupPausedUntil.After(now)
}

// PickupSettingsResponse is the JSON shape shared by
// GET/PUT /location/{id}/pickup-settings and shop-config's pickupSettings.
type PickupSettingsResponse struct {
	LocationID        string  `json:"locationId"`
	BusyModeEnabled   bool    `json:"busyModeEnabled"`
	BusyBufferMinutes int     `json:"busyBufferMinutes"`
	PickupPausedUntil *string `json:"pickupPausedUntil"` // UTC, null when never paused / resumed
	IsPaused          bool    `json:"isPaused"`
}

// Response converts stored settings into the API shape, computing isPaused
// against `now`. pickupPausedUntil is "returned as stored" (even if past).
func (s PickupSettings) Response(now time.Time) PickupSettingsResponse {
	var paused *string
	if s.PickupPausedUntil != nil {
		v := s.PickupPausedUntil.UTC().Format("2006-01-02T15:04:05Z")
		paused = &v
	}
	return PickupSettingsResponse{
		LocationID:        s.LocationID,
		BusyModeEnabled:   s.BusyModeEnabled,
		BusyBufferMinutes: s.BusyBufferMinutes,
		PickupPausedUntil: paused,
		IsPaused:          s.IsPaused(now),
	}
}

// GetPickupSettings loads a location's pickup settings. Locations that never
// saved settings return the column defaults (false / 10 / NULL).
// Returns a notFoundError (detected by handlers' isNotFound) for unknown IDs.
func GetPickupSettings(db *sql.DB, locationID string) (*PickupSettings, error) {
	s := PickupSettings{LocationID: locationID}
	var paused sql.NullTime
	err := db.QueryRow(
		`SELECT busy_mode_enabled, busy_buffer_minutes, pickup_paused_until FROM locations WHERE id = ?`,
		locationID,
	).Scan(&s.BusyModeEnabled, &s.BusyBufferMinutes, &paused)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("location not found")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get pickup settings: %w", err)
	}
	if paused.Valid {
		t := paused.Time.UTC()
		s.PickupPausedUntil = &t
	}
	return &s, nil
}

// UpdatePickupSettings fully replaces a location's pickup settings (PUT
// semantics). The caller validates ranges; the column CHECK constraints are
// a second line of defence. Times are stored in UTC.
func UpdatePickupSettings(db *sql.DB, s PickupSettings) (*PickupSettings, error) {
	var paused interface{}
	if s.PickupPausedUntil != nil {
		paused = s.PickupPausedUntil.UTC()
	}
	res, err := db.Exec(
		`UPDATE locations SET busy_mode_enabled = ?, busy_buffer_minutes = ?, pickup_paused_until = ?, updated_at = ? WHERE id = ?`,
		s.BusyModeEnabled, s.BusyBufferMinutes, paused, time.Now().UTC(), s.LocationID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to update pickup settings: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("location not found")
	}
	return GetPickupSettings(db, s.LocationID)
}
