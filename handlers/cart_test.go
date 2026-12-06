package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/pantheon/artemis/db"
)

// setupTestCartHandler creates a CartHandler backed by an in-memory SQLite DB.
// Returns the handler and the underlying *sql.DB for seeding test data.
func setupTestCartHandler(t *testing.T) (*CartHandler, *sql.DB) {
	t.Helper()
	// Use file:memdb?mode=memory&cache=shared for shared in-memory database
	// This ensures all connections see the same data (required for :memory: databases with connection pools)
	database, err := db.InitDB("file:memdb?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("Failed to init test DB: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	return NewCartHandler(database), database
}

// =============================================================================
// POST /api/customer/{customerId}/business/{businessId}/cart — Create/Get Cart
// =============================================================================

func TestCreateOrGetCart_NewCart(t *testing.T) {
	h, database := setupTestCartHandler(t)

	// Seed test data
	customer, _ := db.CreateCustomer(database, "Shakur")
	business, _ := db.CreateBusiness(database, "Test Coffee Shop", nil)

	// Create cart
	req := httptest.NewRequest(http.MethodPost, "/api/customer/"+customer.ID+"/business/"+business.ID+"/cart", nil)
	req.SetPathValue("customerId", customer.ID)
	req.SetPathValue("businessId", business.ID)
	w := httptest.NewRecorder()

	h.HandleCreateOrGetCart(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected status 201, got %d: %s", w.Code, w.Body.String())
	}

	var resp cartWithItemsResponse
	json.NewDecoder(w.Body).Decode(&resp)

	if resp.CustomerID != customer.ID {
		t.Errorf("expected customerId %s, got %s", customer.ID, resp.CustomerID)
	}
	if resp.BusinessID != business.ID {
		t.Errorf("expected businessId %s, got %s", business.ID, resp.BusinessID)
	}
	if len(resp.LineItems) != 0 {
		t.Errorf("expected empty line items, got %d", len(resp.LineItems))
	}
}

func TestCreateOrGetCart_ExistingCart(t *testing.T) {
	h, database := setupTestCartHandler(t)

	// Seed test data
	customer, _ := db.CreateCustomer(database, "Jordan")
	business, _ := db.CreateBusiness(database, "Test Bakery", nil)

	// Create cart first
	req1 := httptest.NewRequest(http.MethodPost, "/api/customer/"+customer.ID+"/business/"+business.ID+"/cart", nil)
	req1.SetPathValue("customerId", customer.ID)
	req1.SetPathValue("businessId", business.ID)
	w1 := httptest.NewRecorder()
	h.HandleCreateOrGetCart(w1, req1)

	var cart1 cartWithItemsResponse
	json.NewDecoder(w1.Body).Decode(&cart1)

	// Request cart again (should return existing)
	req2 := httptest.NewRequest(http.MethodPost, "/api/customer/"+customer.ID+"/business/"+business.ID+"/cart", nil)
	req2.SetPathValue("customerId", customer.ID)
	req2.SetPathValue("businessId", business.ID)
	w2 := httptest.NewRecorder()
	h.HandleCreateOrGetCart(w2, req2)

	if w2.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", w2.Code, w2.Body.String())
	}

	var cart2 cartWithItemsResponse
	json.NewDecoder(w2.Body).Decode(&cart2)

	if cart1.ID != cart2.ID {
		t.Errorf("expected same cart ID, got %s and %s", cart1.ID, cart2.ID)
	}
}

// =============================================================================
// POST /api/cart/{cartId}/line-items — Add Line Item
// =============================================================================

func TestAddLineItem_Success(t *testing.T) {
	h, database := setupTestCartHandler(t)

	// Seed test data
	customer, _ := db.CreateCustomer(database, "Alex")
	business, _ := db.CreateBusiness(database, "Test Deli", nil)
	menu, _ := db.CreateProductMenu(database, business.ID, "Lunch Menu", nil, true, 0)
	category, _ := db.CreateCategory(database, menu.ID, "Sandwiches", nil, true, 0)
	item, _ := db.CreateItem(database, category.ID, "BLT", nil, 895, "USD", nil, nil, true, false, 0)

	// Create cart
	req1 := httptest.NewRequest(http.MethodPost, "/api/customer/"+customer.ID+"/business/"+business.ID+"/cart", nil)
	req1.SetPathValue("customerId", customer.ID)
	req1.SetPathValue("businessId", business.ID)
	w1 := httptest.NewRecorder()
	h.HandleCreateOrGetCart(w1, req1)

	var cart cartWithItemsResponse
	json.NewDecoder(w1.Body).Decode(&cart)

	// Add line item
	body := `{
		"itemId": "` + item.ID + `",
		"quantity": 2,
		"modifiers": []
	}`
	req2 := httptest.NewRequest(http.MethodPost, "/api/cart/"+cart.ID+"/line-items", bytes.NewBufferString(body))
	req2.SetPathValue("cartId", cart.ID)
	w2 := httptest.NewRecorder()

	h.HandleAddLineItem(w2, req2)

	if w2.Code != http.StatusCreated {
		t.Fatalf("expected status 201, got %d: %s", w2.Code, w2.Body.String())
	}

	var lineItem cartLineItemResp
	json.NewDecoder(w2.Body).Decode(&lineItem)

	if lineItem.ItemID != item.ID {
		t.Errorf("expected itemId %s, got %s", item.ID, lineItem.ItemID)
	}
	if lineItem.Quantity != 2 {
		t.Errorf("expected quantity 2, got %d", lineItem.Quantity)
	}
}

