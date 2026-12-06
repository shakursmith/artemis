package handlers

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/pantheon/artemis/db"
)

// CartHandler handles all cart-related HTTP requests.
type CartHandler struct {
	DB *sql.DB
}

// NewCartHandler creates a new cart handler instance.
func NewCartHandler(database *sql.DB) *CartHandler {
	return &CartHandler{DB: database}
}

// cartWithItemsResponse is the API response shape for a cart with nested line items.
// This matches the CartWithItems schema in the contract (contracts/cart-checkout.yaml).
//
// SubtotalMinorUnits, ItemCount and CurrencyCode are computed by the server on
// every read (see buildCartWithItemsResponse) so clients never add things up.
type cartWithItemsResponse struct {
	ID                 string             `json:"id"`
	CustomerID         string             `json:"customerId"`
	BusinessID         string             `json:"businessId"`
	CreatedAt          string             `json:"createdAt"`
	UpdatedAt          string             `json:"updatedAt"`
	LineItems          []cartLineItemResp `json:"lineItems"`
	SubtotalMinorUnits int                `json:"subtotalMinorUnits"`
	ItemCount          int                `json:"itemCount"`
	CurrencyCode       string             `json:"currencyCode"`
}

// cartLineItemResp is the API response shape for a cart line item with modifiers.
// This matches the CartLineItem schema in the contract.
//
// ItemName, UnitPriceMinorUnits, CurrencyCode, LineTotalMinorUnits and
// IsAvailable are NOT stored on the cart — they are joined from the catalog
// (items / modifiers tables) at read time, so a cart always shows the current
// menu price. Orders, by contrast, snapshot these values.
type cartLineItemResp struct {
	ID                  string                 `json:"id"`
	CartID              string                 `json:"cartId"`
	ItemID              string                 `json:"itemId"`
	Quantity            int                    `json:"quantity"`
	Modifiers           []selectedModifierResp `json:"modifiers"`
	ItemName            string                 `json:"itemName"`
	UnitPriceMinorUnits int                    `json:"unitPriceMinorUnits"`
	CurrencyCode        string                 `json:"currencyCode"`
	LineTotalMinorUnits int                    `json:"lineTotalMinorUnits"`
	IsAvailable         bool                   `json:"isAvailable"`
	CreatedAt           string                 `json:"createdAt"`
	UpdatedAt           string                 `json:"updatedAt"`

	// itemFound is false when the catalog item behind this line was deleted.
	// Internal only — used to pick the cart-currency fallback for that line.
	itemFound bool
}

// selectedModifierResp is the API response shape for a selected modifier.
// Name and PriceDeltaMinorUnits are joined from the modifiers table at read time.
type selectedModifierResp struct {
	ModifierID           string `json:"modifierId"`
	Name                 string `json:"name"`
	PriceDeltaMinorUnits int    `json:"priceDeltaMinorUnits"`

	// available is false when the modifier was deleted or marked unavailable.
	// Internal only — a single unavailable modifier makes the whole line unavailable.
	available bool
}

// Placeholder names the contract mandates when the catalog row behind a cart
// line (or one of its modifiers) has been deleted.
const (
	unavailableItemName     = "Unavailable item"
	unavailableModifierName = "Unavailable option"
	defaultCartCurrency     = "USD"
	isoTimestampLayout      = "2006-01-02T15:04:05Z"
)

