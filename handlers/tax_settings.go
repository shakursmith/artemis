package handlers

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/pantheon/artemis/tax"
)

// TaxSettingsHandler serves GET/PUT /api/location/{id}/tax-settings
// (contracts/store-info.yaml, "Tax settings"). Tax settings have their own
// endpoint instead of living on LocationDetail so editing hours can never
// accidentally change tax.
type TaxSettingsHandler struct {
	DB *sql.DB
	// ProviderName is the configured TaxProvider ("manual" / "stripe"),
	// reported read-only as taxProvider.
	ProviderName string
}

// NewTaxSettingsHandler creates a tax settings handler.
func NewTaxSettingsHandler(database *sql.DB, providerName string) *TaxSettingsHandler {
	if providerName == "" {
		providerName = tax.ProviderManual
	}
	return &TaxSettingsHandler{DB: database, ProviderName: providerName}
}

// taxSettingsResponse is the LocationTaxSettings schema.
type taxSettingsResponse struct {
	LocationID            string   `json:"locationId"`
	TaxRatePercent        *float64 `json:"taxRatePercent"` // null = not configured
	GroceryTaxRatePercent float64  `json:"groceryTaxRatePercent"`
	TaxIncludedInPrices   bool     `json:"taxIncludedInPrices"`
	TaxProvider           string   `json:"taxProvider"`
	UpdatedAt             *string  `json:"updatedAt"`
}

// taxSettingsUpdateRequest is LocationTaxSettingsUpdateRequest. Pointers let
// us tell "omitted" from 0 / false.
type taxSettingsUpdateRequest struct {
	TaxRatePercent        *float64 `json:"taxRatePercent"`
	GroceryTaxRatePercent *float64 `json:"groceryTaxRatePercent"`
	TaxIncludedInPrices   *bool    `json:"taxIncludedInPrices"`
}

// locationTaxInfo is everything checkout needs to know about a location's tax:
// its business (for the cart/location ownership check), its address (Stripe)
// and its rates (manual). Loaded by loadLocationTaxInfo.
type locationTaxInfo struct {
	LocationID          string
	BusinessID          string
	Address             tax.Address
	Rates               tax.Rates
	TaxIncludedInPrices bool
	UpdatedAt           *time.Time
}

// loadLocationTaxInfo reads a location's tax settings and address straight
// from the locations table. Returns a notFoundError if the location doesn't exist.
func loadLocationTaxInfo(database *sql.DB, locationID string) (*locationTaxInfo, error) {
	var (
		info                                          locationTaxInfo
		rate                                          sql.NullInt64
		street, street2, city, state, postal, country sql.NullString
		updatedAt                                     sql.NullTime
	)
	err := database.QueryRow(`
		SELECT id, business_id,
		       street, street2, city, state, postal_code, country,
		       tax_rate_milli_percent, grocery_tax_rate_milli_percent,
		       tax_included_in_prices, tax_settings_updated_at
		FROM locations WHERE id = ?
	`, locationID).Scan(
		&info.LocationID, &info.BusinessID,
		&street, &street2, &city, &state, &postal, &country,
		&rate, &info.Rates.GroceryMilliPercent,
		&info.TaxIncludedInPrices, &updatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, &notFoundError{message: "location not found"}
	}
	if err != nil {
		return nil, err
	}
	if rate.Valid {
		r := int(rate.Int64)
		info.Rates.PreparedFoodMilliPercent = &r
	}
	if updatedAt.Valid {
		t := updatedAt.Time
		info.UpdatedAt = &t
	}
	info.Address = tax.Address{
		Line1: street.String, Line2: street2.String, City: city.String,
		State: state.String, PostalCode: postal.String, Country: country.String,
	}
	return &info, nil
}

// toResponse converts DB values (milli-percent) to the API shape (percent).
func (h *TaxSettingsHandler) toResponse(info *locationTaxInfo) taxSettingsResponse {
	resp := taxSettingsResponse{
		LocationID:            info.LocationID,
		GroceryTaxRatePercent: tax.MilliToPercent(info.Rates.GroceryMilliPercent),
		TaxIncludedInPrices:   info.TaxIncludedInPrices,
		TaxProvider:           h.ProviderName,
	}
	if info.Rates.PreparedFoodMilliPercent != nil {
		p := tax.MilliToPercent(*info.Rates.PreparedFoodMilliPercent)
		resp.TaxRatePercent = &p
	}
	if info.UpdatedAt != nil {
		s := info.UpdatedAt.UTC().Format(time.RFC3339)
		resp.UpdatedAt = &s
	}
	return resp
}

// HandleGetTaxSettings returns a location's tax settings.
// GET /api/location/{id}/tax-settings
func (h *TaxSettingsHandler) HandleGetTaxSettings(w http.ResponseWriter, r *http.Request) {
	info, err := loadLocationTaxInfo(h.DB, r.PathValue("id"))
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "Location not found")
			return
		}
		log.Printf("❌ Failed to load tax settings: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to load tax settings")
		return
	}
	writeJSON(w, http.StatusOK, h.toResponse(info))
}

// HandleUpdateTaxSettings replaces a location's tax settings. The new rates
// apply to quotes made afterwards; unexpired quotes keep their quoted tax.
// PUT /api/location/{id}/tax-settings
//
// Validation (400), per the contract:
//   - taxRatePercent required, 0–20, at most 3 decimals
//   - groceryTaxRatePercent optional (default 0), 0–20, at most 3 decimals
//   - taxIncludedInPrices optional; true is rejected (inclusive pricing not built)
func (h *TaxSettingsHandler) HandleUpdateTaxSettings(w http.ResponseWriter, r *http.Request) {
	locationID := r.PathValue("id")

	var req taxSettingsUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if req.TaxRatePercent == nil {
		writeError(w, http.StatusBadRequest, "taxRatePercent is required")
		return
	}
	rate, err := tax.PercentToMilli(*req.TaxRatePercent)
	if err != nil {
		writeError(w, http.StatusBadRequest, "taxRatePercent "+err.Error())
		return
	}
	grocery := 0 // omitted = 0 (PUT replaces the settings)
	if req.GroceryTaxRatePercent != nil {
		grocery, err = tax.PercentToMilli(*req.GroceryTaxRatePercent)
		if err != nil {
			writeError(w, http.StatusBadRequest, "groceryTaxRatePercent "+err.Error())
			return
		}
	}
	if req.TaxIncludedInPrices != nil && *req.TaxIncludedInPrices {
		writeError(w, http.StatusBadRequest, "taxIncludedInPrices is not supported yet")
		return
	}

	res, err := h.DB.Exec(`
		UPDATE locations
		SET tax_rate_milli_percent = ?, grocery_tax_rate_milli_percent = ?,
		    tax_included_in_prices = 0, tax_settings_updated_at = ?
		WHERE id = ?
	`, rate, grocery, time.Now().UTC(), locationID)
	if err != nil {
		log.Printf("❌ Failed to update tax settings: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to update tax settings")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeError(w, http.StatusNotFound, "Location not found")
		return
	}

	info, err := loadLocationTaxInfo(h.DB, locationID)
	if err != nil {
		log.Printf("❌ Failed to reload tax settings: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to load tax settings")
		return
	}
	log.Printf("🧾 Updated tax settings for location %s: %s%% (grocery %s%%)",
		locationID, tax.FormatPercent(rate), tax.FormatPercent(grocery))
	writeJSON(w, http.StatusOK, h.toResponse(info))
}
