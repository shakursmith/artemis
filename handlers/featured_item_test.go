package handlers

// Tests for the featured-item endpoints and the welcomeMessage/featuredItem
// fields on shop-config.
//
//   GET /api/business/{id}/featured-item  → current item + candidates
//   PUT /api/business/{id}/featured-item  → set or clear
//   GET /api/shop-config/{locationId}     → includes welcomeMessage + featuredItem

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/pantheon/artemis/db"
)

// fiSeedItem creates business → menu → category → item and returns the
// business and item. Mirrors the real seasonal drink the feature was built for.
func fiSeedItem(t *testing.T, database *sql.DB, businessName string) (*db.Business, *db.Item) {
	t.Helper()
	business, err := db.CreateBusiness(database, businessName, nil)
	if err != nil {
		t.Fatalf("create business: %v", err)
	}
	menu, err := db.CreateProductMenu(database, business.ID, "Drinks", nil, true, 0)
	if err != nil {
		t.Fatalf("create menu: %v", err)
	}
	cat, err := db.CreateCategory(database, menu.ID, "Seasonal", nil, true, 0)
	if err != nil {
		t.Fatalf("create category: %v", err)
	}
	desc := "Honey rosemary latte"
	item, err := db.CreateItem(database, cat.ID, "November Kiss", &desc, 600, "USD", nil, nil, true, false, 0)
	if err != nil {
		t.Fatalf("create item: %v", err)
	}
	return business, item
}

// fiDo runs a featured-item request against the handler and decodes the body.
func fiDo(t *testing.T, h *BusinessHandler, method, businessID, body string) (int, featuredItemResponse) {
	t.Helper()
	req := httptest.NewRequest(method, "/api/business/"+businessID+"/featured-item", bytes.NewBufferString(body))
	req.SetPathValue("id", businessID)
	w := httptest.NewRecorder()
	if method == http.MethodGet {
		h.HandleGetFeaturedItem(w, req)
	} else {
		h.HandleSetFeaturedItem(w, req)
	}
	var resp featuredItemResponse
	_ = json.NewDecoder(w.Body).Decode(&resp)
	return w.Code, resp
}

func TestFeaturedItem_GetListsCandidatesWithNoneSelected(t *testing.T) {
	h, database := setupTestBusinessHandler(t)
	business, item := fiSeedItem(t, database, "Cafe 903")

	code, resp := fiDo(t, h, http.MethodGet, business.ID, "")
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if resp.FeaturedItemID != nil || resp.FeaturedItem != nil {
		t.Errorf("expected no featured item, got %v", resp.FeaturedItemID)
	}
	if len(resp.Candidates) != 1 || resp.Candidates[0].ID != item.ID {
		t.Fatalf("expected the one item as a candidate, got %+v", resp.Candidates)
	}
	if resp.Candidates[0].MenuName != "Drinks" || resp.Candidates[0].CategoryName != "Seasonal" {
		t.Errorf("expected menu/category names, got %+v", resp.Candidates[0])
	}
}

func TestFeaturedItem_SetAndClear(t *testing.T) {
	h, database := setupTestBusinessHandler(t)
	business, item := fiSeedItem(t, database, "Cafe 903")

	code, resp := fiDo(t, h, http.MethodPut, business.ID, `{"itemId":"`+item.ID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("set: expected 200, got %d", code)
	}
	if resp.FeaturedItem == nil || resp.FeaturedItem.Name != "November Kiss" {
		t.Fatalf("expected November Kiss featured, got %+v", resp.FeaturedItem)
	}

	code, resp = fiDo(t, h, http.MethodPut, business.ID, `{"itemId":null}`)
	if code != http.StatusOK {
		t.Fatalf("clear: expected 200, got %d", code)
	}
	if resp.FeaturedItem != nil {
		t.Errorf("expected featured item cleared, got %+v", resp.FeaturedItem)
	}
}

