package handlers

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pantheon/artemis/tax"
)

// =============================================================================
// Checkout price quote — POST /api/cart/{cartId}/quote
// (contracts/cart-checkout.yaml, "Checkout Price Quote")
//
// The client never calculates tax. Before showing the pay button it asks for
// a quote: real per-line subtotals and tax, a tax breakdown, fees, the total
// before tip, and tip suggestions. The quote is saved (valid 15 minutes, one
// order) together with a fingerprint of the cart, so POST /orders can charge
// exactly what was quoted and detect a cart that changed in between.
// =============================================================================

// Quote lifetime, tip suggestion percents, and the tip-limit floor — all
// fixed by the contract.
const (
	quoteTTL          = 15 * time.Minute
	minMaxTipMinor    = 10000 // max tip = max(subtotal, $100.00)
	taxUnavailableMsg = "Tax could not be calculated. Please try again."
)

var tipSuggestionPercents = []int{10, 15, 20}

// Machine-readable error codes sent by the quote endpoint (Error.code).
const (
	codeInvalidRequest          = "INVALID_REQUEST"
	codeCartNotFound            = "CART_NOT_FOUND"
	codeLocationNotFound        = "LOCATION_NOT_FOUND"
	codeCartEmpty               = "CART_EMPTY"
	codeCartHasUnavailableItems = "CART_HAS_UNAVAILABLE_ITEMS"
	codeTaxUnavailable          = "TAX_UNAVAILABLE"
)

// CheckoutQuoteHandler handles POST /api/cart/{cartId}/quote.
type CheckoutQuoteHandler struct {
	DB *sql.DB
	// Tax is the configured TaxProvider (manual by default, Stripe by config).
	Tax tax.TaxProvider
	// now is overridable in tests; defaults to time.Now.
	now func() time.Time
}

// NewCheckoutQuoteHandler creates a quote handler using the given provider.
func NewCheckoutQuoteHandler(database *sql.DB, provider tax.TaxProvider) *CheckoutQuoteHandler {
	if provider == nil {
		provider = tax.NewManualRateProvider()
	}
	return &CheckoutQuoteHandler{DB: database, Tax: provider, now: time.Now}
}

// --- Request / response shapes (CreateQuoteRequest / CheckoutQuote) ---------

type createQuoteRequest struct {
	LocationID string `json:"locationId"`
}

type quoteLineResp struct {
	LineItemID             string `json:"lineItemId"`
	ItemName               string `json:"itemName"`
	Quantity               int    `json:"quantity"`
	TaxCategory            string `json:"taxCategory"`
	LineSubtotalMinorUnits int    `json:"lineSubtotalMinorUnits"`
	TaxMinorUnits          int    `json:"taxMinorUnits"`
}

type taxBreakdownEntryResp struct {
	Label            string  `json:"label"`
	RatePercent      float64 `json:"ratePercent"`
	AmountMinorUnits int     `json:"amountMinorUnits"`
}

type quoteFeeResp struct {
	Code             string `json:"code"`
	Label            string `json:"label"`
	AmountMinorUnits int    `json:"amountMinorUnits"`
}

type tipSuggestionResp struct {
	Percent          int `json:"percent"`
	AmountMinorUnits int `json:"amountMinorUnits"`
}

type checkoutQuoteResp struct {
	QuoteID                  string                  `json:"quoteId"`
	CartID                   string                  `json:"cartId"`
	LocationID               string                  `json:"locationId"`
	ExpiresAt                string                  `json:"expiresAt"`
	Lines                    []quoteLineResp         `json:"lines"`
	SubtotalMinorUnits       int                     `json:"subtotalMinorUnits"`
	TaxMinorUnits            int                     `json:"taxMinorUnits"`
	TaxBreakdown             []taxBreakdownEntryResp `json:"taxBreakdown"`
	FeesMinorUnits           int                     `json:"feesMinorUnits"`
	Fees                     []quoteFeeResp          `json:"fees"`
	TotalBeforeTipMinorUnits int                     `json:"totalBeforeTipMinorUnits"`
	TipSuggestions           []tipSuggestionResp     `json:"tipSuggestions"`
	MaxTipMinorUnits         int                     `json:"maxTipMinorUnits"`
	CurrencyCode             string                  `json:"currencyCode"`
	TaxProvider              string                  `json:"taxProvider"`
	CartFingerprint          string                  `json:"cartFingerprint"`
}

// writeCodedError writes {"error": msg, "code": code} plus any extra fields.
func writeCodedError(w http.ResponseWriter, status int, code, msg string, extra map[string]any) {
	body := map[string]any{"error": msg, "code": code}
	for k, v := range extra {
		body[k] = v
	}
	writeJSON(w, status, body)
}