// =============================================================================
// PUT /api/cart/{cartId}/line-item/{lineItemId} — Update Line Item
// =============================================================================

func TestUpdateLineItem_Success(t *testing.T) {
	h, database := setupTestCartHandler(t)

	// Seed test data
	customer, _ := db.CreateCustomer(database, "Taylor")
	business, _ := db.CreateBusiness(database, "Test Cafe", nil)
	menu, _ := db.CreateProductMenu(database, business.ID, "Breakfast", nil, true, 0)
	category, _ := db.CreateCategory(database, menu.ID, "Beverages", nil, true, 0)
	item, _ := db.CreateItem(database, category.ID, "Coffee", nil, 395, "USD", nil, nil, true, false, 0)

	// Create cart and add line item
	req1 := httptest.NewRequest(http.MethodPost, "/api/customer/"+customer.ID+"/business/"+business.ID+"/cart", nil)
	req1.SetPathValue("customerId", customer.ID)
	req1.SetPathValue("businessId", business.ID)
	w1 := httptest.NewRecorder()
	h.HandleCreateOrGetCart(w1, req1)

	var cart cartWithItemsResponse
	json.NewDecoder(w1.Body).Decode(&cart)

	addBody := `{"itemId": "` + item.ID + `", "quantity": 1, "modifiers": []}`
	req2 := httptest.NewRequest(http.MethodPost, "/api/cart/"+cart.ID+"/line-items", bytes.NewBufferString(addBody))
	req2.SetPathValue("cartId", cart.ID)
	w2 := httptest.NewRecorder()
	h.HandleAddLineItem(w2, req2)

	var lineItem cartLineItemResp
	json.NewDecoder(w2.Body).Decode(&lineItem)

	// Update line item quantity
	updateBody := `{"quantity": 3, "modifiers": []}`
	req3 := httptest.NewRequest(http.MethodPut, "/api/cart/"+cart.ID+"/line-item/"+lineItem.ID, bytes.NewBufferString(updateBody))
	req3.SetPathValue("cartId", cart.ID)
	req3.SetPathValue("lineItemId", lineItem.ID)
	w3 := httptest.NewRecorder()

	h.HandleUpdateLineItem(w3, req3)

	if w3.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", w3.Code, w3.Body.String())
	}

	var updated cartLineItemResp
	json.NewDecoder(w3.Body).Decode(&updated)

	if updated.Quantity != 3 {
		t.Errorf("expected quantity 3, got %d", updated.Quantity)
	}
}

// =============================================================================
// DELETE /api/cart/{cartId}/line-item/{lineItemId} — Remove Line Item
// =============================================================================

func TestDeleteLineItem_Success(t *testing.T) {
	h, database := setupTestCartHandler(t)

	// Seed test data
	customer, _ := db.CreateCustomer(database, "Morgan")
	business, _ := db.CreateBusiness(database, "Test Pizzeria", nil)
	menu, _ := db.CreateProductMenu(database, business.ID, "Dinner", nil, true, 0)
	category, _ := db.CreateCategory(database, menu.ID, "Pizza", nil, true, 0)
	item, _ := db.CreateItem(database, category.ID, "Margherita", nil, 1295, "USD", nil, nil, true, false, 0)

	// Create cart and add line item
	req1 := httptest.NewRequest(http.MethodPost, "/api/customer/"+customer.ID+"/business/"+business.ID+"/cart", nil)
	req1.SetPathValue("customerId", customer.ID)
	req1.SetPathValue("businessId", business.ID)
	w1 := httptest.NewRecorder()
	h.HandleCreateOrGetCart(w1, req1)

	var cart cartWithItemsResponse
	json.NewDecoder(w1.Body).Decode(&cart)

	addBody := `{"itemId": "` + item.ID + `", "quantity": 1, "modifiers": []}`
	req2 := httptest.NewRequest(http.MethodPost, "/api/cart/"+cart.ID+"/line-items", bytes.NewBufferString(addBody))
	req2.SetPathValue("cartId", cart.ID)
	w2 := httptest.NewRecorder()
	h.HandleAddLineItem(w2, req2)

	var lineItem cartLineItemResp
	json.NewDecoder(w2.Body).Decode(&lineItem)

	// Delete line item
	req3 := httptest.NewRequest(http.MethodDelete, "/api/cart/"+cart.ID+"/line-item/"+lineItem.ID, nil)
	req3.SetPathValue("cartId", cart.ID)
	req3.SetPathValue("lineItemId", lineItem.ID)
	w3 := httptest.NewRecorder()

	h.HandleDeleteLineItem(w3, req3)

	if w3.Code != http.StatusNoContent {
		t.Fatalf("expected status 204, got %d: %s", w3.Code, w3.Body.String())
	}
}

