package handlers

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/pantheon/artemis/db"
	"github.com/pantheon/artemis/pickup"
)

// =============================================================================
// Pickup endpoints (MO-010, contracts/pickup.yaml)
// =============================================================================
//
//   GET /api/location/{locationId}/pickup-settings   busy mode / pause state
//   PUT /api/location/{locationId}/pickup-settings   full replace
//   GET /api/cart/{cartId}/pickup-estimate?locationId=
//   GET /api/location/{locationId}/pickup-slots?date=&cartId=
//
// The handlers only load data and format responses. All the time math lives
// in the pure `pickup` package so it can be unit-tested with fixed clocks.

// PickupHandler serves the pickup endpoints.
type PickupHandler struct {
	DB *sql.DB
	// Now returns the current time. Defaults to time.Now; tests override it
	// so estimates are deterministic.
	Now func() time.Time
}

// NewPickupHandler creates a PickupHandler using the real clock.
func NewPickupHandler(database *sql.DB) *PickupHandler {
	return &PickupHandler{DB: database, Now: time.Now}
}

// Error codes used by the pickup endpoints and POST /orders.
// codeCartEmpty ("CART_EMPTY") is shared with the checkout quote endpoint and
// declared in checkout_quote.go.
const (
	codePickupUnavailable = "PICKUP_UNAVAILABLE"
	codeInvalidPickupTime = "INVALID_PICKUP_TIME"
)

// writeErrorCode writes {"error": message, "code": code}.
func writeErrorCode(w http.ResponseWriter, status int, message, code string) {
	writeJSON(w, status, map[string]string{"error": message, "code": code})
}

// formatUTC renders a timestamp in the contract's UTC format.
func formatUTC(t time.Time) string {
	return t.UTC().Format(isoTimestampLayout)
}

// formatUTCPtr renders an optional timestamp (nil → JSON null).
func formatUTCPtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := formatUTC(*t)
	return &s
}

// =============================================================================
// Pickup settings
// =============================================================================

