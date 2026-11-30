package handlers

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"

	"github.com/pantheon/artemis/db"
)

// BusinessHandler holds the database connection and provides HTTP handlers
// for business CRUD operations. Use NewBusinessHandler to create one.
type BusinessHandler struct {
	DB *sql.DB
}

// NewBusinessHandler creates a new BusinessHandler with the given database connection.
func NewBusinessHandler(database *sql.DB) *BusinessHandler {
	return &BusinessHandler{DB: database}
}

// =============================================================================
// Request / Response Types
// =============================================================================

// createBusinessRequest is the JSON body for POST /api/business
type createBusinessRequest struct {
	Name        string  `json:"name"`
	OwnerName   *string `json:"ownerName,omitempty"`
	Description *string `json:"description,omitempty"` // Short business description (max 200 chars)
}

// businessDetailResponse is the enriched business response that includes
// associated locations. Used by GET /api/business/{id}.
type businessDetailResponse struct {
	ID             string        `json:"id"`
	Name           string        `json:"name"`
	OwnerName      *string       `json:"ownerName,omitempty"`
	Description    *string       `json:"description,omitempty"`
	WelcomeMessage *string       `json:"welcomeMessage,omitempty"`
	Website        *string       `json:"website,omitempty"`
	Phone          *string       `json:"phone,omitempty"`
	LogoURL        *string       `json:"logoUrl,omitempty"`
	AccentColor    *string       `json:"accentColor,omitempty"`
	HeroImageURL   *string       `json:"heroImageUrl,omitempty"`
	FeaturesJSON   *string       `json:"featuresJson,omitempty"` // JSON object of feature flags (e.g. {"menuEnabled":true,...})
	FeaturedItemID *string       `json:"featuredItemId,omitempty"` // item promoted in the welcome message
	Locations      []db.Location `json:"locations"`
	CreatedAt      string        `json:"createdAt"`
	UpdatedAt      string        `json:"updatedAt"`
}

// updateBusinessRequest is the JSON body for PUT /api/business/{id}
type updateBusinessRequest struct {
	Name           string  `json:"name"`
	OwnerName      *string `json:"ownerName,omitempty"`
	Description    *string `json:"description,omitempty"`    // Short business description (max 200 chars)
	WelcomeMessage *string `json:"welcomeMessage,omitempty"`
	Website        *string `json:"website,omitempty"`
	Phone          *string `json:"phone,omitempty"`
	LogoURL        *string `json:"logoUrl,omitempty"`
	AccentColor    *string `json:"accentColor,omitempty"`
	HeroImageURL   *string `json:"heroImageUrl,omitempty"`
	FeaturesJSON   *string `json:"featuresJson,omitempty"` // JSON object of feature flags (e.g. {"menuEnabled":true,...})
}

// =============================================================================
// Handlers
// =============================================================================

// HandleCreateBusiness creates a new business.
// POST /api/business
// Request body: {"name": "Yummy Cafe", "ownerName": "Alice"}
// Response (201): full business object
func (h *BusinessHandler) HandleCreateBusiness(w http.ResponseWriter, r *http.Request) {
	// Parse request body
	var req createBusinessRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		log.Printf("❌ Business create: invalid request body: %v", err)
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	// Validate required fields
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "Name is required")
		return
	}

	// Validate description length if provided (max 200 characters)
	if req.Description != nil && len(*req.Description) > 200 {
		writeError(w, http.StatusBadRequest, "Description must be 200 characters or less")
		return
	}

	// Create the business in the database
	business, err := db.CreateBusiness(h.DB, req.Name, req.OwnerName)
	if err != nil {
		log.Printf("❌ Business create failed: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to create business")
		return
	}

	// If a description was provided, persist it via an update since CreateBusiness
	// doesn't accept all optional fields.
	if req.Description != nil {
		business, err = db.UpdateBusiness(h.DB, business.ID, business.Name, business.OwnerName, business.WelcomeMessage, business.Website, business.Phone, business.LogoURL, business.AccentColor, business.HeroImageURL, req.Description, business.FeaturesJSON)
		if err != nil {
			log.Printf("❌ Business create: failed to set description: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to create business")
			return
		}
	}

	log.Printf("🏢 Created business: %s (id: %s)", business.Name, business.ID)
	writeJSON(w, http.StatusCreated, business)
}

