package handlers

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pantheon/artemis/db"
)

// =============================================================================
// Fixtures
// =============================================================================

// workedNow is the contract's worked-example clock: 12:21 PST on 2026-12-05.
var workedNow = time.Date(2026, 12, 5, 20, 21, 0, 0, time.UTC)

// pickupFixture is a shop in America/Los_Angeles open 07:00–17:00 daily with
// the contract's worked-example cart: Latte (prep 5) × 2 + Sandwich (15) × 1.
type pickupFixture struct {
	db         *sql.DB
	pickup     *PickupHandler
	orders     *OrderHandler
	businessID string
	locationID string
	cartID     string
	latteID    string
	sandwichID string
}

// newPickupDB opens an isolated in-memory DB (a shared-cache name unique to
// the test, so every pooled connection sees the same data but tests don't
// leak into each other).
func newPickupDB(t *testing.T) *sql.DB {
	t.Helper()
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	database, err := db.InitDB(fmt.Sprintf("file:pickup_%s?mode=memory&cache=shared", name))
	if err != nil {
		t.Fatalf("Failed to init test DB: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	return database
}

func setupPickupFixture(t *testing.T) *pickupFixture {
	t.Helper()
	database := newPickupDB(t)
	f := &pickupFixture{db: database}

	f.pickup = NewPickupHandler(database)
	f.pickup.Now = func() time.Time { return workedNow }
	f.orders = NewOrderHandler(database)
	f.orders.now = func() time.Time { return workedNow }

	customer, _ := db.CreateCustomer(database, "Pat")
	business, _ := db.CreateBusiness(database, "Pickup Cafe", nil)
	location, _ := db.CreateLocation(database, business.ID, "Main", nil)
	f.businessID, f.locationID = business.ID, location.ID

	tz := "America/Los_Angeles"
	hours := `{"monday":{"ranges":[{"open":"07:00","close":"17:00"}]},"tuesday":{"ranges":[{"open":"07:00","close":"17:00"}]},` +
		`"wednesday":{"ranges":[{"open":"07:00","close":"17:00"}]},"thursday":{"ranges":[{"open":"07:00","close":"17:00"}]},` +
		`"friday":{"ranges":[{"open":"07:00","close":"17:00"}]},"saturday":{"ranges":[{"open":"07:00","close":"17:00"}]},` +
		`"sunday":{"ranges":[{"open":"07:00","close":"17:00"}]}}`
	if _, err := db.UpdateLocation(database, location.ID, "Main", nil, nil, nil, nil, nil, nil, nil, nil, &tz, &hours, nil); err != nil {
		t.Fatalf("UpdateLocation: %v", err)
	}
	// MO-019: order creation prices the cart through the tax provider, which
	// refuses (502 TAX_UNAVAILABLE) when the location has no rate configured.
	if _, err := database.Exec(`UPDATE locations SET tax_rate_milli_percent = 9000 WHERE id = ?`, location.ID); err != nil {
		t.Fatalf("set tax rate: %v", err)
	}

	menu, _ := db.CreateProductMenu(database, business.ID, "Menu", nil, true, 0)
	category, _ := db.CreateCategory(database, menu.ID, "All", nil, true, 0)
	latte, _ := db.CreateItem(database, category.ID, "Latte", nil, 500, "USD", nil, nil, true, false, 0)
	sandwich, _ := db.CreateItem(database, category.ID, "Sandwich", nil, 1100, "USD", nil, nil, true, false, 1)
	if err := db.SetItemPrepTime(database, latte.ID, 5); err != nil {
		t.Fatal(err)
	}
	if err := db.SetItemPrepTime(database, sandwich.ID, 15); err != nil {
		t.Fatal(err)
	}
	f.latteID, f.sandwichID = latte.ID, sandwich.ID

	carts := NewCartHandler(database)
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.SetPathValue("customerId", customer.ID)
	req.SetPathValue("businessId", business.ID)
	w := httptest.NewRecorder()
	carts.HandleCreateOrGetCart(w, req)
	var cart cartWithItemsResponse
	json.NewDecoder(w.Body).Decode(&cart)
	f.cartID = cart.ID

	f.addLine(t, latte.ID, 2)
	f.addLine(t, sandwich.ID, 1)
	return f
}

func (f *pickupFixture) addLine(t *testing.T, itemID string, qty int) {
	t.Helper()
	body := fmt.Sprintf(`{"itemId":%q,"quantity":%d,"modifiers":[]}`, itemID, qty)
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
	req.SetPathValue("cartId", f.cartID)
	w := httptest.NewRecorder()
	NewCartHandler(f.db).HandleAddLineItem(w, req)
	if w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("add line: %d %s", w.Code, w.Body.String())
	}
}

func (f *pickupFixture) putSettings(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/", bytes.NewBufferString(body))
	req.SetPathValue("locationId", f.locationID)
	w := httptest.NewRecorder()
	f.pickup.HandleUpdatePickupSettings(w, req)
	return w
}

func (f *pickupFixture) getEstimate(t *testing.T, cartID, locationID string) *httptest.ResponseRecorder {
	t.Helper()
	url := "/api/cart/" + cartID + "/pickup-estimate"
	if locationID != "" {
		url += "?locationId=" + locationID
	}
	req := httptest.NewRequest(http.MethodGet, url, nil)
	req.SetPathValue("cartId", cartID)
	w := httptest.NewRecorder()
	f.pickup.HandleGetPickupEstimate(w, req)
	return w
}

func (f *pickupFixture) createOrder(t *testing.T, orderType, pickupTime string) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]string{"cartId": f.cartID, "locationId": f.locationID, "orderType": orderType, "paymentProvider": "stub"}
	if pickupTime != "" {
		body["requestedPickupTime"] = pickupTime
	}
	b, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	f.orders.HandleCreateOrder(w, httptest.NewRequest(http.MethodPost, "/api/orders", bytes.NewBuffer(b)))
	return w
}