// =============================================================================
// PUT /api/cart/{cartId}/clear — Clear Cart
// =============================================================================

func TestClearCart_Success(t *testing.T) {
	h, database := setupTestCartHandler(t)

	// Seed test data
	customer, _ := db.CreateCustomer(database, "Casey")
	business, _ := db.CreateBusiness(database, "Test Market", nil)
	menu, _ := db.CreateProductMenu(database, business.ID, "Groceries", nil, true, 0)
	category, _ := db.CreateCategory(database, menu.ID, "Produce", nil, true, 0)
	item, _ := db.CreateItem(database, category.ID, "Apples", nil, 399, "USD", nil, nil, true, false, 0)

	// Create cart and add line item
	req1 := httptest.NewRequest(http.MethodPost, "/api/customer/"+customer.ID+"/business/"+business.ID+"/cart", nil)
	req1.SetPathValue("customerId", customer.ID)
	req1.SetPathValue("businessId", business.ID)
	w1 := httptest.NewRecorder()
	h.HandleCreateOrGetCart(w1, req1)

	var cart cartWithItemsResponse
	json.NewDecoder(w1.Body).Decode(&cart)

	addBody := `{"itemId": "` + item.ID + `", "quantity": 5, "modifiers": []}`
	req2 := httptest.NewRequest(http.MethodPost, "/api/cart/"+cart.ID+"/line-items", bytes.NewBufferString(addBody))
	req2.SetPathValue("cartId", cart.ID)
	w2 := httptest.NewRecorder()
	h.HandleAddLineItem(w2, req2)

	// Clear cart
	req3 := httptest.NewRequest(http.MethodPut, "/api/cart/"+cart.ID+"/clear", nil)
	req3.SetPathValue("cartId", cart.ID)
	w3 := httptest.NewRecorder()

	h.HandleClearCart(w3, req3)

	if w3.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", w3.Code, w3.Body.String())
	}

	var cleared cartWithItemsResponse
	json.NewDecoder(w3.Body).Decode(&cleared)

	if len(cleared.LineItems) != 0 {
		t.Errorf("expected empty line items after clear, got %d", len(cleared.LineItems))
	}
}

// =============================================================================
// MO-005: Enriched line items + merge-on-add
// =============================================================================

// cartFixture holds the IDs a merge/enrichment test needs.
type cartFixture struct {
	h          *CartHandler
	db         *sql.DB
	customerID string
	businessID string
	cartID     string
	itemID     string // "Latte", 450 minor units, USD
	largeID    string // modifier "Large", +100
	oatID      string // modifier "Oat Milk", +75
}