// HandleCreateQuote prices the cart for pickup at locationId.
// POST /api/cart/{cartId}/quote  {"locationId": "…"}
//
// Checks run in this order and the first failure is returned:
//  1. body / locationId           → 400 INVALID_REQUEST
//  2. cart exists                 → 404 CART_NOT_FOUND
//  3. location exists             → 404 LOCATION_NOT_FOUND
//     and belongs to the cart's business → 400 INVALID_REQUEST
//  4. cart has lines              → 422 CART_EMPTY
//  5. every line is available     → 409 CART_HAS_UNAVAILABLE_ITEMS
//  6. tax provider succeeds       → 502 TAX_UNAVAILABLE (never a 0-tax quote)
func (h *CheckoutQuoteHandler) HandleCreateQuote(w http.ResponseWriter, r *http.Request) {
	cartID := r.PathValue("cartId")

	var req createQuoteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeCodedError(w, http.StatusBadRequest, codeInvalidRequest, "Invalid request body", nil)
		return
	}
	req.LocationID = strings.TrimSpace(req.LocationID)
	if req.LocationID == "" {
		writeCodedError(w, http.StatusBadRequest, codeInvalidRequest, "locationId is required", nil)
		return
	}

	// Reuse the cart handler's loaders (MO-005) so a quote sees exactly the
	// same enriched lines, prices and availability as GET cart.
	carts := &CartHandler{DB: h.DB}
	cart, err := carts.getCartByID(cartID)
	if err != nil {
		if isNotFound(err) {
			writeCodedError(w, http.StatusNotFound, codeCartNotFound, "Cart not found", nil)
			return
		}
		log.Printf("❌ Quote: failed to load cart %s: %v", cartID, err)
		writeError(w, http.StatusInternalServerError, "Failed to load cart")
		return
	}

	loc, err := loadLocationTaxInfo(h.DB, req.LocationID)
	if err != nil {
		if isNotFound(err) {
			writeCodedError(w, http.StatusNotFound, codeLocationNotFound, "Location not found", nil)
			return
		}
		log.Printf("❌ Quote: failed to load location %s: %v", req.LocationID, err)
		writeError(w, http.StatusInternalServerError, "Failed to load location")
		return
	}
	if loc.BusinessID != cart.BusinessID {
		writeCodedError(w, http.StatusBadRequest, codeInvalidRequest, "locationId belongs to a different business than the cart", nil)
		return
	}

	lines, err := carts.getLineItemsByCartID(cartID)
	if err != nil {
		log.Printf("❌ Quote: failed to load cart lines: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to load cart")
		return
	}
	if len(lines) == 0 {
		writeCodedError(w, http.StatusUnprocessableEntity, codeCartEmpty, "Cart is empty", nil)
		return
	}
	unavailable := []string{}
	for _, li := range lines {
		if !li.IsAvailable {
			unavailable = append(unavailable, li.ID)
		}
	}
	if len(unavailable) > 0 {
		writeCodedError(w, http.StatusConflict, codeCartHasUnavailableItems,
			"Some items in the cart are unavailable. Remove them and try again.",
			map[string]any{"unavailableLineItemIds": unavailable})
		return
	}

	categories, err := lineTaxCategories(h.DB, cartID)
	if err != nil {
		log.Printf("❌ Quote: failed to load tax categories: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to load cart")
		return
	}

	quote, calcID, err := h.buildQuote(r.Context(), cart.ID, loc, lines, categories)
	if err != nil {
		// Block payment rather than guess: provider failure, timeout, missing
		// rate, or an inconsistent provider answer all land here.
		log.Printf("⚠️ Quote: tax unavailable for cart %s at location %s (%s): %v", cartID, loc.LocationID, h.Tax.Name(), err)
		writeCodedError(w, http.StatusBadGateway, codeTaxUnavailable, taxUnavailableMsg, nil)
		return
	}

	if err := h.saveQuote(quote, calcID); err != nil {
		log.Printf("❌ Quote: failed to save quote: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to save quote")
		return
	}

	log.Printf("🧾 Quote %s for cart %s: subtotal=%d tax=%d total=%d (%s)",
		quote.QuoteID, cartID, quote.SubtotalMinorUnits, quote.TaxMinorUnits, quote.TotalBeforeTipMinorUnits, quote.TaxProvider)
	writeJSON(w, http.StatusOK, quote)
}