// decodeMap decodes a JSON object response into a generic map so tests can
// check that nullable keys are present (and null), not just zero-valued.
func decodeMap(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return m
}

// =============================================================================
// Pickup settings
// =============================================================================

func TestPickupSettings_GetDefaults(t *testing.T) {
	f := setupPickupFixture(t)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.SetPathValue("locationId", f.locationID)
	w := httptest.NewRecorder()
	f.pickup.HandleGetPickupSettings(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	m := decodeMap(t, w)
	if m["locationId"] != f.locationID || m["busyModeEnabled"] != false || m["busyBufferMinutes"] != float64(10) || m["isPaused"] != false {
		t.Errorf("unexpected defaults: %v", m)
	}
	if v, ok := m["pickupPausedUntil"]; !ok || v != nil {
		t.Errorf("pickupPausedUntil should be present and null, got %v (present=%v)", v, ok)
	}
}

func TestPickupSettings_NotFound(t *testing.T) {
	f := setupPickupFixture(t)
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		req := httptest.NewRequest(method, "/", bytes.NewBufferString(`{"busyModeEnabled":false,"busyBufferMinutes":10,"pickupPausedUntil":null}`))
		req.SetPathValue("locationId", "nope")
		w := httptest.NewRecorder()
		if method == http.MethodGet {
			f.pickup.HandleGetPickupSettings(w, req)
		} else {
			f.pickup.HandleUpdatePickupSettings(w, req)
		}
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", method, w.Code)
		}
	}
}