// HandleGetPickupSettings returns a location's pickup settings.
// GET /api/location/{locationId}/pickup-settings
func (h *PickupHandler) HandleGetPickupSettings(w http.ResponseWriter, r *http.Request) {
	locationID := r.PathValue("locationId")
	settings, err := db.GetPickupSettings(h.DB, locationID)
	if err != nil {
		h.writeLocationError(w, locationID, err)
		return
	}
	resp, err := h.withAutoAccept(settings)
	if err != nil {
		h.writeLocationError(w, locationID, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// pickupSettingsWithAutoAccept is the pickup-settings response plus the
// MO-028 autoAcceptOrders field (contracts/store-info.yaml
// PickupSettingsAutoAccept). Embedding flattens the MO-010 fields into the
// same JSON object, so the shape is the pickup.yaml one plus one key.
type pickupSettingsWithAutoAccept struct {
	db.PickupSettingsResponse
	AutoAcceptOrders bool `json:"autoAcceptOrders"`
}

// withAutoAccept builds the response, reading locations.auto_accept_orders.
func (h *PickupHandler) withAutoAccept(settings *db.PickupSettings) (pickupSettingsWithAutoAccept, error) {
	on, err := loadAutoAccept(h.DB, settings.LocationID)
	if err != nil {
		return pickupSettingsWithAutoAccept{}, err
	}
	return pickupSettingsWithAutoAccept{PickupSettingsResponse: settings.Response(h.Now()), AutoAcceptOrders: on}, nil
}

// HandleUpdatePickupSettings replaces a location's pickup settings.
// PUT /api/location/{locationId}/pickup-settings
//
// All three fields are required (send null for pickupPausedUntil to resume).
// busyBufferMinutes must be 0–60 in steps of 5. A past pickupPausedUntil is
// accepted and simply means "not paused".
func (h *PickupHandler) HandleUpdatePickupSettings(w http.ResponseWriter, r *http.Request) {
	locationID := r.PathValue("locationId")

	// Decode into raw fields first so we can tell "missing" apart from
	// "explicit null" — the contract requires all three keys.
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	for _, field := range []string{"busyModeEnabled", "busyBufferMinutes", "pickupPausedUntil"} {
		if _, ok := raw[field]; !ok {
			writeError(w, http.StatusBadRequest, field+" is required")
			return
		}
	}

	var busy bool
	if err := json.Unmarshal(raw["busyModeEnabled"], &busy); err != nil || isJSONNull(raw["busyModeEnabled"]) {
		writeError(w, http.StatusBadRequest, "busyModeEnabled must be a boolean")
		return
	}

	// Decoding into an int rejects fractions (e.g. 12.5) and strings.
	var buffer int
	if err := json.Unmarshal(raw["busyBufferMinutes"], &buffer); err != nil || isJSONNull(raw["busyBufferMinutes"]) ||
		buffer < 0 || buffer > 60 || buffer%5 != 0 {
		writeError(w, http.StatusBadRequest, "busyBufferMinutes must be between 0 and 60 in steps of 5")
		return
	}

	var pausedUntil *time.Time
	if !isJSONNull(raw["pickupPausedUntil"]) {
		var s string
		if err := json.Unmarshal(raw["pickupPausedUntil"], &s); err != nil {
			writeError(w, http.StatusBadRequest, "pickupPausedUntil must be an RFC 3339 timestamp or null")
			return
		}
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			writeError(w, http.StatusBadRequest, "pickupPausedUntil must be an RFC 3339 timestamp or null")
			return
		}
		pausedUntil = &t
	}

	// autoAcceptOrders (MO-028) is optional: omitted keeps the stored value,
	// so older clients that only know the three MO-010 fields can't turn
	// auto-accept off by accident. Present must be a real boolean (not null).
	var autoAccept *bool
	if rawAuto, ok := raw["autoAcceptOrders"]; ok {
		var v bool
		if err := json.Unmarshal(rawAuto, &v); err != nil || isJSONNull(rawAuto) {
			writeError(w, http.StatusBadRequest, "autoAcceptOrders must be a boolean")
			return
		}
		autoAccept = &v
	}

	updated, err := db.UpdatePickupSettings(h.DB, db.PickupSettings{
		LocationID:        locationID,
		BusyModeEnabled:   busy,
		BusyBufferMinutes: buffer,
		PickupPausedUntil: pausedUntil,
	})
	if err != nil {
		h.writeLocationError(w, locationID, err)
		return
	}
	// Separate write from UpdatePickupSettings (that helper only knows the
	// MO-010 columns). The location was just found above, so this only
	// fails on a DB error.
	if autoAccept != nil {
		if err := saveAutoAccept(h.DB, locationID, *autoAccept); err != nil {
			h.writeLocationError(w, locationID, err)
			return
		}
	}
	resp, err := h.withAutoAccept(updated)
	if err != nil {
		h.writeLocationError(w, locationID, err)
		return
	}
	log.Printf("⏱️ Pickup settings updated for location %s (busy=%v buffer=%d paused=%v autoAccept=%v)",
		locationID, updated.BusyModeEnabled, updated.BusyBufferMinutes, updated.IsPaused(h.Now()), resp.AutoAcceptOrders)
	writeJSON(w, http.StatusOK, resp)
}

// isJSONNull reports whether a raw JSON value is the literal null.
func isJSONNull(v json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(v), []byte("null"))
}

// writeLocationError maps a location lookup error to 404 / 500.
func (h *PickupHandler) writeLocationError(w http.ResponseWriter, locationID string, err error) {
	if isNotFound(err) {
		writeError(w, http.StatusNotFound, "Location not found")
		return
	}
	log.Printf("❌ Pickup settings error for location %s: %v", locationID, err)
	writeError(w, http.StatusInternalServerError, "Failed to load pickup settings")
}

// =============================================================================
// Pickup estimate
// =============================================================================

// pickupEstimateResponse is the PickupEstimate schema. Every key is always
// present; nullable ones serialize as null.
type pickupEstimateResponse struct {
	EstimatedPrepMinutes  int     `json:"estimatedPrepMinutes"`
	BusyBufferMinutes     int     `json:"busyBufferMinutes"`
	EstimatedReadyAt      string  `json:"estimatedReadyAt"`
	RangeLowAt            string  `json:"rangeLowAt"`
	RangeHighAt           string  `json:"rangeHighAt"`
	StandardAvailable     bool    `json:"standardAvailable"`
	UnavailableReason     *string `json:"unavailableReason"`
	PickupPausedUntil     *string `json:"pickupPausedUntil"`
	EarliestScheduledSlot *string `json:"earliestScheduledSlot"`
}

func newPickupEstimateResponse(est pickup.Estimate) pickupEstimateResponse {
	var reason *string
	if est.UnavailableReason != "" {
		r := est.UnavailableReason
		reason = &r
	}
	return pickupEstimateResponse{
		EstimatedPrepMinutes:  est.EstimatedPrepMinutes,
		BusyBufferMinutes:     est.BusyBufferMinutes,
		EstimatedReadyAt:      formatUTC(est.EstimatedReadyAt),
		RangeLowAt:            formatUTC(est.RangeLowAt),
		RangeHighAt:           formatUTC(est.RangeHighAt),
		StandardAvailable:     est.StandardAvailable,
		UnavailableReason:     reason,
		PickupPausedUntil:     formatUTCPtr(est.PickupPausedUntil),
		EarliestScheduledSlot: formatUTCPtr(est.EarliestScheduledSlot),
	}
}

// HandleGetPickupEstimate estimates pickup for a cart at a location.
// GET /api/cart/{cartId}/pickup-estimate?locationId=
func (h *PickupHandler) HandleGetPickupEstimate(w http.ResponseWriter, r *http.Request) {
	cartID := r.PathValue("cartId")
	locationID := r.URL.Query().Get("locationId")
	if locationID == "" {
		writeError(w, http.StatusBadRequest, "locationId is required")
		return
	}

	cart, err := NewCartHandler(h.DB).getCartByID(cartID)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "Cart not found")
			return
		}
		log.Printf("❌ Pickup estimate: failed to load cart %s: %v", cartID, err)
		writeError(w, http.StatusInternalServerError, "Failed to load cart")
		return
	}

	location, settings, ok := h.loadLocation(w, locationID)
	if !ok {
		return
	}
	// The location must belong to the cart's business (contract: 404).
	if location.BusinessID != cart.BusinessID {
		writeError(w, http.StatusNotFound, "Location not found")
		return
	}

	est, err := estimateForCart(h.DB, cartID, *settings, location, h.Now())
	if errors.Is(err, pickup.ErrNoLines) {
		writeErrorCode(w, http.StatusBadRequest, "Cart has no available items", codeCartEmpty)
		return
	}
	if err != nil {
		log.Printf("❌ Pickup estimate failed for cart %s: %v", cartID, err)
		writeError(w, http.StatusInternalServerError, "Failed to compute pickup estimate")
		return
	}
	writeJSON(w, http.StatusOK, newPickupEstimateResponse(est))
}