// HandleListBusinesses returns all businesses, each enriched with its locations.
// GET /api/businesses
// Response (200): array of business objects with locations[]
func (h *BusinessHandler) HandleListBusinesses(w http.ResponseWriter, r *http.Request) {
	// Fetch all businesses from the database
	businesses, err := db.ListBusinesses(h.DB)
	if err != nil {
		log.Printf("❌ Business list failed: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to list businesses")
		return
	}

	// Build enriched responses with locations for each business
	var results []businessDetailResponse
	for _, biz := range businesses {
		// Fetch locations for this business
		locations, err := db.ListLocationsByBusiness(h.DB, biz.ID)
		if err != nil {
			log.Printf("❌ Failed to list locations for business %s: %v", biz.ID, err)
			writeError(w, http.StatusInternalServerError, "Failed to get business locations")
			return
		}

		// Return nil slices as empty arrays in JSON
		if locations == nil {
			locations = []db.Location{}
		}

		results = append(results, businessDetailResponse{
			ID:             biz.ID,
			Name:           biz.Name,
			OwnerName:      biz.OwnerName,
			Description:    biz.Description,
			WelcomeMessage: biz.WelcomeMessage,
			Website:        biz.Website,
			Phone:          biz.Phone,
			LogoURL:        biz.LogoURL,
			AccentColor:    biz.AccentColor,
			HeroImageURL:   biz.HeroImageURL,
			FeaturesJSON:   biz.FeaturesJSON,
			Locations:      locations,
			CreatedAt:      biz.CreatedAt.Format("2006-01-02T15:04:05Z"),
			UpdatedAt:      biz.UpdatedAt.Format("2006-01-02T15:04:05Z"),
		})
	}

	// Return empty array instead of null when no businesses exist
	if results == nil {
		results = []businessDetailResponse{}
	}

	log.Printf("🏢 Listed %d businesses", len(results))
	writeJSON(w, http.StatusOK, results)
}

// HandleGetBusiness returns a single business by ID, enriched with its locations.
// GET /api/business/{id}
// Response (200): business with locations[]
func (h *BusinessHandler) HandleGetBusiness(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Business ID is required")
		return
	}

	// Fetch the business
	business, err := db.GetBusiness(h.DB, id)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "Business not found")
			return
		}
		log.Printf("❌ Business get failed: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to get business")
		return
	}

	// Fetch associated locations for the enriched response
	locations, err := db.ListLocationsByBusiness(h.DB, id)
	if err != nil {
		log.Printf("❌ Failed to list locations for business %s: %v", id, err)
		writeError(w, http.StatusInternalServerError, "Failed to get business locations")
		return
	}

	// Return nil slices as empty arrays in JSON
	if locations == nil {
		locations = []db.Location{}
	}

	// Build enriched response
	resp := businessDetailResponse{
		ID:             business.ID,
		Name:           business.Name,
		OwnerName:      business.OwnerName,
		Description:    business.Description,
		WelcomeMessage: business.WelcomeMessage,
		Website:        business.Website,
		Phone:          business.Phone,
		LogoURL:        business.LogoURL,
		AccentColor:    business.AccentColor,
		HeroImageURL:   business.HeroImageURL,
		FeaturesJSON:   business.FeaturesJSON,
		FeaturedItemID: business.FeaturedItemID,
		Locations:      locations,
		CreatedAt:      business.CreatedAt.Format("2006-01-02T15:04:05Z"),
		UpdatedAt:      business.UpdatedAt.Format("2006-01-02T15:04:05Z"),
	}

	writeJSON(w, http.StatusOK, resp)
}

// HandleUpdateBusiness updates a business's name, owner name, and branding fields.
// PUT /api/business/{id}
// Request body: {"name": "New Name", "ownerName": "New Owner", "logoUrl": "...", etc.}
// Response (200): updated business object with all fields
func (h *BusinessHandler) HandleUpdateBusiness(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Business ID is required")
		return
	}

	// Parse request body
	var req updateBusinessRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		log.Printf("❌ Business update: invalid request body: %v", err)
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	// Validate required fields
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "Name is required")
		return
	}

	// Validate accent color format if provided
	if req.AccentColor != nil && *req.AccentColor != "" {
		if !isValidHexColor(*req.AccentColor) {
			writeError(w, http.StatusBadRequest, "Accent color must be in hex format (#RRGGBB)")
			return
		}
	}

	// Validate welcome message length if provided
	if req.WelcomeMessage != nil && len(*req.WelcomeMessage) > 500 {
		writeError(w, http.StatusBadRequest, "Welcome message must be 500 characters or less")
		return
	}

	// Validate description length if provided (max 200 characters)
	if req.Description != nil && len(*req.Description) > 200 {
		writeError(w, http.StatusBadRequest, "Description must be 200 characters or less")
		return
	}

	// Update the business
	business, err := db.UpdateBusiness(h.DB, id, req.Name, req.OwnerName, req.WelcomeMessage, req.Website, req.Phone, req.LogoURL, req.AccentColor, req.HeroImageURL, req.Description, req.FeaturesJSON)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "Business not found")
			return
		}
		log.Printf("❌ Business update failed: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to update business")
		return
	}

	log.Printf("🏢 Updated business: %s (id: %s)", business.Name, business.ID)
	writeJSON(w, http.StatusOK, business)
}