func TestPickupSettings_PutValidation(t *testing.T) {
	f := setupPickupFixture(t)
	tests := []struct {
		name, body, wantErr string
	}{
		{"invalid JSON", `{`, "Invalid request body"},
		{"missing busyModeEnabled", `{"busyBufferMinutes":10,"pickupPausedUntil":null}`, "busyModeEnabled is required"},
		{"missing buffer", `{"busyModeEnabled":true,"pickupPausedUntil":null}`, "busyBufferMinutes is required"},
		{"missing pause (null must be explicit)", `{"busyModeEnabled":true,"busyBufferMinutes":10}`, "pickupPausedUntil is required"},
		{"busy not a bool", `{"busyModeEnabled":"yes","busyBufferMinutes":10,"pickupPausedUntil":null}`, "busyModeEnabled must be a boolean"},
		{"buffer not a step of 5", `{"busyModeEnabled":true,"busyBufferMinutes":12,"pickupPausedUntil":null}`, "busyBufferMinutes must be between 0 and 60 in steps of 5"},
		{"buffer above 60", `{"busyModeEnabled":true,"busyBufferMinutes":65,"pickupPausedUntil":null}`, "busyBufferMinutes must be between 0 and 60 in steps of 5"},
		{"buffer negative", `{"busyModeEnabled":true,"busyBufferMinutes":-5,"pickupPausedUntil":null}`, "busyBufferMinutes must be between 0 and 60 in steps of 5"},
		{"buffer fractional", `{"busyModeEnabled":true,"busyBufferMinutes":7.5,"pickupPausedUntil":null}`, "busyBufferMinutes must be between 0 and 60 in steps of 5"},
		{"pause not RFC 3339", `{"busyModeEnabled":true,"busyBufferMinutes":10,"pickupPausedUntil":"tomorrow"}`, "pickupPausedUntil must be an RFC 3339 timestamp or null"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := f.putSettings(t, tt.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", w.Code, w.Body.String())
			}
			if got := decodeMap(t, w)["error"]; got != tt.wantErr {
				t.Errorf("error = %q, want %q", got, tt.wantErr)
			}
		})
	}
}