// HandleCreateOrGetCart creates a new cart or returns the existing cart for a customer and business.
// POST /api/customer/{customerId}/business/{businessId}/cart
// Returns 201 if a new cart was created, 200 if an existing cart was returned.
func (h *CartHandler) HandleCreateOrGetCart(w http.ResponseWriter, r *http.Request) {
	customerID := r.PathValue("customerId")
	businessID := r.PathValue("businessId")

	if customerID == "" || businessID == "" {
		writeError(w, http.StatusBadRequest, "customer ID and business ID are required")
		return
	}

	// Check if cart already exists
	cart, lineItems, err := h.getCartByCustomerAndBusiness(customerID, businessID)
	if err == nil {
		// Cart exists, return it
		resp := h.buildCartWithItemsResponse(cart, lineItems)
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// Cart doesn't exist, create a new one
	cart = &db.Cart{
		ID:         uuid.NewString(),
		CustomerID: customerID,
		BusinessID: businessID,
		CreatedAt:  time.Now().UTC(),
		UpdatedAt:  time.Now().UTC(),
	}

	query := `
		INSERT INTO carts (id, customer_id, business_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)
	`
	_, err = h.DB.Exec(query, cart.ID, cart.CustomerID, cart.BusinessID, cart.CreatedAt, cart.UpdatedAt)
	if err != nil {
		log.Printf("❌ Failed to create cart: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to create cart")
		return
	}

	resp := h.buildCartWithItemsResponse(cart, []cartLineItemResp{})
	writeJSON(w, http.StatusCreated, resp)
}

// HandleGetCart returns the active cart for a customer and business.
// GET /api/customer/{customerId}/business/{businessId}/cart
func (h *CartHandler) HandleGetCart(w http.ResponseWriter, r *http.Request) {
	customerID := r.PathValue("customerId")
	businessID := r.PathValue("businessId")

	if customerID == "" || businessID == "" {
		writeError(w, http.StatusBadRequest, "customer ID and business ID are required")
		return
	}

	cart, lineItems, err := h.getCartByCustomerAndBusiness(customerID, businessID)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "Cart not found")
			return
		}
		log.Printf("❌ Failed to get cart: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to get cart")
		return
	}

	resp := h.buildCartWithItemsResponse(cart, lineItems)
	writeJSON(w, http.StatusOK, resp)
}

// HandleDeleteCart deletes the active cart for a customer and business.
// DELETE /api/customer/{customerId}/business/{businessId}/cart
func (h *CartHandler) HandleDeleteCart(w http.ResponseWriter, r *http.Request) {
	customerID := r.PathValue("customerId")
	businessID := r.PathValue("businessId")

	if customerID == "" || businessID == "" {
		writeError(w, http.StatusBadRequest, "customer ID and business ID are required")
		return
	}

	// Check if cart exists
	cart, _, err := h.getCartByCustomerAndBusiness(customerID, businessID)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "Cart not found")
			return
		}
		log.Printf("❌ Failed to get cart: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to get cart")
		return
	}

	// Delete the cart (cascade will delete line items and modifiers)
	query := `DELETE FROM carts WHERE id = ?`
	_, err = h.DB.Exec(query, cart.ID)
	if err != nil {
		log.Printf("❌ Failed to delete cart: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to delete cart")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// HandleClearCart removes all line items from a cart without deleting the cart itself.
// PUT /api/cart/{cartId}/clear
func (h *CartHandler) HandleClearCart(w http.ResponseWriter, r *http.Request) {
	cartID := r.PathValue("cartId")

	if cartID == "" {
		writeError(w, http.StatusBadRequest, "cart ID is required")
		return
	}

	// Check if cart exists
	cart, err := h.getCartByID(cartID)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "Cart not found")
			return
		}
		log.Printf("❌ Failed to get cart: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to get cart")
		return
	}

	// Delete all line items (cascade will delete modifiers)
	query := `DELETE FROM cart_line_items WHERE cart_id = ?`
	_, err = h.DB.Exec(query, cartID)
	if err != nil {
		log.Printf("❌ Failed to clear cart: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to clear cart")
		return
	}

	// Update cart's updated_at timestamp
	updateQuery := `UPDATE carts SET updated_at = ? WHERE id = ?`
	_, err = h.DB.Exec(updateQuery, time.Now().UTC(), cartID)
	if err != nil {
		log.Printf("❌ Failed to update cart timestamp: %v", err)
	}

	resp := h.buildCartWithItemsResponse(cart, []cartLineItemResp{})
	writeJSON(w, http.StatusOK, resp)
}