// buildQuote calls the tax provider and assembles the CheckoutQuote. It
// returns the provider's calculation ID separately (it's stored, not sent).
func (h *CheckoutQuoteHandler) buildQuote(ctx context.Context, cartID string, loc *locationTaxInfo,
	lines []cartLineItemResp, categories map[string]tax.Category) (checkoutQuoteResp, string, error) {

	taxReq := tax.TaxRequest{
		CurrencyCode: cartCurrencyFor(lines),
		Address:      loc.Address,
		Rates:        loc.Rates,
		Lines:        make([]tax.Line, 0, len(lines)),
	}
	subtotal := 0
	for _, li := range lines {
		taxReq.Lines = append(taxReq.Lines, tax.Line{
			ID:               li.ID,
			AmountMinorUnits: li.LineTotalMinorUnits,
			Quantity:         li.Quantity,
			Category:         categoryFor(categories, li.ID),
		})
		subtotal += li.LineTotalMinorUnits
	}

	result, err := h.Tax.Calculate(ctx, taxReq)
	if err != nil {
		return checkoutQuoteResp{}, "", err
	}
	if err := checkTaxResult(taxReq, result); err != nil {
		return checkoutQuoteResp{}, "", err
	}

	now := h.now().UTC()
	q := checkoutQuoteResp{
		QuoteID:            uuid.NewString(),
		CartID:             cartID,
		LocationID:         loc.LocationID,
		ExpiresAt:          now.Add(quoteTTL).Format(time.RFC3339),
		Lines:              make([]quoteLineResp, 0, len(lines)),
		SubtotalMinorUnits: subtotal,
		TaxMinorUnits:      result.TotalTaxMinorUnits,
		TaxBreakdown:       make([]taxBreakdownEntryResp, 0, len(result.Breakdown)),
		FeesMinorUnits:     0, // fees are reserved for later; always empty for now
		Fees:               []quoteFeeResp{},
		CurrencyCode:       taxReq.CurrencyCode,
		TaxProvider:        h.Tax.Name(),
		CartFingerprint:    cartFingerprint(lines, categories),
	}
	for i, li := range lines {
		q.Lines = append(q.Lines, quoteLineResp{
			LineItemID:             li.ID,
			ItemName:               li.ItemName,
			Quantity:               li.Quantity,
			TaxCategory:            string(taxReq.Lines[i].Category),
			LineSubtotalMinorUnits: li.LineTotalMinorUnits,
			TaxMinorUnits:          result.Lines[i].TaxMinorUnits,
		})
	}
	for _, b := range result.Breakdown {
		q.TaxBreakdown = append(q.TaxBreakdown, taxBreakdownEntryResp{
			Label:            b.Label,
			RatePercent:      tax.MilliToPercent(b.RateMilliPercent),
			AmountMinorUnits: b.AmountMinorUnits,
		})
	}
	q.TotalBeforeTipMinorUnits = q.SubtotalMinorUnits + q.TaxMinorUnits + q.FeesMinorUnits
	q.TipSuggestions = tipSuggestions(subtotal)
	q.MaxTipMinorUnits = max(subtotal, minMaxTipMinor)
	return q, result.CalculationID, nil
}

// checkTaxResult enforces the TaxResult invariants before we show numbers to
// a customer: one line per request line in order, non-negative tax, and the
// total + breakdown both equal the sum of line tax.
func checkTaxResult(req tax.TaxRequest, res tax.TaxResult) error {
	if len(res.Lines) != len(req.Lines) {
		return fmt.Errorf("provider returned %d lines for %d requested", len(res.Lines), len(req.Lines))
	}
	sum := 0
	for i, l := range res.Lines {
		if l.ID != req.Lines[i].ID {
			return fmt.Errorf("provider line %d is %q, want %q", i, l.ID, req.Lines[i].ID)
		}
		if l.TaxMinorUnits < 0 {
			return fmt.Errorf("provider returned negative tax for line %s", l.ID)
		}
		sum += l.TaxMinorUnits
	}
	if sum != res.TotalTaxMinorUnits {
		return fmt.Errorf("line tax sums to %d but total is %d", sum, res.TotalTaxMinorUnits)
	}
	bsum := 0
	for _, b := range res.Breakdown {
		bsum += b.AmountMinorUnits
	}
	if bsum != res.TotalTaxMinorUnits {
		return fmt.Errorf("breakdown sums to %d but total is %d", bsum, res.TotalTaxMinorUnits)
	}
	return nil
}

// tipSuggestions returns 10/15/20% of the pre-tax subtotal, each rounded
// half-up to a whole minor unit: floor((subtotal * percent + 50) / 100).
func tipSuggestions(subtotal int) []tipSuggestionResp {
	out := make([]tipSuggestionResp, 0, len(tipSuggestionPercents))
	for _, p := range tipSuggestionPercents {
		out = append(out, tipSuggestionResp{Percent: p, AmountMinorUnits: (subtotal*p + 50) / 100})
	}
	return out
}