func TestPickupSettings_PutRoundTrip(t *testing.T) {
	f := setupPickupFixture(t)

	// Boundary values 0 and 60 are accepted.
	for _, buf := range []int{0, 60} {
		if w := f.putSettings(t, fmt.Sprintf(`{"busyModeEnabled":true,"busyBufferMinutes":%d,"pickupPausedUntil":null}`, buf)); w.Code != http.StatusOK {
			t.Errorf("buffer %d: status %d %s", buf, w.Code, w.Body.String())
		}
	}

	// Pause with an offset timestamp → stored and returned in UTC, isPaused true.
	w := f.putSettings(t, `{"busyModeEnabled":true,"busyBufferMinutes":15,"pickupPausedUntil":"2026-12-05T12:51:00-08:00"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	m := decodeMap(t, w)
	if m["busyModeEnabled"] != true || m["busyBufferMinutes"] != float64(15) || m["pickupPausedUntil"] != "2026-12-05T20:51:00Z" || m["isPaused"] != true {
		t.Errorf("unexpected response: %v", m)
	}

	// A past pause is accepted and stored, but isPaused is false.
	w = f.putSettings(t, `{"busyModeEnabled":false,"busyBufferMinutes":15,"pickupPausedUntil":"2026-12-05T20:00:00Z"}`)
	m = decodeMap(t, w)
	if w.Code != http.StatusOK || m["pickupPausedUntil"] != "2026-12-05T20:00:00Z" || m["isPaused"] != false {
		t.Errorf("past pause: %d %v", w.Code, m)
	}

	// Resume with null.
	w = f.putSettings(t, `{"busyModeEnabled":false,"busyBufferMinutes":15,"pickupPausedUntil":null}`)
	if m = decodeMap(t, w); m["pickupPausedUntil"] != nil || m["isPaused"] != false {
		t.Errorf("resume: %v", m)
	}
}

func TestPickupSettings_InShopConfig(t *testing.T) {
	f := setupPickupFixture(t)
	f.putSettings(t, `{"busyModeEnabled":true,"busyBufferMinutes":20,"pickupPausedUntil":null}`)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.SetPathValue("locationId", f.locationID)
	w := httptest.NewRecorder()
	NewShopConfigHandler(f.db).HandleGetShopConfig(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	ps, ok := decodeMap(t, w)["pickupSettings"].(map[string]any)
	if !ok {
		t.Fatalf("pickupSettings missing: %s", w.Body.String())
	}
	if ps["locationId"] != f.locationID || ps["busyModeEnabled"] != true || ps["busyBufferMinutes"] != float64(20) || ps["isPaused"] != false {
		t.Errorf("unexpected pickupSettings: %v", ps)
	}
}

// =============================================================================
// Pickup estimate endpoint
// =============================================================================

func TestPickupEstimate_WorkedExample(t *testing.T) {
	f := setupPickupFixture(t)
	w := f.getEstimate(t, f.cartID, f.locationID)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	m := decodeMap(t, w)
	want := map[string]any{
		"estimatedPrepMinutes":  float64(19),
		"busyBufferMinutes":     float64(0),
		"estimatedReadyAt":      "2026-12-05T20:40:00Z",
		"rangeLowAt":            "2026-12-05T20:40:00Z",
		"rangeHighAt":           "2026-12-05T20:50:00Z",
		"standardAvailable":     true,
		"unavailableReason":     nil,
		"pickupPausedUntil":     nil,
		"earliestScheduledSlot": "2026-12-05T20:45:00Z",
	}
	for k, v := range want {
		got, ok := m[k]
		if !ok || got != v {
			t.Errorf("%s = %v (present=%v), want %v", k, got, ok, v)
		}
	}
}

func TestPickupEstimate_BusyAndPaused(t *testing.T) {
	f := setupPickupFixture(t)

	// Busy mode adds the buffer.
	f.putSettings(t, `{"busyModeEnabled":true,"busyBufferMinutes":10,"pickupPausedUntil":null}`)
	m := decodeMap(t, f.getEstimate(t, f.cartID, f.locationID))
	if m["busyBufferMinutes"] != float64(10) || m["estimatedReadyAt"] != "2026-12-05T20:50:00Z" || m["earliestScheduledSlot"] != "2026-12-05T21:00:00Z" {
		t.Errorf("busy: %v", m)
	}

	// Paused until 13:10 PST.
	f.putSettings(t, `{"busyModeEnabled":false,"busyBufferMinutes":10,"pickupPausedUntil":"2026-12-05T21:10:00Z"}`)
	m = decodeMap(t, f.getEstimate(t, f.cartID, f.locationID))
	if m["standardAvailable"] != false || m["unavailableReason"] != "paused" ||
		m["pickupPausedUntil"] != "2026-12-05T21:10:00Z" || m["earliestScheduledSlot"] != "2026-12-05T21:15:00Z" {
		t.Errorf("paused: %v", m)
	}

	// Once the pause time passes, standard is available again.
	f.pickup.Now = func() time.Time { return time.Date(2026, 12, 5, 21, 11, 0, 0, time.UTC) }
	m = decodeMap(t, f.getEstimate(t, f.cartID, f.locationID))
	if m["standardAvailable"] != true || m["unavailableReason"] != nil || m["pickupPausedUntil"] != nil {
		t.Errorf("after pause: %v", m)
	}
}

func TestPickupEstimate_Errors(t *testing.T) {
	f := setupPickupFixture(t)

	if w := f.getEstimate(t, f.cartID, ""); w.Code != http.StatusBadRequest || decodeMap(t, w)["error"] != "locationId is required" {
		t.Errorf("missing locationId: %d %s", w.Code, w.Body.String())
	}
	if w := f.getEstimate(t, "no-such-cart", f.locationID); w.Code != http.StatusNotFound {
		t.Errorf("missing cart: %d", w.Code)
	}
	if w := f.getEstimate(t, f.cartID, "no-such-location"); w.Code != http.StatusNotFound {
		t.Errorf("missing location: %d", w.Code)
	}

	// A location of another business → 404.
	other, _ := db.CreateBusiness(f.db, "Other", nil)
	otherLoc, _ := db.CreateLocation(f.db, other.ID, "Elsewhere", nil)
	if w := f.getEstimate(t, f.cartID, otherLoc.ID); w.Code != http.StatusNotFound {
		t.Errorf("foreign location: %d", w.Code)
	}

	// Only sold-out items → 400 CART_EMPTY.
	f.db.Exec("UPDATE items SET is_sold_out = 1")
	w := f.getEstimate(t, f.cartID, f.locationID)
	if m := decodeMap(t, w); w.Code != http.StatusBadRequest || m["code"] != "CART_EMPTY" {
		t.Errorf("empty: %d %v", w.Code, m)
	}
}

func TestPickupEstimate_IgnoresUnavailableLines(t *testing.T) {
	f := setupPickupFixture(t)
	// Sandwich sold out → only the lattes count: base 5, volume 2 → prep 7.
	f.db.Exec("UPDATE items SET is_sold_out = 1 WHERE id = ?", f.sandwichID)
	m := decodeMap(t, f.getEstimate(t, f.cartID, f.locationID))
	if m["estimatedPrepMinutes"] != float64(7) {
		t.Errorf("prep = %v, want 7", m["estimatedPrepMinutes"])
	}
}

// =============================================================================
// Pickup slots endpoint
// =============================================================================

func TestPickupSlots(t *testing.T) {
	f := setupPickupFixture(t)
	get := func(query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/location/x/pickup-slots"+query, nil)
		req.SetPathValue("locationId", f.locationID)
		w := httptest.NewRecorder()
		f.pickup.HandleGetPickupSlots(w, req)
		return w
	}

	// With the cart: today starts at its earliest slot (12:45 PST).
	w := get("?cartId=" + f.cartID)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var resp pickupSlotsResponse
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Date != "2026-12-05" || resp.Timezone != "America/Los_Angeles" || resp.SlotMinutes != 15 {
		t.Errorf("unexpected header fields: %+v", resp)
	}
	if len(resp.Slots) == 0 || resp.Slots[0] != "2026-12-05T20:45:00Z" || resp.Slots[len(resp.Slots)-1] != "2026-12-06T00:45:00Z" {
		t.Errorf("slots = %v", resp.Slots)
	}

	// Without a cart: default 15-minute item → ready 12:40 → first slot 12:45.
	json.Unmarshal(get("?date=2026-12-05").Body.Bytes(), &resp)
	if len(resp.Slots) == 0 || resp.Slots[0] != "2026-12-05T20:45:00Z" {
		t.Errorf("default slots = %v", resp.Slots)
	}

	// A day past the 7-day window → [] (200, not an error), never null.
	w = get("?date=2026-12-20")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"slots":[]`) {
		t.Errorf("far day: %d %s", w.Code, w.Body.String())
	}

	if w := get("?date=12/05/2026"); w.Code != http.StatusBadRequest {
		t.Errorf("bad date: %d", w.Code)
	}
	if w := get("?cartId=nope"); w.Code != http.StatusNotFound {
		t.Errorf("missing cart: %d", w.Code)
	}
}