// newCartFixture seeds a business with one item and two modifiers, and creates
// an empty cart for a customer.
func newCartFixture(t *testing.T) *cartFixture {
	t.Helper()
	h, database := setupTestCartHandler(t)

	customer, err := db.CreateCustomer(database, "Riley")
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	business, _ := db.CreateBusiness(database, "Fixture Coffee", nil)
	menu, _ := db.CreateProductMenu(database, business.ID, "Drinks", nil, true, 0)
	category, _ := db.CreateCategory(database, menu.ID, "Espresso", nil, true, 0)
	item, err := db.CreateItem(database, category.ID, "Latte", nil, 450, "USD", nil, nil, true, false, 0)
	if err != nil {
		t.Fatalf("create item: %v", err)
	}

	// There is no repository helper for modifiers yet, so seed them with raw SQL.
	groupID := "mg-" + item.ID
	mustExec(t, database, `INSERT INTO modifier_groups (id, item_id, name, min_selections, max_selections, display_order)
		VALUES (?, ?, 'Options', 0, 2, 0)`, groupID, item.ID)
	largeID, oatID := "mod-large-"+item.ID, "mod-oat-"+item.ID
	mustExec(t, database, `INSERT INTO modifiers (id, modifier_group_id, name, price_adjustment_minor_units, display_order)
		VALUES (?, ?, 'Large', 100, 0)`, largeID, groupID)
	mustExec(t, database, `INSERT INTO modifiers (id, modifier_group_id, name, price_adjustment_minor_units, display_order)
		VALUES (?, ?, 'Oat Milk', 75, 1)`, oatID, groupID)

	f := &cartFixture{h: h, db: database, customerID: customer.ID, businessID: business.ID,
		itemID: item.ID, largeID: largeID, oatID: oatID}

	req := httptest.NewRequest(http.MethodPost, "/cart", nil)
	req.SetPathValue("customerId", customer.ID)
	req.SetPathValue("businessId", business.ID)
	w := httptest.NewRecorder()
	h.HandleCreateOrGetCart(w, req)
	var cart cartWithItemsResponse
	json.NewDecoder(w.Body).Decode(&cart)
	f.cartID = cart.ID
	return f
}