// HandleDeleteBusiness deletes a business and all associated locations/rooms (cascade).
// DELETE /api/business/{id}
// Response (204): no content on success
func (h *BusinessHandler) HandleDeleteBusiness(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Business ID is required")
		return
	}

	// Delete the business
	err := db.DeleteBusiness(h.DB, id)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "Business not found")
			return
		}
		log.Printf("❌ Business delete failed: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to delete business")
		return
	}

	log.Printf("🏢 Deleted business: %s", id)
	w.WriteHeader(http.StatusNoContent)
}

// =============================================================================
// Featured Item
// =============================================================================

// featuredItemResponse is returned by both featured-item endpoints.
// Candidates is every item on the business's menus, so the owner's picker
// can be built from a single call.
type featuredItemResponse struct {
	FeaturedItemID *string           `json:"featuredItemId"`
	FeaturedItem   *db.FeaturedItem  `json:"featuredItem"`
	Candidates     []db.FeaturedItem `json:"candidates"`
}

// setFeaturedItemRequest is the JSON body for PUT /api/business/{id}/featured-item.
// itemId null (or "") clears the featured item.
type setFeaturedItemRequest struct {
	ItemID *string `json:"itemId"`
}

// writeFeaturedItemResponse loads the business's current featured item and
// candidate list and writes them as JSON.
func (h *BusinessHandler) writeFeaturedItemResponse(w http.ResponseWriter, businessID string) {
	business, err := db.GetBusiness(h.DB, businessID)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "Business not found")
			return
		}
		log.Printf("❌ Featured item: failed to load business %s: %v", businessID, err)
		writeError(w, http.StatusInternalServerError, "Failed to get featured item")
		return
	}

	candidates, err := db.ListBusinessItems(h.DB, businessID)
	if err != nil {
		log.Printf("❌ Featured item: failed to list items for %s: %v", businessID, err)
		writeError(w, http.StatusInternalServerError, "Failed to get featured item")
		return
	}

	// Report the ID only if it still resolves, so a deleted item reads as
	// "no featured item" rather than a dangling ID.
	featured := db.GetFeaturedItem(h.DB, business)
	var featuredID *string
	if featured != nil {
		featuredID = &featured.ID
	}

	writeJSON(w, http.StatusOK, featuredItemResponse{
		FeaturedItemID: featuredID,
		FeaturedItem:   featured,
		Candidates:     candidates,
	})
}

// HandleGetFeaturedItem returns the featured item and the items to pick from.
// GET /api/business/{id}/featured-item
// Response (200): {"featuredItemId": "...", "featuredItem": {...}, "candidates": [...]}
func (h *BusinessHandler) HandleGetFeaturedItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Business ID is required")
		return
	}
	h.writeFeaturedItemResponse(w, id)
}

// HandleSetFeaturedItem sets or clears the business's featured item.
// PUT /api/business/{id}/featured-item
// Request body: {"itemId": "item-uuid"} or {"itemId": null} to clear.
// Response (200): same shape as GET.
// Errors: 400 if the item isn't on this business's menus, 404 if the business doesn't exist.
func (h *BusinessHandler) HandleSetFeaturedItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Business ID is required")
		return
	}

	var req setFeaturedItemRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	// Treat "" the same as null: clear the feature.
	if req.ItemID != nil && *req.ItemID == "" {
		req.ItemID = nil
	}

	// Only items on this business's own menus can be featured.
	if req.ItemID != nil {
		if _, err := db.GetBusinessItem(h.DB, id, *req.ItemID); err != nil {
			if isNotFound(err) {
				writeError(w, http.StatusBadRequest, "Item is not on this business's menu")
				return
			}
			log.Printf("❌ Featured item: lookup failed: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to set featured item")
			return
		}
	}

	if err := db.SetBusinessFeaturedItem(h.DB, id, req.ItemID); err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "Business not found")
			return
		}
		log.Printf("❌ Featured item: update failed: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to set featured item")
		return
	}

	log.Printf("⭐ Featured item for business %s set to %v", id, derefOr(req.ItemID, "none"))
	h.writeFeaturedItemResponse(w, id)
}

// derefOr returns *s, or fallback when s is nil. Used for log lines.
func derefOr(s *string, fallback string) string {
	if s == nil {
		return fallback
	}
	return *s
}
