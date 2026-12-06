package handlers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/pantheon/artemis/push"
)

// =============================================================================
// Push device registration (MO-030, contracts/push-notifications.yaml)
// =============================================================================
//
//   POST   /api/push/devices          upsert a device token (204)
//   DELETE /api/push/devices/{token}  remove it (204, idempotent)
//
// Plus PushOrderListener, which plugs the push dispatcher into the order
// event hook from MO-029.
//
// Not authenticated yet — see "Before production" in the contract.

// pushTokenPattern: APNs tokens are hex. They're 64 chars today, but Apple
// says not to rely on the length, so the contract allows up to 200.
var pushTokenPattern = regexp.MustCompile(`^[0-9a-fA-F]{64,200}$`)

// Error codes specific to these endpoints (INVALID_REQUEST and
// LOCATION_NOT_FOUND live in checkout_quote.go).
const codeCustomerNotFound = "CUSTOMER_NOT_FOUND"

// PushDeviceHandler serves the device registration endpoints.
type PushDeviceHandler struct {
	DB    *sql.DB
	Store *push.Store
}

// NewPushDeviceHandler creates the handler.
func NewPushDeviceHandler(database *sql.DB) *PushDeviceHandler {
	return &PushDeviceHandler{DB: database, Store: push.NewStore(database)}
}

// registerPushDeviceRequest is RegisterPushDeviceRequest in the contract.
type registerPushDeviceRequest struct {
	Token       string `json:"token"`
	Platform    string `json:"platform"`
	Environment string `json:"environment"`
	Role        string `json:"role"`
	CustomerID  string `json:"customerId"`
	LocationID  string `json:"locationId"`
}

// HandleRegister upserts a device on its token.
// POST /api/push/devices
//
// Validation order: body shape / field values → 400 INVALID_REQUEST, then
// the referenced customer or location must exist → 404.
func (h *PushDeviceHandler) HandleRegister(w http.ResponseWriter, r *http.Request) {
	var req registerPushDeviceRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "Invalid JSON body", codeInvalidRequest)
		return
	}
	dev, msg := validatePushDevice(req)
	if msg != "" {
		writeErrorCode(w, http.StatusBadRequest, msg, codeInvalidRequest)
		return
	}

	// The id the role needs must point at a real row (the FK would also
	// catch it, but a clear 404 beats a constraint error).
	switch dev.Role {
	case push.RoleCustomer:
		if ok, err := h.exists(`SELECT 1 FROM customers WHERE id = ?`, dev.CustomerID); err != nil {
			log.Printf("❌ Push register: customer lookup failed: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to register device")
			return
		} else if !ok {
			writeErrorCode(w, http.StatusNotFound, "Customer not found", codeCustomerNotFound)
			return
		}
	case push.RoleStaff:
		if ok, err := h.exists(`SELECT 1 FROM locations WHERE id = ?`, dev.LocationID); err != nil {
			log.Printf("❌ Push register: location lookup failed: %v", err)
			writeError(w, http.StatusInternalServerError, "Failed to register device")
			return
		} else if !ok {
			writeErrorCode(w, http.StatusNotFound, "Location not found", codeLocationNotFound)
			return
		}
	}

	if err := h.Store.Upsert(dev); err != nil {
		log.Printf("❌ Push register: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to register device")
		return
	}
	log.Printf("🔔 Registered push device %s… as %s (%s)", dev.Token[:8], dev.Role, dev.Environment)
	w.WriteHeader(http.StatusNoContent)
}

// validatePushDevice checks a registration and normalizes it: token
// lowercased, and the id that doesn't match the role dropped (stored NULL).
// It returns a non-empty message when the request is invalid.
func validatePushDevice(req registerPushDeviceRequest) (push.Device, string) {
	token := strings.TrimSpace(req.Token)
	switch {
	case token == "":
		return push.Device{}, "token is required"
	case !pushTokenPattern.MatchString(token):
		return push.Device{}, "token must be 64-200 hex characters"
	case req.Platform != push.PlatformIOS:
		return push.Device{}, "platform must be ios"
	case req.Environment != push.EnvSandbox && req.Environment != push.EnvProduction:
		return push.Device{}, "environment must be sandbox or production"
	}
	dev := push.Device{
		Token:       strings.ToLower(token),
		Platform:    req.Platform,
		Environment: req.Environment,
		Role:        req.Role,
	}
	switch req.Role {
	case push.RoleCustomer:
		dev.CustomerID = strings.TrimSpace(req.CustomerID)
		if dev.CustomerID == "" {
			return push.Device{}, "customerId is required when role is customer"
		}
	case push.RoleStaff:
		dev.LocationID = strings.TrimSpace(req.LocationID)
		if dev.LocationID == "" {
			return push.Device{}, "locationId is required when role is staff"
		}
	default:
		return push.Device{}, "role must be customer or staff"
	}
	return dev, ""
}

// HandleUnregister removes a token. Unknown tokens are fine (204) so the app
// can call this on every sign-out.
// DELETE /api/push/devices/{token}
func (h *PushDeviceHandler) HandleUnregister(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if !pushTokenPattern.MatchString(token) {
		writeErrorCode(w, http.StatusBadRequest, "Invalid token", codeInvalidRequest)
		return
	}
	if err := h.Store.Delete(strings.ToLower(token)); err != nil {
		log.Printf("❌ Push unregister: %v", err)
		writeError(w, http.StatusInternalServerError, "Failed to unregister device")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *PushDeviceHandler) exists(query, id string) (bool, error) {
	var one int
	err := h.DB.QueryRow(query, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// -----------------------------------------------------------------------------
// Order events → push dispatcher
// -----------------------------------------------------------------------------

// PushOrderListener is the OrderEventListener that feeds the push
// dispatcher. It only converts the order into push.Order and enqueues it —
// Dispatch never blocks, so order requests aren't slowed down by APNs, and
// push errors can't reach the API caller.
type PushOrderListener struct {
	Dispatcher *push.Dispatcher
}

// OnOrderEvent implements OrderEventListener.
func (l PushOrderListener) OnOrderEvent(order orderWithItemsResponse, event OrderEvent) {
	if l.Dispatcher == nil {
		return
	}
	l.Dispatcher.Dispatch(toPushOrder(order), push.Event{
		Kind:           string(event.Kind),
		PreviousStatus: event.PreviousStatus,
		Actor:          event.Actor,
		AutoAccepted:   event.AutoAccepted,
		Refunded:       event.Refunded,
	})
}

// toPushOrder copies the fields the push copy needs.
func toPushOrder(o orderWithItemsResponse) push.Order {
	return push.Order{
		ID:                  o.ID,
		CustomerID:          o.CustomerID,
		LocationID:          o.LocationID,
		LocationName:        o.LocationName,
		OrderType:           o.OrderType,
		Status:              o.Status,
		StatusReason:        derefString(o.StatusReason),
		StatusNote:          derefString(o.StatusNote),
		EstimatedReadyAt:    parseTimePtr(o.EstimatedReadyAt),
		RequestedPickupTime: parseTimePtr(o.RequestedPickupTime),
		TotalMinorUnits:     o.TotalMinorUnits,
		CurrencyCode:        o.CurrencyCode,
		ItemCount:           o.ItemCount,
	}
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// parseTimePtr parses the response's UTC timestamps ("2026-12-01T12:45:00Z").
// An unparsable value is treated as unknown (the copy just omits the time).
func parseTimePtr(s *string) *time.Time {
	if s == nil || *s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, *s)
	if err != nil {
		return nil
	}
	return &t
}
