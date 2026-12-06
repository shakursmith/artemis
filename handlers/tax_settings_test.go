package handlers

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/pantheon/artemis/db"
)

// newTaxTestDB opens a private shared-cache in-memory DB named after the test,
// so tests never see each other's rows.
func newTaxTestDB(t *testing.T) *sql.DB {
	t.Helper()
	name := regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(t.Name(), "_")
	database, err := db.InitDB("file:" + name + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("init test DB: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	return database
}

// newTaxTestLocation creates a business + location. New locations have no
// tax rate (NULL) until one is set.
func newTaxTestLocation(t *testing.T, database *sql.DB) (businessID, locationID string) {
	t.Helper()
	business, err := db.CreateBusiness(database, "Tax Test Café", nil)
	if err != nil {
		t.Fatalf("create business: %v", err)
	}
	loc, err := db.CreateLocation(database, business.ID, "Main St", nil)
	if err != nil {
		t.Fatalf("create location: %v", err)
	}
	return business.ID, loc.ID
}

func doTaxSettings(t *testing.T, h *TaxSettingsHandler, method, locationID, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, "/api/location/"+locationID+"/tax-settings", bytes.NewBufferString(body))
	req.SetPathValue("id", locationID)
	w := httptest.NewRecorder()
	if method == http.MethodGet {
		h.HandleGetTaxSettings(w, req)
	} else {
		h.HandleUpdateTaxSettings(w, req)
	}
	var out map[string]any
	json.NewDecoder(w.Body).Decode(&out)
	return w.Code, out
}

func TestTaxSettings_NewLocationIsNotConfigured(t *testing.T) {
	database := newTaxTestDB(t)
	_, locID := newTaxTestLocation(t, database)
	h := NewTaxSettingsHandler(database, "manual")

	code, body := doTaxSettings(t, h, http.MethodGet, locID, "")
	if code != http.StatusOK {
		t.Fatalf("status %d: %v", code, body)
	}
	if body["taxRatePercent"] != nil {
		t.Errorf("taxRatePercent = %v, want null for a new location", body["taxRatePercent"])
	}
	if body["groceryTaxRatePercent"] != float64(0) || body["taxIncludedInPrices"] != false {
		t.Errorf("unexpected defaults: %v", body)
	}
	if body["taxProvider"] != "manual" || body["locationId"] != locID {
		t.Errorf("unexpected body: %v", body)
	}
	if body["updatedAt"] != nil {
		t.Errorf("updatedAt = %v, want null before any update", body["updatedAt"])
	}
}

func TestTaxSettings_PutThenGet(t *testing.T) {
	database := newTaxTestDB(t)
	_, locID := newTaxTestLocation(t, database)
	h := NewTaxSettingsHandler(database, "stripe")

	code, body := doTaxSettings(t, h, http.MethodPut, locID, `{"taxRatePercent":10.25,"groceryTaxRatePercent":2.5,"taxIncludedInPrices":false}`)
	if code != http.StatusOK {
		t.Fatalf("PUT status %d: %v", code, body)
	}
	if body["taxRatePercent"] != 10.25 || body["groceryTaxRatePercent"] != 2.5 {
		t.Errorf("PUT response = %v", body)
	}
	if body["taxProvider"] != "stripe" {
		t.Errorf("taxProvider = %v, want the configured provider", body["taxProvider"])
	}
	if s, _ := body["updatedAt"].(string); s == "" {
		t.Errorf("updatedAt should be set after PUT: %v", body)
	}

	// Stored as integer milli-percent.
	var rate, grocery int
	database.QueryRow(`SELECT tax_rate_milli_percent, grocery_tax_rate_milli_percent FROM locations WHERE id = ?`, locID).Scan(&rate, &grocery)
	if rate != 10250 || grocery != 2500 {
		t.Errorf("stored rates = %d / %d, want 10250 / 2500", rate, grocery)
	}

	_, got := doTaxSettings(t, h, http.MethodGet, locID, "")
	if got["taxRatePercent"] != 10.25 {
		t.Errorf("GET after PUT = %v", got)
	}
}

func TestTaxSettings_GroceryOmittedResetsToZero(t *testing.T) {
	database := newTaxTestDB(t)
	_, locID := newTaxTestLocation(t, database)
	h := NewTaxSettingsHandler(database, "manual")

	doTaxSettings(t, h, http.MethodPut, locID, `{"taxRatePercent":9.5,"groceryTaxRatePercent":3}`)
	code, body := doTaxSettings(t, h, http.MethodPut, locID, `{"taxRatePercent":9.5}`)
	if code != http.StatusOK || body["groceryTaxRatePercent"] != float64(0) {
		t.Fatalf("PUT replaces settings; omitted grocery rate should be 0, got %d %v", code, body)
	}
}

func TestTaxSettings_Validation(t *testing.T) {
	database := newTaxTestDB(t)
	_, locID := newTaxTestLocation(t, database)
	h := NewTaxSettingsHandler(database, "manual")

	cases := []struct {
		name, body, wantMsg string
	}{
		{"missing rate", `{"groceryTaxRatePercent":0}`, "taxRatePercent is required"},
		{"null rate", `{"taxRatePercent":null}`, "taxRatePercent is required"},
		{"negative", `{"taxRatePercent":-1}`, "taxRatePercent must be between 0 and 20"},
		{"too high", `{"taxRatePercent":20.5}`, "taxRatePercent must be between 0 and 20"},
		{"too precise", `{"taxRatePercent":9.1234}`, "taxRatePercent may have at most 3 decimal places"},
		{"grocery too high", `{"taxRatePercent":9.5,"groceryTaxRatePercent":21}`, "groceryTaxRatePercent must be between 0 and 20"},
		{"inclusive pricing", `{"taxRatePercent":9.5,"taxIncludedInPrices":true}`, "taxIncludedInPrices is not supported yet"},
		{"not a number", `{"taxRatePercent":"9.5"}`, "Invalid request body"},
		{"malformed", `{`, "Invalid request body"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, body := doTaxSettings(t, h, http.MethodPut, locID, c.body)
			if code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %v", code, body)
			}
			if msg, _ := body["error"].(string); !strings.Contains(msg, c.wantMsg) {
				t.Errorf("error = %q, want %q", msg, c.wantMsg)
			}
		})
	}

	// Nothing was written by the rejected requests.
	_, body := doTaxSettings(t, h, http.MethodGet, locID, "")
	if body["taxRatePercent"] != nil {
		t.Errorf("rejected PUTs must not change settings: %v", body)
	}
}

func TestTaxSettings_UnknownLocation(t *testing.T) {
	database := newTaxTestDB(t)
	h := NewTaxSettingsHandler(database, "manual")
	if code, _ := doTaxSettings(t, h, http.MethodGet, "nope", ""); code != http.StatusNotFound {
		t.Errorf("GET status %d, want 404", code)
	}
	if code, _ := doTaxSettings(t, h, http.MethodPut, "nope", `{"taxRatePercent":9.5}`); code != http.StatusNotFound {
		t.Errorf("PUT status %d, want 404", code)
	}
}