// loadLocation loads a location and its pickup settings, writing a 404/500
// and returning ok=false on failure.
func (h *PickupHandler) loadLocation(w http.ResponseWriter, locationID string) (*db.Location, *db.PickupSettings, bool) {
	location, err := db.GetLocation(h.DB, locationID)
	if err != nil {
		h.writeLocationError(w, locationID, err)
		return nil, nil, false
	}
	settings, err := db.GetPickupSettings(h.DB, locationID)
	if err != nil {
		h.writeLocationError(w, locationID, err)
		return nil, nil, false
	}
	return location, settings, true
}

// cartPickupLines returns the counted lines for the estimate: only lines with
// isAvailable == true (the same lines that count toward the subtotal), each
// with its item's prep time.
func cartPickupLines(database *sql.DB, cartID string) ([]pickup.Line, error) {
	lines, err := NewCartHandler(database).getLineItemsByCartID(cartID)
	if err != nil {
		return nil, err
	}

	// One query for every item's prep time in this cart.
	rows, err := database.Query(`
		SELECT DISTINCT i.id, i.prep_time_minutes
		FROM cart_line_items li JOIN items i ON i.id = li.item_id
		WHERE li.cart_id = ?`, cartID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	prep := map[string]int{}
	for rows.Next() {
		var id string
		var minutes int
		if err := rows.Scan(&id, &minutes); err != nil {
			return nil, err
		}
		prep[id] = minutes
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := []pickup.Line{}
	for _, li := range lines {
		if !li.IsAvailable {
			continue
		}
		minutes, ok := prep[li.ItemID]
		if !ok {
			minutes = pickup.DefaultPrepMinutes
		}
		out = append(out, pickup.Line{PrepTimeMinutes: minutes, Quantity: li.Quantity})
	}
	return out, nil
}

// estimateForCart loads a cart's counted lines and runs the estimator.
// Shared by the estimate endpoint, pickup-slots and POST /orders so all three
// always agree. Returns pickup.ErrNoLines for a cart with no available lines.
func estimateForCart(database *sql.DB, cartID string, settings db.PickupSettings, location *db.Location, now time.Time) (pickup.Estimate, error) {
	lines, err := cartPickupLines(database, cartID)
	if err != nil {
		return pickup.Estimate{}, err
	}
	return pickup.Calculate(lines, settings, location, now)
}

// =============================================================================
// Pickup slots
// =============================================================================

type pickupSlotsResponse struct {
	LocationID  string   `json:"locationId"`
	Date        string   `json:"date"`
	Timezone    string   `json:"timezone"`
	SlotMinutes int      `json:"slotMinutes"`
	Slots       []string `json:"slots"`
}

// HandleGetPickupSlots lists valid scheduled pickup slots for one local date.
// GET /api/location/{locationId}/pickup-slots?date=YYYY-MM-DD&cartId=
//
// Without cartId, "earliest" uses a single DefaultPrepMinutes item plus the
// busy buffer. A closed / past / beyond-7-days date returns slots: [].
func (h *PickupHandler) HandleGetPickupSlots(w http.ResponseWriter, r *http.Request) {
	locationID := r.PathValue("locationId")
	location, settings, ok := h.loadLocation(w, locationID)
	if !ok {
		return
	}
	now := h.Now()
	tz := db.LocationTimezone(location)

	// Parse the local date (defaults to today in the location's timezone).
	dateStr := r.URL.Query().Get("date")
	var date time.Time
	if dateStr == "" {
		date = now.In(tz)
		dateStr = date.Format("2006-01-02")
	} else {
		d, err := time.ParseInLocation("2006-01-02", dateStr, tz)
		if err != nil {
			writeError(w, http.StatusBadRequest, "date must be YYYY-MM-DD")
			return
		}
		date = d
	}

	var est pickup.Estimate
	if cartID := r.URL.Query().Get("cartId"); cartID != "" {
		if _, err := NewCartHandler(h.DB).getCartByID(cartID); err != nil {
			if isNotFound(err) {
				writeError(w, http.StatusNotFound, "Cart not found")
				return
			}
			log.Printf("❌ Pickup slots: failed to load cart %s: %v", cartID, err)
			writeError(w, http.StatusInternalServerError, "Failed to load cart")
			return
		}
		e, err := estimateForCart(h.DB, cartID, *settings, location, now)
		if errors.Is(err, pickup.ErrNoLines) {
			writeErrorCode(w, http.StatusBadRequest, "Cart has no available items", codeCartEmpty)
			return
		}
		if err != nil {
			log.Printf("❌ Pickup slots: estimate failed for cart %s: %v", cartID, err)
			writeError(w, http.StatusInternalServerError, "Failed to compute pickup slots")
			return
		}
		est = e
	} else {
		est = pickup.DefaultEstimate(*settings, location, now)
	}

	y, m, d := date.Date()
	slots := []string{}
	for _, s := range pickup.SlotsForDate(y, m, d, est, location, now) {
		slots = append(slots, formatUTC(s))
	}
	writeJSON(w, http.StatusOK, pickupSlotsResponse{
		LocationID:  location.ID,
		Date:        dateStr,
		Timezone:    tz.String(),
		SlotMinutes: pickup.SlotMinutes,
		Slots:       slots,
	})
}