func mustExec(t *testing.T, database *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := database.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

// add POSTs a line item with the given modifier IDs and returns status + decoded body.
func (f *cartFixture) add(t *testing.T, itemID string, qty int, modIDs ...string) (int, cartLineItemResp) {
	t.Helper()
	mods := make([]map[string]string, 0, len(modIDs))
	for _, id := range modIDs {
		mods = append(mods, map[string]string{"modifierId": id})
	}
	body, _ := json.Marshal(map[string]any{"itemId": itemID, "quantity": qty, "modifiers": mods})
	req := httptest.NewRequest(http.MethodPost, "/api/cart/"+f.cartID+"/line-items", bytes.NewReader(body))
	req.SetPathValue("cartId", f.cartID)
	w := httptest.NewRecorder()
	f.h.HandleAddLineItem(w, req)
	var li cartLineItemResp
	json.NewDecoder(w.Body).Decode(&li)
	return w.Code, li
}

// get fetches the cart via GET /api/customer/{id}/business/{id}/cart.
func (f *cartFixture) get(t *testing.T) cartWithItemsResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/cart", nil)
	req.SetPathValue("customerId", f.customerID)
	req.SetPathValue("businessId", f.businessID)
	w := httptest.NewRecorder()
	f.h.HandleGetCart(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET cart: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var cart cartWithItemsResponse
	json.NewDecoder(w.Body).Decode(&cart)
	return cart
}

func TestGetCart_EnrichedLineItemsAndTotals(t *testing.T) {
	f := newCartFixture(t)

	// Line 1: 2 x Latte + Large → (450 + 100) * 2 = 1100
	// Line 2: 1 x Latte (plain)  → 450
	f.add(t, f.itemID, 2, f.largeID)
	f.add(t, f.itemID, 1)

	cart := f.get(t)
	if len(cart.LineItems) != 2 {
		t.Fatalf("expected 2 lines, got %d", len(cart.LineItems))
	}

	large := cart.LineItems[0]
	if large.ItemName != "Latte" || large.UnitPriceMinorUnits != 450 || large.CurrencyCode != "USD" {
		t.Errorf("unexpected item enrichment: %+v", large)
	}
	if !large.IsAvailable {
		t.Errorf("expected line to be available")
	}
	if len(large.Modifiers) != 1 || large.Modifiers[0].Name != "Large" || large.Modifiers[0].PriceDeltaMinorUnits != 100 {
		t.Errorf("unexpected modifier enrichment: %+v", large.Modifiers)
	}
	if large.LineTotalMinorUnits != 1100 {
		t.Errorf("expected line total 1100, got %d", large.LineTotalMinorUnits)
	}
	if cart.LineItems[1].LineTotalMinorUnits != 450 {
		t.Errorf("expected plain line total 450, got %d", cart.LineItems[1].LineTotalMinorUnits)
	}

	if cart.SubtotalMinorUnits != 1550 {
		t.Errorf("expected subtotal 1550, got %d", cart.SubtotalMinorUnits)
	}
	if cart.ItemCount != 3 {
		t.Errorf("expected itemCount 3, got %d", cart.ItemCount)
	}
	if cart.CurrencyCode != "USD" {
		t.Errorf("expected cart currency USD, got %s", cart.CurrencyCode)
	}
}

func TestGetCart_EmptyCartTotals(t *testing.T) {
	f := newCartFixture(t)
	cart := f.get(t)
	if cart.SubtotalMinorUnits != 0 || cart.ItemCount != 0 || cart.CurrencyCode != "USD" {
		t.Errorf("unexpected empty-cart totals: subtotal=%d count=%d currency=%s",
			cart.SubtotalMinorUnits, cart.ItemCount, cart.CurrencyCode)
	}
}

func TestAddLineItem_ResponseIsEnriched(t *testing.T) {
	f := newCartFixture(t)
	code, li := f.add(t, f.itemID, 3, f.oatID)
	if code != http.StatusCreated {
		t.Fatalf("expected 201, got %d", code)
	}
	// (450 + 75) * 3 = 1575
	if li.ItemName != "Latte" || li.LineTotalMinorUnits != 1575 || !li.IsAvailable {
		t.Errorf("add response not enriched: %+v", li)
	}
	if len(li.Modifiers) != 1 || li.Modifiers[0].Name != "Oat Milk" {
		t.Errorf("add response modifiers not enriched: %+v", li.Modifiers)
	}
}

func TestAddLineItem_SameItemTwiceMerges(t *testing.T) {
	f := newCartFixture(t)

	code1, first := f.add(t, f.itemID, 1)
	if code1 != http.StatusCreated {
		t.Fatalf("first add: expected 201, got %d", code1)
	}
	code2, second := f.add(t, f.itemID, 1)
	if code2 != http.StatusOK {
		t.Fatalf("second add: expected 200 (merged), got %d", code2)
	}
	if second.ID != first.ID {
		t.Errorf("merge should keep line id %s, got %s", first.ID, second.ID)
	}
	if second.CreatedAt != first.CreatedAt {
		t.Errorf("merge should keep createdAt %s, got %s", first.CreatedAt, second.CreatedAt)
	}
	if second.Quantity != 2 || second.LineTotalMinorUnits != 900 {
		t.Errorf("expected qty 2 / total 900, got qty %d / total %d", second.Quantity, second.LineTotalMinorUnits)
	}

	cart := f.get(t)
	if len(cart.LineItems) != 1 || cart.LineItems[0].Quantity != 2 {
		t.Errorf("expected a single line with qty 2, got %+v", cart.LineItems)
	}
}

func TestAddLineItem_DifferentModifiersMakeSeparateLines(t *testing.T) {
	f := newCartFixture(t)

	f.add(t, f.itemID, 1)            // plain
	f.add(t, f.itemID, 1, f.largeID) // Large
	code, _ := f.add(t, f.itemID, 1, f.oatID)
	if code != http.StatusCreated {
		t.Fatalf("different modifier set should create a new line (201), got %d", code)
	}

	if n := len(f.get(t).LineItems); n != 3 {
		t.Errorf("expected 3 separate lines, got %d", n)
	}
}

func TestAddLineItem_ModifierOrderDoesNotMatter(t *testing.T) {
	f := newCartFixture(t)

	_, first := f.add(t, f.itemID, 1, f.largeID, f.oatID)
	code, second := f.add(t, f.itemID, 2, f.oatID, f.largeID)
	if code != http.StatusOK {
		t.Fatalf("reordered modifiers should merge (200), got %d", code)
	}
	if second.ID != first.ID || second.Quantity != 3 {
		t.Errorf("expected merge into %s with qty 3, got %s qty %d", first.ID, second.ID, second.Quantity)
	}

	// Duplicate IDs count once, so [Large, Oat, Large] is the same set too.
	code, third := f.add(t, f.itemID, 1, f.largeID, f.oatID, f.largeID)
	if code != http.StatusOK || third.Quantity != 4 {
		t.Errorf("duplicate modifier IDs should still merge; got %d qty %d", code, third.Quantity)
	}
	if len(third.Modifiers) != 2 {
		t.Errorf("expected 2 stored modifiers, got %d", len(third.Modifiers))
	}
}

func TestAddLineItem_SubsetModifiersDoNotMerge(t *testing.T) {
	f := newCartFixture(t)
	f.add(t, f.itemID, 1, f.largeID, f.oatID)
	code, _ := f.add(t, f.itemID, 1, f.largeID)
	if code != http.StatusCreated {
		t.Errorf("a subset of modifiers is a different set; expected 201, got %d", code)
	}
}

func TestAddLineItem_CartNotFound(t *testing.T) {
	f := newCartFixture(t)
	f.cartID = "does-not-exist"
	code, _ := f.add(t, f.itemID, 1)
	if code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", code)
	}
}