// =============================================================================
// POST /orders pickup validation
// =============================================================================

func TestCreateOrder_AsapStoresEstimatedReadyAt(t *testing.T) {
	f := setupPickupFixture(t)
	w := f.createOrder(t, "asap", "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	m := decodeMap(t, w)
	if m["estimatedReadyAt"] != "2026-12-05T20:40:00Z" {
		t.Errorf("estimatedReadyAt = %v", m["estimatedReadyAt"])
	}

	// Persisted: reading the order back returns the same value.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.SetPathValue("orderId", m["id"].(string))
	w2 := httptest.NewRecorder()
	f.orders.HandleGetOrder(w2, req)
	if got := decodeMap(t, w2)["estimatedReadyAt"]; got != "2026-12-05T20:40:00Z" {
		t.Errorf("stored estimatedReadyAt = %v", got)
	}
}

func TestCreateOrder_AsapUnavailable(t *testing.T) {
	t.Run("paused", func(t *testing.T) {
		f := setupPickupFixture(t)
		f.putSettings(t, `{"busyModeEnabled":false,"busyBufferMinutes":10,"pickupPausedUntil":"2026-12-05T21:10:00Z"}`)
		w := f.createOrder(t, "asap", "")
		m := decodeMap(t, w)
		if w.Code != http.StatusConflict || m["code"] != "PICKUP_UNAVAILABLE" || m["reason"] != "paused" ||
			m["pickupPausedUntil"] != "2026-12-05T21:10:00Z" || m["earliestScheduledSlot"] != "2026-12-05T21:15:00Z" {
			t.Errorf("paused: %d %v", w.Code, m)
		}
		// Nothing charged / cart untouched: the cart still exists.
		if _, err := NewCartHandler(f.db).getCartByID(f.cartID); err != nil {
			t.Errorf("cart should still exist: %v", err)
		}
	})

	t.Run("closed", func(t *testing.T) {
		f := setupPickupFixture(t)
		f.orders.now = func() time.Time { return time.Date(2026, 12, 5, 14, 50, 0, 0, time.UTC) } // 06:50 PST
		w := f.createOrder(t, "asap", "")
		m := decodeMap(t, w)
		if w.Code != http.StatusConflict || m["reason"] != "closed" || m["earliestScheduledSlot"] != "2026-12-05T15:30:00Z" {
			t.Errorf("closed: %d %v", w.Code, m)
		}
	})

	t.Run("closing soon", func(t *testing.T) {
		f := setupPickupFixture(t)
		f.orders.now = func() time.Time { return time.Date(2026, 12, 6, 0, 45, 0, 0, time.UTC) } // 16:45 PST
		w := f.createOrder(t, "asap", "")
		if m := decodeMap(t, w); w.Code != http.StatusConflict || m["reason"] != "closing_soon" {
			t.Errorf("closing soon: %d %v", w.Code, m)
		}
	})
}

func TestCreateOrder_OrderAheadValidation(t *testing.T) {
	tests := []struct {
		name, at, reason string
	}{
		{"off the 15-minute grid", "2026-12-05T21:05:00Z", "not_on_slot_boundary"},
		{"earlier than the earliest slot", "2026-12-05T20:30:00Z", "before_earliest_slot"},
		{"outside opening hours", "2026-12-06T02:00:00Z", "outside_opening_hours"}, // 18:00 PST
		{"more than 7 days out", "2026-12-12T21:00:00Z", "too_far_ahead"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := setupPickupFixture(t)
			w := f.createOrder(t, "order-ahead", tt.at)
			m := decodeMap(t, w)
			if w.Code != http.StatusUnprocessableEntity || m["code"] != "INVALID_PICKUP_TIME" || m["reason"] != tt.reason {
				t.Fatalf("got %d %v, want 422 %s", w.Code, m, tt.reason)
			}
			if m["earliestScheduledSlot"] != "2026-12-05T20:45:00Z" {
				t.Errorf("earliestScheduledSlot = %v", m["earliestScheduledSlot"])
			}
			if msg, _ := m["error"].(string); msg == "" {
				t.Error("expected a human-readable error message")
			}
		})
	}

	t.Run("bad format is still 400", func(t *testing.T) {
		f := setupPickupFixture(t)
		if w := f.createOrder(t, "order-ahead", "tomorrow at noon"); w.Code != http.StatusBadRequest {
			t.Errorf("status %d", w.Code)
		}
	})

	t.Run("valid slot (with offset) is accepted, estimatedReadyAt null", func(t *testing.T) {
		f := setupPickupFixture(t)
		w := f.createOrder(t, "order-ahead", "2026-12-05T13:00:00-08:00")
		if w.Code != http.StatusCreated {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		m := decodeMap(t, w)
		if v, ok := m["estimatedReadyAt"]; !ok || v != nil {
			t.Errorf("estimatedReadyAt should be present and null, got %v", v)
		}
		if m["requestedPickupTime"] != "2026-12-05T21:00:00Z" {
			t.Errorf("requestedPickupTime = %v", m["requestedPickupTime"])
		}
	})

	t.Run("order-ahead is allowed while paused if after the pause", func(t *testing.T) {
		f := setupPickupFixture(t)
		f.putSettings(t, `{"busyModeEnabled":false,"busyBufferMinutes":10,"pickupPausedUntil":"2026-12-05T21:10:00Z"}`)
		if w := f.createOrder(t, "order-ahead", "2026-12-05T21:00:00Z"); w.Code != http.StatusUnprocessableEntity {
			t.Errorf("during pause: %d", w.Code)
		}
		if w := f.createOrder(t, "order-ahead", "2026-12-05T21:15:00Z"); w.Code != http.StatusCreated {
			t.Errorf("after pause: %d %s", w.Code, w.Body.String())
		}
	})
}

// =============================================================================
// Item prep time through the product catalog API
// =============================================================================

func TestItemPrepTime_CRUD(t *testing.T) {
	database := newPickupDB(t)
	h := NewProductCatalogHandler(database)
	business, _ := db.CreateBusiness(database, "Prep Cafe", nil)
	menu, _ := db.CreateProductMenu(database, business.ID, "Menu", nil, true, 0)
	category, _ := db.CreateCategory(database, menu.ID, "All", nil, true, 0)

	create := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
		req.SetPathValue("categoryId", category.ID)
		w := httptest.NewRecorder()
		h.HandleCreateItem(w, req)
		return w
	}
	update := func(id, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/", bytes.NewBufferString(body))
		req.SetPathValue("itemId", id)
		w := httptest.NewRecorder()
		h.HandleUpdateItem(w, req)
		return w
	}

	// Omitted → default 15.
	m := decodeMap(t, create(`{"name":"Drip","priceMinorUnits":300,"currencyCode":"USD","isAvailable":true}`))
	if m["prepTimeMinutes"] != float64(15) {
		t.Errorf("default prep = %v", m["prepTimeMinutes"])
	}
	id := m["id"].(string)

	// Explicit value.
	if m := decodeMap(t, create(`{"name":"Latte","priceMinorUnits":500,"currencyCode":"USD","prepTimeMinutes":5}`)); m["prepTimeMinutes"] != float64(5) {
		t.Errorf("explicit prep = %v", m["prepTimeMinutes"])
	}

	// Out of range → 400.
	for _, v := range []int{0, 241} {
		w := create(fmt.Sprintf(`{"name":"Bad","priceMinorUnits":1,"currencyCode":"USD","prepTimeMinutes":%d}`, v))
		if w.Code != http.StatusBadRequest || decodeMap(t, w)["error"] != "prepTimeMinutes must be between 1 and 240" {
			t.Errorf("create %d: %d %s", v, w.Code, w.Body.String())
		}
		w = update(id, fmt.Sprintf(`{"name":"Drip","priceMinorUnits":300,"currencyCode":"USD","prepTimeMinutes":%d}`, v))
		if w.Code != http.StatusBadRequest {
			t.Errorf("update %d: %d", v, w.Code)
		}
	}

	// Update sets it; a later update that omits it keeps it.
	if m := decodeMap(t, update(id, `{"name":"Drip","priceMinorUnits":300,"currencyCode":"USD","prepTimeMinutes":3}`)); m["prepTimeMinutes"] != float64(3) {
		t.Errorf("updated prep = %v", m["prepTimeMinutes"])
	}
	if m := decodeMap(t, update(id, `{"name":"Drip v2","priceMinorUnits":325,"currencyCode":"USD"}`)); m["prepTimeMinutes"] != float64(3) {
		t.Errorf("omitted prep should be kept, got %v", m["prepTimeMinutes"])
	}

	// GET /item and the full menu both return it.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.SetPathValue("itemId", id)
	w := httptest.NewRecorder()
	h.HandleGetItem(w, req)
	if decodeMap(t, w)["prepTimeMinutes"] != float64(3) {
		t.Errorf("GET item: %s", w.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.SetPathValue("menuId", menu.ID)
	w = httptest.NewRecorder()
	h.HandleGetFullMenu(w, req)
	if !strings.Contains(w.Body.String(), `"prepTimeMinutes":3`) {
		t.Errorf("full menu missing prepTimeMinutes: %s", w.Body.String())
	}
}

func TestItemPrepTime_ExistingRowsDefaultTo15(t *testing.T) {
	database := newPickupDB(t)
	business, _ := db.CreateBusiness(database, "Old Cafe", nil)
	menu, _ := db.CreateProductMenu(database, business.ID, "Menu", nil, true, 0)
	category, _ := db.CreateCategory(database, menu.ID, "All", nil, true, 0)
	// An INSERT that doesn't mention the column, like rows written before
	// the migration, gets the column default.
	database.Exec(`INSERT INTO items (id, category_id, name, price_minor_units, display_order) VALUES ('legacy', ?, 'Old', 100, 0)`, category.ID)
	var prep int
	if err := database.QueryRow(`SELECT prep_time_minutes FROM items WHERE id = 'legacy'`).Scan(&prep); err != nil || prep != 15 {
		t.Errorf("prep = %d (err %v), want 15", prep, err)
	}
	// The CHECK constraint rejects out-of-range values at the DB level too.
	if err := db.SetItemPrepTime(database, "legacy", 0); err == nil {
		t.Error("expected CHECK constraint to reject 0")
	}
}

func TestItemPrepTime_BulkImport(t *testing.T) {
	database := newPickupDB(t)
	h := NewProductCatalogHandler(database)
	business, _ := db.CreateBusiness(database, "Bulk Cafe", nil)

	run := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
		req.SetPathValue("businessId", business.ID)
		w := httptest.NewRecorder()
		h.HandleBulkMenuImport(w, req)
		return w
	}

	// Out-of-range value → row error on itemPrepTimeMinutes.
	w := run(`{"menuName":"M","rows":[{"categoryName":"C","itemName":"X","itemPriceMinorUnits":100,"itemCurrencyCode":"USD","itemPrepTimeMinutes":500}]}`)
	if !strings.Contains(w.Body.String(), `"field":"itemPrepTimeMinutes"`) {
		t.Errorf("expected row error, got %d %s", w.Code, w.Body.String())
	}

	// Valid import: explicit value and default.
	w = run(`{"menuName":"M","rows":[
		{"categoryName":"C","itemName":"Sandwich","itemPriceMinorUnits":1100,"itemCurrencyCode":"USD","itemPrepTimeMinutes":12},
		{"categoryName":"C","itemName":"Cookie","itemPriceMinorUnits":200,"itemCurrencyCode":"USD"}]}`)
	if w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("import: %d %s", w.Code, w.Body.String())
	}
	for name, want := range map[string]int{"Sandwich": 12, "Cookie": 15} {
		var got int
		database.QueryRow(`SELECT prep_time_minutes FROM items WHERE name = ?`, name).Scan(&got)
		if got != want {
			t.Errorf("%s prep = %d, want %d", name, got, want)
		}
	}
}