// HandleAddLineItem adds an item to the cart, merging with an identical line if one exists.
// POST /api/cart/{cartId}/line-items
//
// Merge semantics (contracts/cart-checkout.yaml, "Adding Items: Merge Semantics"):
//   - If the cart already has a line with the same itemId AND the same set of
//     modifierIds (order-insensitive, duplicates counted once, missing == []),
//     the requested quantity is added to that line → 200 OK with the same line id.
//   - Otherwise a new line is inserted → 201 Created.
//
// The lookup and the write happen inside ONE transaction so two quick taps on
// "Add" can't both miss the existing line and insert duplicates.
func (h *CartHandler) HandleAddLineItem(w http.ResponseWriter, r *http.Request) {
	cartID := r.PathValue("cartId")

	if cartID == "" {
		writeError(w, http.StatusBadRequest, "cart ID is required")
		return
	}

	// Parse request body. Only modifierId is read from each modifier; any
	// readOnly fields (name, priceDeltaMinorUnits) a client sends are ignored.
	var req struct {
		ItemID    string `json:"itemId"`
		Quantity  int    `json:"quantity"`
		Modifiers []struct {
			ModifierID string `json:"modifierId"`
		} `json:"modifiers"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if req.ItemID == "" || req.Quantity <= 0 {
		writeError(w, http.StatusBadRequest, "itemId and quantity (> 0) are required")
		return
	}

	// Canonical modifier set: sorted + de-duplicated. Used both to compare
	// against existing lines and as the rows we store for a new line, so the
	// stored set always equals the compared set.
	rawModIDs := make([]string, 0, len(req.Modifiers))
	for _, m := range req.Modifiers {
		rawModIDs = append(rawModIDs, m.ModifierID)
	}
	modIDs := normalizeModifierIDs(rawModIDs)

	tx, err := h.DB.Begin()
	if err != nil {
		log.Printf("❌ Failed to begin add-line-item transaction: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to add line item")
		return
	}
	// Rollback is a no-op once Commit has succeeded, so this is always safe.
	defer tx.Rollback()

	now := time.Now().UTC()

	// Touch the cart FIRST. This does double duty:
	//   1. RowsAffected == 0 tells us the cart doesn't exist (→ 404).
	//   2. It's a write, so SQLite takes the write lock right now, at the start
	//      of the transaction. A concurrent add for the same cart then has to
	//      wait for us to commit before it can do its own lookup, which is what
	//      actually prevents the read-then-insert race. (A plain SELECT first
	//      would only take a shared lock, letting both requests read "no match".)
	res, err := tx.Exec(`UPDATE carts SET updated_at = ? WHERE id = ?`, now, cartID)
	if err != nil {
		log.Printf("❌ Failed to touch cart: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to add line item")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeError(w, http.StatusNotFound, "Cart not found")
		return
	}

	// Look for an existing line with the same item + modifier set.
	existingID, err := findMatchingLineItem(tx, cartID, req.ItemID, modIDs, "")
	if err != nil {
		log.Printf("❌ Failed to look up existing line item: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to add line item")
		return
	}

	status := http.StatusCreated
	lineItemID := existingID

	if existingID != "" {
		// Merge: bump quantity on the existing line. created_at and id stay put.
		_, err = tx.Exec(
			`UPDATE cart_line_items SET quantity = quantity + ?, updated_at = ? WHERE id = ?`,
			req.Quantity, now, existingID,
		)
		if err != nil {
			log.Printf("❌ Failed to merge line item: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to add line item")
			return
		}
		status = http.StatusOK
	} else {
		// No match: insert a new line plus its modifier rows, all in the same tx
		// so a failed modifier insert can't leave a half-built line behind.
		lineItem := &db.CartLineItem{
			ID:        uuid.NewString(),
			CartID:    cartID,
			ItemID:    req.ItemID,
			Quantity:  req.Quantity,
			CreatedAt: now,
			UpdatedAt: now,
		}
		_, err = tx.Exec(`
			INSERT INTO cart_line_items (id, cart_id, item_id, quantity, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)
		`, lineItem.ID, lineItem.CartID, lineItem.ItemID, lineItem.Quantity, lineItem.CreatedAt, lineItem.UpdatedAt)
		if err != nil {
			log.Printf("❌ Failed to create line item: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to add line item")
			return
		}

		for _, modID := range modIDs {
			_, err = tx.Exec(`
				INSERT INTO cart_line_item_modifiers (id, cart_line_item_id, modifier_id)
				VALUES (?, ?, ?)
			`, uuid.NewString(), lineItem.ID, modID)
			if err != nil {
				log.Printf("❌ Failed to add modifier: %v", err)
				writeError(w, http.StatusInternalServerError, "Failed to add modifier")
				return
			}
		}
		lineItemID = lineItem.ID
	}

	if err := tx.Commit(); err != nil {
		log.Printf("❌ Failed to commit add-line-item transaction: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to add line item")
		return
	}

	// Read back through the shared enrichment path (after commit, outside the tx).
	resp, err := h.getEnrichedLineItem(cartID, lineItemID)
	if err != nil {
		log.Printf("❌ Failed to load line item after add: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to load line item")
		return
	}

	writeJSON(w, status, resp)
}

// findMatchingLineItem returns the ID of the line in cartID that has itemID and
// exactly the modifier set wantModIDs (which must already be normalized), or ""
// if there is none. It runs on the caller's transaction.
//
// One query fetches every candidate line for this item together with its
// modifier IDs (LEFT JOIN so lines with no modifiers still appear); we then
// group and compare in Go. Carts are small, so this is cheap.
//
// excludeLineID (may be "") is skipped, so an edited line never matches itself.
func findMatchingLineItem(tx *sql.Tx, cartID, itemID string, wantModIDs []string, excludeLineID string) (string, error) {
	rows, err := tx.Query(`
		SELECT li.id, m.modifier_id
		FROM cart_line_items li
		LEFT JOIN cart_line_item_modifiers m ON m.cart_line_item_id = li.id
		WHERE li.cart_id = ? AND li.item_id = ? AND li.id != ?
		ORDER BY li.created_at, li.rowid
	`, cartID, itemID, excludeLineID)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	// Preserve candidate order so that, if legacy data ever has two identical
	// lines, we deterministically merge into the oldest one.
	var order []string
	modsByLine := map[string][]string{}
	for rows.Next() {
		var lineID string
		var modID sql.NullString
		if err := rows.Scan(&lineID, &modID); err != nil {
			return "", err
		}
		if _, seen := modsByLine[lineID]; !seen {
			order = append(order, lineID)
			modsByLine[lineID] = []string{}
		}
		if modID.Valid {
			modsByLine[lineID] = append(modsByLine[lineID], modID.String)
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	for _, lineID := range order {
		if slices.Equal(normalizeModifierIDs(modsByLine[lineID]), wantModIDs) {
			return lineID, nil
		}
	}
	return "", nil
}

// normalizeModifierIDs returns a sorted, de-duplicated copy of ids, so two
// modifier sets can be compared with slices.Equal regardless of order or
// repeats. A nil input yields an empty (non-nil) slice, so "missing" == "[]".
func normalizeModifierIDs(ids []string) []string {
	out := append([]string{}, ids...)
	slices.Sort(out)
	return slices.Compact(out)
}

// updateLineItemResponse is the PUT /line-item response: the enriched line plus
// MergedIntoLineItemID, which is set ONLY when the edit made this line identical
// to another one and the two were folded together. In that case the line at the
// path ID no longer exists; the returned line (id == MergedIntoLineItemID) is the
// survivor, and clients should refresh the cart.
type updateLineItemResponse struct {
	cartLineItemResp
	MergedIntoLineItemID string `json:"mergedIntoLineItemId,omitempty"`
}

// HandleUpdateLineItem updates the quantity or modifiers of a cart line item.
// PUT /api/cart/{cartId}/line-item/{lineItemId}
//
// Merge-on-update (contracts/cart-checkout.yaml, "Editing Items: Merge on Update"):
//   - `modifiers` omitted (null) → the line keeps its current modifiers; this is
//     a quantity-only edit and never merges.
//   - `modifiers` present and its normalized set differs from the line's current
//     set → we look for ANOTHER line with the same itemId + new modifier set. If
//     one exists, the edited line's new quantity is added to it, the edited line
//     is deleted, and the survivor is returned with mergedIntoLineItemId set.
//   - Otherwise the line is updated in place (quantity replaced, modifiers replaced).
//
// Everything (lookup + writes) happens in ONE transaction, so an error at any
// step rolls back and leaves no half-merged state.
func (h *CartHandler) HandleUpdateLineItem(w http.ResponseWriter, r *http.Request) {
	cartID := r.PathValue("cartId")
	lineItemID := r.PathValue("lineItemId")

	if cartID == "" || lineItemID == "" {
		writeError(w, http.StatusBadRequest, "cart ID and line item ID are required")
		return
	}

	// Parse request body. We need to tell "modifiers omitted/null" apart from
	// "modifiers: []": encoding/json leaves the slice nil when the key is
	// missing or null, and allocates an empty (non-nil) slice for [].
	var req struct {
		Quantity  int `json:"quantity"`
		Modifiers []struct {
			ModifierID string `json:"modifierId"`
		} `json:"modifiers"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if req.Quantity <= 0 {
		writeError(w, http.StatusBadRequest, "quantity must be greater than 0")
		return
	}

	tx, err := h.DB.Begin()
	if err != nil {
		log.Printf("❌ Failed to begin update-line-item transaction: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to update line item")
		return
	}
	// Rollback is a no-op once Commit has succeeded, so this is always safe.
	defer tx.Rollback()

	now := time.Now().UTC()

	// Touch the cart first: like HandleAddLineItem, this takes SQLite's write
	// lock up front so a concurrent add/edit on the same cart can't interleave
	// between our match lookup and our writes. 0 rows → cart doesn't exist.
	res, err := tx.Exec(`UPDATE carts SET updated_at = ? WHERE id = ?`, now, cartID)
	if err != nil {
		log.Printf("❌ Failed to touch cart: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to update line item")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeError(w, http.StatusNotFound, "Line item not found")
		return
	}

	// Load the line (scoped to this cart, so a line from another cart is a 404).
	var itemID string
	err = tx.QueryRow(`SELECT item_id FROM cart_line_items WHERE id = ? AND cart_id = ?`,
		lineItemID, cartID).Scan(&itemID)
	if err == sql.ErrNoRows {
		writeError(w, http.StatusNotFound, "Line item not found")
		return
	}
	if err != nil {
		log.Printf("❌ Failed to get line item: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to get line item")
		return
	}

	// Work out whether the modifier set actually changes. Only a real change
	// can make this line identical to another one; quantity-only edits
	// (modifiers omitted, or the same set resent) never merge.
	modifiersChanged := false
	var newModIDs []string
	if req.Modifiers != nil {
		raw := make([]string, 0, len(req.Modifiers))
		for _, m := range req.Modifiers {
			raw = append(raw, m.ModifierID)
		}
		newModIDs = normalizeModifierIDs(raw)

		currentModIDs, err := lineModifierIDs(tx, lineItemID)
		if err != nil {
			log.Printf("❌ Failed to load current modifiers: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to update line item")
			return
		}
		modifiersChanged = !slices.Equal(newModIDs, currentModIDs)
	}

	mergedInto := ""
	if modifiersChanged {
		mergedInto, err = findMatchingLineItem(tx, cartID, itemID, newModIDs, lineItemID)
		if err != nil {
			log.Printf("❌ Failed to look up matching line item: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to update line item")
			return
		}
	}

	if mergedInto != "" {
		// Merge: survivor gets its own quantity + the edited line's NEW quantity
		// (PUT quantity replaces, so the new value is what the user wants to add).
		if _, err := tx.Exec(
			`UPDATE cart_line_items SET quantity = quantity + ?, updated_at = ? WHERE id = ?`,
			req.Quantity, now, mergedInto,
		); err != nil {
			log.Printf("❌ Failed to merge line item: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to update line item")
			return
		}
		// Delete the edited line's modifiers explicitly (don't rely on
		// ON DELETE CASCADE / foreign_keys pragma), then the line itself.
		if _, err := tx.Exec(`DELETE FROM cart_line_item_modifiers WHERE cart_line_item_id = ?`, lineItemID); err != nil {
			log.Printf("❌ Failed to delete merged line's modifiers: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to update line item")
			return
		}
		if _, err := tx.Exec(`DELETE FROM cart_line_items WHERE id = ?`, lineItemID); err != nil {
			log.Printf("❌ Failed to delete merged line: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to update line item")
			return
		}
	} else {
		// No merge: update in place.
		if _, err := tx.Exec(
			`UPDATE cart_line_items SET quantity = ?, updated_at = ? WHERE id = ?`,
			req.Quantity, now, lineItemID,
		); err != nil {
			log.Printf("❌ Failed to update line item: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to update line item")
			return
		}
		// Replace modifiers only when the client sent them. We store the
		// normalized set so stored rows always equal what merge compares.
		if req.Modifiers != nil {
			if _, err := tx.Exec(`DELETE FROM cart_line_item_modifiers WHERE cart_line_item_id = ?`, lineItemID); err != nil {
				log.Printf("❌ Failed to delete old modifiers: %v", err)
				writeError(w, http.StatusInternalServerError, "Failed to update modifiers")
				return
			}
			for _, modID := range newModIDs {
				if _, err := tx.Exec(`
					INSERT INTO cart_line_item_modifiers (id, cart_line_item_id, modifier_id)
					VALUES (?, ?, ?)
				`, uuid.NewString(), lineItemID, modID); err != nil {
					log.Printf("❌ Failed to add modifier: %v", err)
					writeError(w, http.StatusInternalServerError, "Failed to add modifier")
					return
				}
			}
		}
	}

	if err := tx.Commit(); err != nil {
		log.Printf("❌ Failed to commit update-line-item transaction: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to update line item")
		return
	}

	// Re-read through the same enrichment path as GET /cart (after commit).
	returnID := lineItemID
	if mergedInto != "" {
		returnID = mergedInto
	}
	line, err := h.getEnrichedLineItem(cartID, returnID)
	if err != nil {
		log.Printf("❌ Failed to get updated line item: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to get updated line item")
		return
	}

	writeJSON(w, http.StatusOK, updateLineItemResponse{cartLineItemResp: line, MergedIntoLineItemID: mergedInto})
}

// lineModifierIDs returns the normalized modifier set currently stored on a line.
func lineModifierIDs(tx *sql.Tx, lineItemID string) ([]string, error) {
	rows, err := tx.Query(`SELECT modifier_id FROM cart_line_item_modifiers WHERE cart_line_item_id = ?`, lineItemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return normalizeModifierIDs(ids), nil
}

// HandleDeleteLineItem removes a line item from the cart.
// DELETE /api/cart/{cartId}/line-item/{lineItemId}
func (h *CartHandler) HandleDeleteLineItem(w http.ResponseWriter, r *http.Request) {
	cartID := r.PathValue("cartId")
	lineItemID := r.PathValue("lineItemId")

	if cartID == "" || lineItemID == "" {
		writeError(w, http.StatusBadRequest, "cart ID and line item ID are required")
		return
	}

	// Check if line item exists and belongs to this cart
	lineItem, err := h.getLineItemByID(lineItemID)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "Line item not found")
			return
		}
		log.Printf("❌ Failed to get line item: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to get line item")
		return
	}

	if lineItem.CartID != cartID {
		writeError(w, http.StatusNotFound, "Line item not found")
		return
	}

	// Delete line item (cascade will delete modifiers)
	deleteQuery := `DELETE FROM cart_line_items WHERE id = ?`
	_, err = h.DB.Exec(deleteQuery, lineItemID)
	if err != nil {
		log.Printf("❌ Failed to delete line item: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to delete line item")
		return
	}

	// Update cart's updated_at timestamp
	updateCartQuery := `UPDATE carts SET updated_at = ? WHERE id = ?`
	_, err = h.DB.Exec(updateCartQuery, time.Now().UTC(), cartID)
	if err != nil {
		log.Printf("❌ Failed to update cart timestamp: %v", err)
	}

	w.WriteHeader(http.StatusNoContent)
}