// lineTaxCategories returns each cart line's item tax category, keyed by line
// item ID. (The MO-005 cart loader doesn't read tax_category, and cart.go
// belongs to another lane, so we fetch it here in one query.)
func lineTaxCategories(database *sql.DB, cartID string) (map[string]tax.Category, error) {
	rows, err := database.Query(`
		SELECT li.id, i.tax_category
		FROM cart_line_items li
		JOIN items i ON i.id = li.item_id
		WHERE li.cart_id = ?
	`, cartID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]tax.Category{}
	for rows.Next() {
		var id, cat string
		if err := rows.Scan(&id, &cat); err != nil {
			return nil, err
		}
		c, ok := tax.ParseCategory(cat)
		if !ok {
			return nil, fmt.Errorf("line %s has invalid tax category %q", id, cat)
		}
		out[id] = c
	}
	return out, rows.Err()
}

// categoryFor looks up a line's category, defaulting to prepared_food (only
// reachable for a deleted item, which can't be quoted anyway).
func categoryFor(categories map[string]tax.Category, lineID string) tax.Category {
	if c, ok := categories[lineID]; ok {
		return c
	}
	return tax.DefaultCategory
}

// fingerprintLine / fingerprintModifier are the canonical, ordered shape we
// hash. Field order is fixed by the struct, so json.Marshal is deterministic.
type fingerprintModifier struct {
	ModifierID string `json:"m"`
	PriceDelta int    `json:"d"`
}

type fingerprintLine struct {
	LineItemID  string                `json:"l"`
	ItemID      string                `json:"i"`
	Quantity    int                   `json:"q"`
	UnitPrice   int                   `json:"p"`
	Modifiers   []fingerprintModifier `json:"mods"`
	TaxCategory string                `json:"t"`
}

// cartFingerprint is the opaque SHA-256 hex hash saved on a quote. Per the
// contract it covers the cart's lines sorted by line item ID, each with its
// itemId, quantity, sorted modifier IDs, current unit price, current modifier
// price deltas, and taxCategory. Any change to those (add/remove/edit a line,
// a menu price or tax category change) yields a different fingerprint, which
// POST /orders turns into 409 QUOTE_STALE.
//
// A location tax-rate change is deliberately NOT part of it: the quoted tax
// is honored until the quote expires.
func cartFingerprint(lines []cartLineItemResp, categories map[string]tax.Category) string {
	fl := make([]fingerprintLine, 0, len(lines))
	for _, li := range lines {
		mods := make([]fingerprintModifier, 0, len(li.Modifiers))
		for _, m := range li.Modifiers {
			mods = append(mods, fingerprintModifier{ModifierID: m.ModifierID, PriceDelta: m.PriceDeltaMinorUnits})
		}
		sort.Slice(mods, func(a, b int) bool { return mods[a].ModifierID < mods[b].ModifierID })
		fl = append(fl, fingerprintLine{
			LineItemID:  li.ID,
			ItemID:      li.ItemID,
			Quantity:    li.Quantity,
			UnitPrice:   li.UnitPriceMinorUnits,
			Modifiers:   mods,
			TaxCategory: string(categoryFor(categories, li.ID)),
		})
	}
	sort.Slice(fl, func(a, b int) bool { return fl[a].LineItemID < fl[b].LineItemID })

	raw, _ := json.Marshal(fl) // can't fail: only strings and ints
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// saveQuote persists the quote. lines / tax_breakdown / fees are stored as
// JSON so POST /orders can build the order from exactly what was quoted, and
// payload keeps the full response for debugging / support.
func (h *CheckoutQuoteHandler) saveQuote(q checkoutQuoteResp, calcID string) error {
	linesJSON, err := json.Marshal(q.Lines)
	if err != nil {
		return err
	}
	breakdownJSON, err := json.Marshal(q.TaxBreakdown)
	if err != nil {
		return err
	}
	feesJSON, err := json.Marshal(q.Fees)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(q)
	if err != nil {
		return err
	}
	expiresAt, err := time.Parse(time.RFC3339, q.ExpiresAt)
	if err != nil {
		return err
	}

	var calc sql.NullString
	if calcID != "" {
		calc = sql.NullString{String: calcID, Valid: true}
	}
	_, err = h.DB.Exec(`
		INSERT INTO checkout_quotes (
			id, cart_id, location_id, cart_fingerprint, currency_code,
			subtotal_minor_units, tax_minor_units, fees_minor_units, total_before_tip_minor_units,
			lines, tax_breakdown, fees, payload,
			tax_provider, provider_calculation_id, expires_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		q.QuoteID, q.CartID, q.LocationID, q.CartFingerprint, q.CurrencyCode,
		q.SubtotalMinorUnits, q.TaxMinorUnits, q.FeesMinorUnits, q.TotalBeforeTipMinorUnits,
		string(linesJSON), string(breakdownJSON), string(feesJSON), string(payload),
		q.TaxProvider, calc, expiresAt, expiresAt.Add(-quoteTTL),
	)
	return err
}