func TestUpdateLineItem_ResponseIsEnriched(t *testing.T) {
	f := newCartFixture(t)
	_, li := f.add(t, f.itemID, 1)

	body := `{"quantity": 2, "modifiers": [{"modifierId": "` + f.largeID + `"}]}`
	req := httptest.NewRequest(http.MethodPut, "/x", bytes.NewBufferString(body))
	req.SetPathValue("cartId", f.cartID)
	req.SetPathValue("lineItemId", li.ID)
	w := httptest.NewRecorder()
	f.h.HandleUpdateLineItem(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var updated cartLineItemResp
	json.NewDecoder(w.Body).Decode(&updated)
	// (450 + 100) * 2 = 1100
	if updated.ItemName != "Latte" || updated.LineTotalMinorUnits != 1100 || updated.Modifiers[0].Name != "Large" {
		t.Errorf("update response not enriched: %+v", updated)
	}
}

func TestGetCart_DeletedCatalogItemIsUnavailable(t *testing.T) {
	f := newCartFixture(t)
	f.add(t, f.itemID, 2, f.largeID)

	// A second, still-existing item so we can check the subtotal excludes the
	// deleted line but itemCount still counts it.
	var categoryID string
	f.db.QueryRow(`SELECT category_id FROM items WHERE id = ?`, f.itemID).Scan(&categoryID)
	muffin, _ := db.CreateItem(f.db, categoryID, "Muffin", nil, 300, "USD", nil, nil, true, false, 1)
	f.add(t, muffin.ID, 1)

	// cart_line_items.item_id has ON DELETE CASCADE, so a normal delete would
	// remove the cart line too. To simulate a catalog row that vanished out from
	// under a cart (e.g. legacy data or a future schema without the FK), delete
	// the item on a dedicated connection with foreign keys switched off.
	ctx := context.Background()
	conn, err := f.db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		t.Fatalf("pragma off: %v", err)
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM items WHERE id = ?`, f.itemID); err != nil {
		t.Fatalf("delete item: %v", err)
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM modifiers WHERE id = ?`, f.largeID); err != nil {
		t.Fatalf("delete modifier: %v", err)
	}
	// Restore FKs before handing the connection back to the pool.
	conn.ExecContext(ctx, `PRAGMA foreign_keys=ON`)
	conn.Close()

	cart := f.get(t) // fails the test on anything other than 200

	if len(cart.LineItems) != 2 {
		t.Fatalf("deleted-item line should still be returned; got %d lines", len(cart.LineItems))
	}
	gone := cart.LineItems[0]
	if gone.IsAvailable {
		t.Errorf("expected isAvailable=false for deleted item")
	}
	if gone.ItemName != "Unavailable item" || gone.UnitPriceMinorUnits != 0 || gone.LineTotalMinorUnits != 0 {
		t.Errorf("unexpected deleted-item placeholders: %+v", gone)
	}
	if gone.CurrencyCode != "USD" {
		t.Errorf("deleted-item line should use cart currency, got %q", gone.CurrencyCode)
	}
	if len(gone.Modifiers) != 1 || gone.Modifiers[0].Name != "Unavailable option" || gone.Modifiers[0].PriceDeltaMinorUnits != 0 {
		t.Errorf("unexpected deleted-modifier placeholders: %+v", gone.Modifiers)
	}

	if cart.SubtotalMinorUnits != 300 {
		t.Errorf("subtotal should only include the muffin (300), got %d", cart.SubtotalMinorUnits)
	}
	if cart.ItemCount != 3 {
		t.Errorf("itemCount should include unavailable lines (3), got %d", cart.ItemCount)
	}
}

func TestGetCart_SoldOutItemKeepsPriceButLeavesSubtotal(t *testing.T) {
	f := newCartFixture(t)
	f.add(t, f.itemID, 2)
	mustExec(t, f.db, `UPDATE items SET is_sold_out = 1 WHERE id = ?`, f.itemID)

	cart := f.get(t)
	li := cart.LineItems[0]
	if li.IsAvailable {
		t.Errorf("sold-out item should be unavailable")
	}
	if li.ItemName != "Latte" || li.LineTotalMinorUnits != 900 {
		t.Errorf("unavailable-but-existing item should keep name and total: %+v", li)
	}
	if cart.SubtotalMinorUnits != 0 || cart.ItemCount != 2 {
		t.Errorf("expected subtotal 0 / itemCount 2, got %d / %d", cart.SubtotalMinorUnits, cart.ItemCount)
	}
}