// getCartByCustomerAndBusiness fetches a cart by customer ID and business ID.
// Returns the cart and its line items with modifiers.
func (h *CartHandler) getCartByCustomerAndBusiness(customerID, businessID string) (*db.Cart, []cartLineItemResp, error) {
	query := `
		SELECT id, customer_id, business_id, created_at, updated_at
		FROM carts
		WHERE customer_id = ? AND business_id = ?
	`
	var cart db.Cart
	err := h.DB.QueryRow(query, customerID, businessID).Scan(
		&cart.ID, &cart.CustomerID, &cart.BusinessID, &cart.CreatedAt, &cart.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil, &notFoundError{message: "cart not found"}
	}
	if err != nil {
		return nil, nil, err
	}

	lineItems, err := h.getLineItemsByCartID(cart.ID)
	if err != nil {
		return nil, nil, err
	}

	return &cart, lineItems, nil
}

// getCartByID fetches a cart by ID.
func (h *CartHandler) getCartByID(cartID string) (*db.Cart, error) {
	query := `
		SELECT id, customer_id, business_id, created_at, updated_at
		FROM carts
		WHERE id = ?
	`
	var cart db.Cart
	err := h.DB.QueryRow(query, cartID).Scan(
		&cart.ID, &cart.CustomerID, &cart.BusinessID, &cart.CreatedAt, &cart.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, &notFoundError{message: "cart not found"}
	}
	if err != nil {
		return nil, err
	}

	return &cart, nil
}