// A rejected pickup time must be caught BEFORE the quote is claimed and
// before any payment call (supervisor note on the MO-019 merge): the
// customer is never charged, and the same quote still works on a retry with
// a valid time.
func TestCreateOrder_PickupRejectionDoesNotConsumeQuoteOrCharge(t *testing.T) {
	f := newOrderFixture(t) // MO-019 fixture: recording payment provider + real quotes
	f.addLine(t, f.latteID, 1)
	q := f.quote(t)

	// f.now is 18:00Z; 18:05Z is off the 15-minute grid, which is rejected
	// regardless of the location's hours.
	w := f.place(t, map[string]any{
		"quoteId":             q.QuoteID,
		"orderType":           "order-ahead",
		"requestedPickupTime": "2026-12-05T18:05:00Z",
	})
	expectCode(t, w, http.StatusUnprocessableEntity, "INVALID_PICKUP_TIME")
	f.expectNothingCharged(t, q.QuoteID)

	// Retrying with the same quote and an on-grid time a day out succeeds.
	w = f.place(t, map[string]any{
		"quoteId":             q.QuoteID,
		"orderType":           "order-ahead",
		"requestedPickupTime": "2026-12-06T18:00:00Z",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("retry with valid time: expected 201, got %d: %s", w.Code, w.Body.String())
	}
}