func TestGetCart_UnavailableModifierMakesLineUnavailable(t *testing.T) {
	f := newCartFixture(t)
	f.add(t, f.itemID, 1, f.oatID)
	mustExec(t, f.db, `UPDATE modifiers SET is_available = 0 WHERE id = ?`, f.oatID)

	cart := f.get(t)
	if cart.LineItems[0].IsAvailable {
		t.Errorf("line with an unavailable modifier should be unavailable")
	}
	if cart.LineItems[0].Modifiers[0].Name != "Oat Milk" {
		t.Errorf("unavailable (not deleted) modifier should keep its real name")
	}
}

func TestNormalizeModifierIDs(t *testing.T) {
	got := normalizeModifierIDs([]string{"b", "a", "b"})
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("expected [a b], got %v", got)
	}
	if got := normalizeModifierIDs(nil); got == nil || len(got) != 0 {
		t.Errorf("nil should normalize to empty non-nil slice, got %#v", got)
	}
}

// =============================================================================
// MO-016: Merge-on-update
// =============================================================================

// update PUTs a raw JSON body to the line and returns status + decoded body.
func (f *cartFixture) update(t *testing.T, lineID, body string) (int, updateLineItemResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/x", bytes.NewBufferString(body))
	req.SetPathValue("cartId", f.cartID)
	req.SetPathValue("lineItemId", lineID)
	w := httptest.NewRecorder()
	f.h.HandleUpdateLineItem(w, req)
	var resp updateLineItemResponse
	json.NewDecoder(bytes.NewReader(w.Body.Bytes())).Decode(&resp)
	if w.Code != http.StatusOK {
		t.Logf("PUT body: %s", w.Body.String())
	}
	return w.Code, resp
}

// modsJSON builds a `"modifiers": [...]` body fragment.
func modsJSON(ids ...string) string {
	mods := make([]map[string]string, 0, len(ids))
	for _, id := range ids {
		mods = append(mods, map[string]string{"modifierId": id})
	}
	b, _ := json.Marshal(mods)
	return string(b)
}