// getLineItemsByCartID fetches all line items for a cart, enriched from the catalog.
//
// Two queries total, regardless of cart size (no N+1):
//  1. line items LEFT JOIN items — LEFT so a line whose catalog item was
//     deleted still comes back (as "Unavailable item").
//  2. every modifier selection in the cart LEFT JOIN modifiers.
//
// Pricing and availability are then computed per the contract's "Pricing math".
// Also used by the order handler, so the signature is kept stable.
func (h *CartHandler) getLineItemsByCartID(cartID string) ([]cartLineItemResp, error) {
	// COALESCE gives zero values for the catalog columns when the item is gone;
	// item_found tells those rows apart from a real item.
	rows, err := h.DB.Query(`
		SELECT li.id, li.cart_id, li.item_id, li.quantity, li.created_at, li.updated_at,
		       i.id IS NOT NULL,
		       COALESCE(i.name, ''),
		       COALESCE(i.price_minor_units, 0),
		       COALESCE(i.currency_code, ''),
		       COALESCE(i.is_available, 0),
		       COALESCE(i.is_sold_out, 0)
		FROM cart_line_items li
		LEFT JOIN items i ON i.id = li.item_id
		WHERE li.cart_id = ?
		ORDER BY li.created_at, li.rowid
	`, cartID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// itemSellable tracks the catalog item's own availability flags per line;
	// it's combined with modifier availability below.
	itemSellable := map[string]bool{}
	lineItems := []cartLineItemResp{}
	for rows.Next() {
		var item db.CartLineItem
		var li cartLineItemResp
		var isAvailable, isSoldOut bool
		err := rows.Scan(
			&item.ID, &item.CartID, &item.ItemID, &item.Quantity, &item.CreatedAt, &item.UpdatedAt,
			&li.itemFound, &li.ItemName, &li.UnitPriceMinorUnits, &li.CurrencyCode, &isAvailable, &isSoldOut,
		)
		if err != nil {
			return nil, err
		}
		li.ID = item.ID
		li.CartID = item.CartID
		li.ItemID = item.ItemID
		li.Quantity = item.Quantity
		li.Modifiers = []selectedModifierResp{}
		li.CreatedAt = item.CreatedAt.Format(isoTimestampLayout)
		li.UpdatedAt = item.UpdatedAt.Format(isoTimestampLayout)
		if !li.itemFound {
			li.ItemName = unavailableItemName
		}
		itemSellable[li.ID] = li.itemFound && isAvailable && !isSoldOut
		lineItems = append(lineItems, li)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Close explicitly before the next query (some SQLite setups only allow one
	// open result set per connection at a time).
	rows.Close()

	modsByLine, err := h.getModifiersByCartID(cartID)
	if err != nil {
		return nil, err
	}

	// All lines in a cart share one currency (a cart belongs to one business).
	// Take it from the first line whose item still exists; deleted-item lines
	// borrow it. Falls back to USD if nothing is left to look up.
	cartCurrency := cartCurrencyFor(lineItems)

	for i := range lineItems {
		li := &lineItems[i]
		if mods, ok := modsByLine[li.ID]; ok {
			li.Modifiers = mods
		}
		if !li.itemFound {
			li.CurrencyCode = cartCurrency
		}

		// Available only if the item is sellable AND every selected modifier is.
		li.IsAvailable = itemSellable[li.ID]
		perUnit := li.UnitPriceMinorUnits
		for _, m := range li.Modifiers {
			perUnit += m.PriceDeltaMinorUnits
			if !m.available {
				li.IsAvailable = false
			}
		}

		// A deleted item has nothing to price → line total is 0 (contract).
		// An item that exists but is unavailable still gets a real total so the
		// UI can show a crossed-out price; it's excluded from the subtotal later.
		if li.itemFound {
			li.LineTotalMinorUnits = perUnit * li.Quantity
		}
	}

	return lineItems, nil
}

// getEnrichedLineItem returns one enriched line from a cart. It loads the whole
// cart (carts are small) so deleted-item lines get the correct cart currency.
func (h *CartHandler) getEnrichedLineItem(cartID, lineItemID string) (cartLineItemResp, error) {
	lines, err := h.getLineItemsByCartID(cartID)
	if err != nil {
		return cartLineItemResp{}, err
	}
	for _, li := range lines {
		if li.ID == lineItemID {
			return li, nil
		}
	}
	return cartLineItemResp{}, &notFoundError{message: "line item not found"}
}

// getLineItemByID fetches a single line item by ID.
func (h *CartHandler) getLineItemByID(lineItemID string) (*db.CartLineItem, error) {
	query := `
		SELECT id, cart_id, item_id, quantity, created_at, updated_at
		FROM cart_line_items
		WHERE id = ?
	`
	var item db.CartLineItem
	err := h.DB.QueryRow(query, lineItemID).Scan(
		&item.ID, &item.CartID, &item.ItemID, &item.Quantity, &item.CreatedAt, &item.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, &notFoundError{message: "line item not found"}
	}
	if err != nil {
		return nil, err
	}

	return &item, nil
}

// getModifiersByCartID fetches every selected modifier in a cart in a single
// query, enriched from the catalog, grouped by cart line item ID.
//
// LEFT JOIN modifiers so a deleted modifier still shows up — as
// "Unavailable option" with a 0 price delta — and marks its line unavailable.
func (h *CartHandler) getModifiersByCartID(cartID string) (map[string][]selectedModifierResp, error) {
	rows, err := h.DB.Query(`
		SELECT clm.cart_line_item_id, clm.modifier_id,
		       m.id IS NOT NULL,
		       COALESCE(m.name, ''),
		       COALESCE(m.price_adjustment_minor_units, 0),
		       COALESCE(m.is_available, 0)
		FROM cart_line_item_modifiers clm
		JOIN cart_line_items li ON li.id = clm.cart_line_item_id
		LEFT JOIN modifiers m ON m.id = clm.modifier_id
		WHERE li.cart_id = ?
		ORDER BY clm.rowid
	`, cartID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byLine := map[string][]selectedModifierResp{}
	for rows.Next() {
		var lineID string
		var found, isAvailable bool
		var mod selectedModifierResp
		if err := rows.Scan(&lineID, &mod.ModifierID, &found, &mod.Name, &mod.PriceDeltaMinorUnits, &isAvailable); err != nil {
			return nil, err
		}
		if !found {
			mod.Name = unavailableModifierName
			mod.PriceDeltaMinorUnits = 0
		}
		mod.available = found && isAvailable
		byLine[lineID] = append(byLine[lineID], mod)
	}
	return byLine, rows.Err()
}

// cartCurrencyFor returns the currency of the first line whose catalog item
// still exists, or USD if there is none (empty cart / everything deleted).
func cartCurrencyFor(lines []cartLineItemResp) string {
	for _, li := range lines {
		if li.itemFound && li.CurrencyCode != "" {
			return li.CurrencyCode
		}
	}
	return defaultCartCurrency
}

// buildCartWithItemsResponse builds the API response for a cart with line items,
// including the server-computed totals:
//
//	subtotalMinorUnits = sum(lineTotalMinorUnits) over lines where isAvailable
//	itemCount          = sum(quantity) over ALL lines (so the badge matches the rows shown)
func (h *CartHandler) buildCartWithItemsResponse(cart *db.Cart, lineItems []cartLineItemResp) cartWithItemsResponse {
	subtotal, count := 0, 0
	for _, li := range lineItems {
		count += li.Quantity
		if li.IsAvailable {
			subtotal += li.LineTotalMinorUnits
		}
	}

	// Lines already carry the cart currency (deleted-item lines were back-filled),
	// so the first line's currency is the cart's; empty carts fall back to USD.
	currency := defaultCartCurrency
	if len(lineItems) > 0 && lineItems[0].CurrencyCode != "" {
		currency = lineItems[0].CurrencyCode
	}

	return cartWithItemsResponse{
		ID:                 cart.ID,
		CustomerID:         cart.CustomerID,
		BusinessID:         cart.BusinessID,
		CreatedAt:          cart.CreatedAt.Format(isoTimestampLayout),
		UpdatedAt:          cart.UpdatedAt.Format(isoTimestampLayout),
		LineItems:          lineItems,
		SubtotalMinorUnits: subtotal,
		ItemCount:          count,
		CurrencyCode:       currency,
	}
}