// Saving the business info form (full-replace PUT /business/{id}) must not
// wipe the featured item. This is why it has its own endpoint.
func TestFeaturedItem_SurvivesBusinessUpdate(t *testing.T) {
	h, database := setupTestBusinessHandler(t)
	business, item := fiSeedItem(t, database, "Cafe 903")
	fiDo(t, h, http.MethodPut, business.ID, `{"itemId":"`+item.ID+`"}`)

	req := httptest.NewRequest(http.MethodPut, "/api/business/"+business.ID,
		bytes.NewBufferString(`{"name":"Cafe 903","welcomeMessage":"Hi [name]!"}`))
	req.SetPathValue("id", business.ID)
	w := httptest.NewRecorder()
	h.HandleUpdateBusiness(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("update: expected 200, got %d", w.Code)
	}

	_, resp := fiDo(t, h, http.MethodGet, business.ID, "")
	if resp.FeaturedItemID == nil || *resp.FeaturedItemID != item.ID {
		t.Errorf("expected featured item to survive business update, got %v", resp.FeaturedItemID)
	}
}

func TestFeaturedItem_RejectsOtherBusinessItem(t *testing.T) {
	h, database := setupTestBusinessHandler(t)
	business, _ := fiSeedItem(t, database, "Cafe 903")
	_, otherItem := fiSeedItem(t, database, "Other Cafe")

	code, _ := fiDo(t, h, http.MethodPut, business.ID, `{"itemId":"`+otherItem.ID+`"}`)
	if code != http.StatusBadRequest {
		t.Errorf("expected 400 for another business's item, got %d", code)
	}
}

func TestFeaturedItem_UnknownBusiness(t *testing.T) {
	h, _ := setupTestBusinessHandler(t)
	code, _ := fiDo(t, h, http.MethodGet, "nope", "")
	if code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", code)
	}
	code, _ = fiDo(t, h, http.MethodPut, "nope", `{"itemId":null}`)
	if code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", code)
	}
}

// A deleted item reads as "no featured item" instead of a dangling ID.
func TestFeaturedItem_DeletedItemReadsAsNone(t *testing.T) {
	h, database := setupTestBusinessHandler(t)
	business, item := fiSeedItem(t, database, "Cafe 903")
	fiDo(t, h, http.MethodPut, business.ID, `{"itemId":"`+item.ID+`"}`)

	if _, err := database.Exec("DELETE FROM items WHERE id = ?", item.ID); err != nil {
		t.Fatalf("delete item: %v", err)
	}

	_, resp := fiDo(t, h, http.MethodGet, business.ID, "")
	if resp.FeaturedItemID != nil || resp.FeaturedItem != nil {
		t.Errorf("expected no featured item after delete, got %v", resp.FeaturedItemID)
	}
}

// shop-config carries the raw welcome message (placeholders intact; the
// client fills them in) and the featured item.
func TestShopConfig_IncludesWelcomeMessageAndFeaturedItem(t *testing.T) {
	h, database := setupTestBusinessHandler(t)
	business, item := fiSeedItem(t, database, "Cafe 903")
	location, err := db.CreateLocation(database, business.ID, "Main", nil)
	if err != nil {
		t.Fatalf("create location: %v", err)
	}
	msg := "Thanks for stopping by [name]! Try [featured menu item]."
	if _, err := db.UpdateBusiness(database, business.ID, business.Name, nil, &msg, nil, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("set welcome: %v", err)
	}
	fiDo(t, h, http.MethodPut, business.ID, `{"itemId":"`+item.ID+`"}`)

	config, err := db.GetShopConfig(database, location.ID, nil)
	if err != nil {
		t.Fatalf("shop config: %v", err)
	}
	if config.WelcomeMessage == nil || *config.WelcomeMessage != msg {
		t.Errorf("expected raw welcome message, got %v", config.WelcomeMessage)
	}
	if config.FeaturedItem == nil || config.FeaturedItem.Name != "November Kiss" {
		t.Errorf("expected November Kiss, got %+v", config.FeaturedItem)
	}
}