func TestUpdateLineItem_EditToMatchMerges(t *testing.T) {
	f := newCartFixture(t)
	_, large := f.add(t, f.itemID, 2, f.largeID) // survivor (older)
	_, oat := f.add(t, f.itemID, 1, f.oatID)     // will be edited to Large

	code, resp := f.update(t, oat.ID, `{"quantity": 3, "modifiers": `+modsJSON(f.largeID)+`}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	// Response is the surviving line and says so.
	if resp.ID != large.ID || resp.MergedIntoLineItemID != large.ID {
		t.Errorf("expected survivor %s with mergedIntoLineItemId, got id=%s merged=%q", large.ID, resp.ID, resp.MergedIntoLineItemID)
	}
	if resp.Quantity != 5 { // 2 + new quantity 3
		t.Errorf("expected summed quantity 5, got %d", resp.Quantity)
	}
	// (450 + 100) * 5 = 2750 — response is enriched.
	if resp.LineTotalMinorUnits != 2750 || resp.ItemName != "Latte" {
		t.Errorf("merged response not enriched: %+v", resp.cartLineItemResp)
	}

	cart := f.get(t)
	if len(cart.LineItems) != 1 || cart.LineItems[0].ID != large.ID || cart.LineItems[0].Quantity != 5 {
		t.Fatalf("expected one line %s qty 5, got %+v", large.ID, cart.LineItems)
	}
	// Edited row's modifiers are gone too (no orphans).
	var n int
	f.db.QueryRow(`SELECT COUNT(*) FROM cart_line_item_modifiers WHERE cart_line_item_id = ?`, oat.ID).Scan(&n)
	if n != 0 {
		t.Errorf("expected edited line's modifiers deleted, found %d", n)
	}
}

func TestUpdateLineItem_ModifierOrderDoesNotMatterForMerge(t *testing.T) {
	f := newCartFixture(t)
	_, both := f.add(t, f.itemID, 1, f.largeID, f.oatID)
	_, plain := f.add(t, f.itemID, 1)

	// Reversed order + a duplicate still equals {Large, Oat}.
	code, resp := f.update(t, plain.ID, `{"quantity": 2, "modifiers": `+modsJSON(f.oatID, f.largeID, f.oatID)+`}`)
	if code != http.StatusOK || resp.ID != both.ID || resp.Quantity != 3 || resp.MergedIntoLineItemID == "" {
		t.Fatalf("expected merge into %s qty 3, got %d %+v", both.ID, code, resp)
	}
	if got := len(f.get(t).LineItems); got != 1 {
		t.Errorf("expected 1 line, got %d", got)
	}
}

func TestUpdateLineItem_UniqueModifierSetDoesNotMerge(t *testing.T) {
	f := newCartFixture(t)
	f.add(t, f.itemID, 1, f.largeID)
	_, oat := f.add(t, f.itemID, 1, f.oatID)

	// {Large, Oat} matches neither existing line.
	code, resp := f.update(t, oat.ID, `{"quantity": 4, "modifiers": `+modsJSON(f.largeID, f.oatID)+`}`)
	if code != http.StatusOK || resp.ID != oat.ID || resp.Quantity != 4 || resp.MergedIntoLineItemID != "" {
		t.Fatalf("expected in-place update of %s, got %d %+v", oat.ID, code, resp)
	}
	if len(resp.Modifiers) != 2 {
		t.Errorf("expected 2 modifiers after update, got %+v", resp.Modifiers)
	}
	if got := len(f.get(t).LineItems); got != 2 {
		t.Errorf("expected 2 lines, got %d", got)
	}
}

func TestUpdateLineItem_QuantityOnlyNeverMerges(t *testing.T) {
	f := newCartFixture(t)
	_, a := f.add(t, f.itemID, 1, f.largeID)

	// Simulate legacy duplicate data: a second identical line inserted directly
	// (POST would have merged it). A quantity-only edit must still not fold them.
	mustExec(t, f.db, `INSERT INTO cart_line_items (id, cart_id, item_id, quantity, created_at, updated_at)
		VALUES ('dup-line', ?, ?, 1, datetime('now'), datetime('now'))`, f.cartID, f.itemID)
	mustExec(t, f.db, `INSERT INTO cart_line_item_modifiers (id, cart_line_item_id, modifier_id)
		VALUES ('dup-mod', 'dup-line', ?)`, f.largeID)

	// 1) modifiers omitted entirely → keep current modifiers, no merge.
	code, resp := f.update(t, a.ID, `{"quantity": 4}`)
	if code != http.StatusOK || resp.ID != a.ID || resp.Quantity != 4 || resp.MergedIntoLineItemID != "" {
		t.Fatalf("omitted modifiers: expected in-place update, got %d %+v", code, resp)
	}
	if len(resp.Modifiers) != 1 || resp.Modifiers[0].ModifierID != f.largeID {
		t.Errorf("omitted modifiers should keep Large, got %+v", resp.Modifiers)
	}

	// 2) same modifier set resent → still a quantity-only edit, no merge.
	code, resp = f.update(t, a.ID, `{"quantity": 6, "modifiers": `+modsJSON(f.largeID)+`}`)
	if code != http.StatusOK || resp.ID != a.ID || resp.Quantity != 6 || resp.MergedIntoLineItemID != "" {
		t.Fatalf("same modifiers: expected in-place update, got %d %+v", code, resp)
	}
	if got := len(f.get(t).LineItems); got != 2 {
		t.Errorf("expected both lines to remain, got %d", got)
	}
}

func TestUpdateLineItem_MergeIsAtomicOnError(t *testing.T) {
	f := newCartFixture(t)
	_, large := f.add(t, f.itemID, 2, f.largeID)
	_, oat := f.add(t, f.itemID, 1, f.oatID)

	// Make the final DELETE of the edited line fail, AFTER the survivor's
	// quantity has already been bumped inside the transaction.
	mustExec(t, f.db, `CREATE TRIGGER fail_line_delete BEFORE DELETE ON cart_line_items
		BEGIN SELECT RAISE(ABORT, 'boom'); END`)

	code, _ := f.update(t, oat.ID, `{"quantity": 3, "modifiers": `+modsJSON(f.largeID)+`}`)
	if code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", code)
	}

	// Nothing changed: survivor still qty 2, edited line still exists with Oat.
	cart := f.get(t)
	if len(cart.LineItems) != 2 {
		t.Fatalf("expected 2 lines after rollback, got %+v", cart.LineItems)
	}
	for _, li := range cart.LineItems {
		switch li.ID {
		case large.ID:
			if li.Quantity != 2 {
				t.Errorf("survivor quantity changed despite rollback: %d", li.Quantity)
			}
		case oat.ID:
			if li.Quantity != 1 || len(li.Modifiers) != 1 || li.Modifiers[0].ModifierID != f.oatID {
				t.Errorf("edited line changed despite rollback: %+v", li)
			}
		}
	}
}

func TestUpdateLineItem_LineFromOtherCartIs404(t *testing.T) {
	f := newCartFixture(t)
	_, li := f.add(t, f.itemID, 1)
	req := httptest.NewRequest(http.MethodPut, "/x", bytes.NewBufferString(`{"quantity": 2}`))
	req.SetPathValue("cartId", "some-other-cart")
	req.SetPathValue("lineItemId", li.ID)
	w := httptest.NewRecorder()
	f.h.HandleUpdateLineItem(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", w.Code)
	}
}
