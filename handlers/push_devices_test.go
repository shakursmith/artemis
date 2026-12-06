package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pantheon/artemis/push"
)

// =============================================================================
// MO-030: push device endpoints + order events → push dispatcher
// =============================================================================

var (
	pushTokenA = strings.Repeat("ab", 32) // 64 hex chars
	pushTokenB = strings.Repeat("cd", 32)
)

// postPushDevice calls POST /api/push/devices with a raw JSON body.
func postPushDevice(t *testing.T, h *PushDeviceHandler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/push/devices", bytes.NewBufferString(body))
	w := httptest.NewRecorder()
	h.HandleRegister(w, req)
	return w
}

// deletePushDevice calls DELETE /api/push/devices/{token}.
func deletePushDevice(t *testing.T, h *PushDeviceHandler, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "/api/push/devices/"+token, nil)
	req.SetPathValue("token", token)
	w := httptest.NewRecorder()
	h.HandleUnregister(w, req)
	return w
}

func errorCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	json.Unmarshal(w.Body.Bytes(), &body)
	return body.Code
}

// --- POST /push/devices ---------------------------------------------------------

func TestPushDevice_RegisterCustomerAndStaff(t *testing.T) {
	f := newListFixture(t)
	h := NewPushDeviceHandler(f.db)

	// Uppercase token is accepted and stored lowercase.
	w := postPushDevice(t, h, `{"token":"`+strings.ToUpper(pushTokenA)+`","platform":"ios","environment":"sandbox","role":"customer","customerId":"`+f.customerID+`","locationId":"`+f.locationID+`"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("customer register = %d %s", w.Code, w.Body)
	}
	dev, _ := h.Store.Get(pushTokenA)
	if dev == nil || dev.Role != push.RoleCustomer || dev.CustomerID != f.customerID || dev.Environment != push.EnvSandbox {
		t.Fatalf("stored = %+v", dev)
	}
	if dev.LocationID != "" {
		t.Errorf("locationId should be ignored for a customer device, got %q", dev.LocationID)
	}

	w = postPushDevice(t, h, `{"token":"`+pushTokenB+`","platform":"ios","environment":"production","role":"staff","locationId":"`+f.locationID+`"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("staff register = %d %s", w.Code, w.Body)
	}
	if devs, _ := h.Store.StaffDevices(f.locationID); len(devs) != 1 || devs[0].Token != pushTokenB {
		t.Errorf("staff devices = %+v", devs)
	}
}

// Registering the same token twice updates the row instead of duplicating.
func TestPushDevice_RegisterTwiceUpserts(t *testing.T) {
	f := newListFixture(t)
	h := NewPushDeviceHandler(f.db)
	postPushDevice(t, h, `{"token":"`+pushTokenA+`","platform":"ios","environment":"sandbox","role":"customer","customerId":"`+f.customerID+`"}`)
	w := postPushDevice(t, h, `{"token":"`+pushTokenA+`","platform":"ios","environment":"production","role":"staff","locationId":"`+f.locationID+`"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("re-register = %d %s", w.Code, w.Body)
	}
	var n int
	f.db.QueryRow(`SELECT COUNT(*) FROM push_devices`).Scan(&n)
	if n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
	dev, _ := h.Store.Get(pushTokenA)
	if dev.Role != push.RoleStaff || dev.LocationID != f.locationID || dev.CustomerID != "" || dev.Environment != push.EnvProduction {
		t.Errorf("after upsert = %+v", dev)
	}
}

func TestPushDevice_RegisterValidation(t *testing.T) {
	f := newListFixture(t)
	h := NewPushDeviceHandler(f.db)
	valid := func(over map[string]any) string {
		body := map[string]any{"token": pushTokenA, "platform": "ios", "environment": "sandbox", "role": "customer", "customerId": f.customerID}
		for k, v := range over {
			if v == nil {
				delete(body, k)
			} else {
				body[k] = v
			}
		}
		raw, _ := json.Marshal(body)
		return string(raw)
	}
	cases := []struct {
		name   string
		body   string
		status int
		code   string
	}{
		{"malformed json", `{`, 400, codeInvalidRequest},
		{"missing token", valid(map[string]any{"token": nil}), 400, codeInvalidRequest},
		{"non-hex token", valid(map[string]any{"token": strings.Repeat("z", 64)}), 400, codeInvalidRequest},
		{"short token", valid(map[string]any{"token": "abcd"}), 400, codeInvalidRequest},
		{"too long token", valid(map[string]any{"token": strings.Repeat("a", 201)}), 400, codeInvalidRequest},
		{"android", valid(map[string]any{"platform": "android"}), 400, codeInvalidRequest},
		{"bad environment", valid(map[string]any{"environment": "dev"}), 400, codeInvalidRequest},
		{"bad role", valid(map[string]any{"role": "admin"}), 400, codeInvalidRequest},
		{"customer without id", valid(map[string]any{"customerId": nil}), 400, codeInvalidRequest},
		{"staff without location", valid(map[string]any{"role": "staff"}), 400, codeInvalidRequest},
		{"unknown customer", valid(map[string]any{"customerId": "nope"}), 404, codeCustomerNotFound},
		{"unknown location", valid(map[string]any{"role": "staff", "locationId": "nope"}), 404, codeLocationNotFound},
	}
	for _, c := range cases {
		w := postPushDevice(t, h, c.body)
		if w.Code != c.status || errorCode(t, w) != c.code {
			t.Errorf("%s: got %d %s, want %d %s", c.name, w.Code, w.Body, c.status, c.code)
		}
	}
	var n int
	f.db.QueryRow(`SELECT COUNT(*) FROM push_devices`).Scan(&n)
	if n != 0 {
		t.Errorf("invalid requests stored %d rows", n)
	}
}

// --- DELETE /push/devices/{token} ------------------------------------------------

func TestPushDevice_Unregister(t *testing.T) {
	f := newListFixture(t)
	h := NewPushDeviceHandler(f.db)
	postPushDevice(t, h, `{"token":"`+pushTokenA+`","platform":"ios","environment":"sandbox","role":"customer","customerId":"`+f.customerID+`"}`)

	// Path token in uppercase still matches the lowercase stored token.
	if w := deletePushDevice(t, h, strings.ToUpper(pushTokenA)); w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	if dev, _ := h.Store.Get(pushTokenA); dev != nil {
		t.Error("device still registered")
	}
	// Unknown token → still 204 (idempotent).
	if w := deletePushDevice(t, h, pushTokenA); w.Code != http.StatusNoContent {
		t.Errorf("second delete = %d", w.Code)
	}
	if w := deletePushDevice(t, h, "not-hex"); w.Code != http.StatusBadRequest || errorCode(t, w) != codeInvalidRequest {
		t.Errorf("bad token = %d %s", w.Code, w.Body)
	}
}

// --- order events → push ----------------------------------------------------------

// recordingPushSender records notifications and can be told to fail or block.
type recordingPushSender struct {
	mu    sync.Mutex
	sent  []push.Notification
	err   error
	block chan struct{}
}

func (s *recordingPushSender) Send(_ context.Context, n push.Notification) error {
	if s.block != nil {
		<-s.block
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, n)
	return s.err
}

func (s *recordingPushSender) types() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, n := range s.sent {
		out = append(out, n.Payload.Type+"→"+n.Token[:2])
	}
	return out
}

// newPushOrderFixture wires a dispatcher into the order handler the same way
// main.go does, with one customer device (token A) and one staff device at
// the fixture location (token B).
func newPushOrderFixture(t *testing.T, sender push.Sender) (*listFixture, *push.Dispatcher) {
	t.Helper()
	f := newListFixture(t)
	devices := NewPushDeviceHandler(f.db)
	for _, body := range []string{
		`{"token":"` + pushTokenA + `","platform":"ios","environment":"sandbox","role":"customer","customerId":"` + f.customerID + `"}`,
		`{"token":"` + pushTokenB + `","platform":"ios","environment":"sandbox","role":"staff","locationId":"` + f.locationID + `"}`,
	} {
		if w := postPushDevice(t, devices, body); w.Code != http.StatusNoContent {
			t.Fatalf("register: %d %s", w.Code, w.Body)
		}
	}
	d := push.NewDispatcher(devices.Store, sender)
	d.Logf = t.Logf
	d.Start()
	t.Cleanup(d.Stop)
	f.h.AddOrderEventListener(PushOrderListener{Dispatcher: d})
	return f, d
}

func TestPushOrderListener_StatusChangesSendCustomerPushes(t *testing.T) {
	s := &recordingPushSender{}
	f, d := newPushOrderFixture(t, s)
	f.seedOrder(t, "a1b2-order", f.customerID, statusPending, 0, nil, 2)

	for _, body := range []string{`{"status":"confirmed"}`, `{"status":"preparing"}`, `{"status":"ready"}`, `{"status":"completed"}`} {
		if w := putStatus(t, f.h, "a1b2-order", body); w.Code != http.StatusOK {
			t.Fatalf("%s → %d %s", body, w.Code, w.Body)
		}
	}
	d.Stop() // drain the queue
	got := strings.Join(s.types(), ",")
	if got != "order_accepted→ab,order_ready→ab" {
		t.Errorf("pushes = %s", got)
	}
	if s.sent[1].Payload.APS.Alert.Body != "Pick up at Downtown" || s.sent[1].Payload.OrderID != "a1b2-order" {
		t.Errorf("ready payload = %+v", s.sent[1].Payload)
	}
}

func TestPushOrderListener_StaffDeclineVsCustomerCancel(t *testing.T) {
	s := &recordingPushSender{}
	f, d := newPushOrderFixture(t, s)
	f.seedOrder(t, "decl-order", f.customerID, statusPending, 0, nil, 1)
	f.seedOrder(t, "self-order", f.customerID, statusPending, 1, nil, 1)

	if w := putStatus(t, f.h, "decl-order", `{"status":"cancelled","reason":"too_busy"}`); w.Code != http.StatusOK {
		t.Fatalf("decline: %d %s", w.Code, w.Body)
	}
	if w := putCancel(t, f.h, "self-order"); w.Code != http.StatusOK {
		t.Fatalf("customer cancel: %d %s", w.Code, w.Body)
	}
	d.Stop()
	if len(s.sent) != 1 {
		t.Fatalf("pushes = %v, want only the staff decline", s.types())
	}
	p := s.sent[0].Payload
	if p.Type != push.TypeOrderDeclined || p.APS.Alert.Title != "Order declined" || p.Reason != "too_busy" ||
		p.APS.Alert.Body != "The shop is too busy to take your order right now. You've been refunded." {
		t.Errorf("decline payload = %+v", p)
	}
}

// The pending-timeout worker's cancel sends "Order not accepted".
func TestPushOrderListener_PendingTimeout(t *testing.T) {
	s := &recordingPushSender{}
	f, d := newPushOrderFixture(t, s)
	f.seedOrder(t, "late-order", f.customerID, statusPending, 0, nil, 1)
	w := &PendingTimeoutWorker{Orders: f.h, Timeout: 10 * time.Minute, Now: func() time.Time { return f.base.Add(11 * time.Minute) }}
	if n, err := w.Sweep(); err != nil || n != 1 {
		t.Fatalf("sweep = %d, %v", n, err)
	}
	d.Stop()
	if len(s.sent) != 1 || s.sent[0].Payload.APS.Alert.Title != "Order not accepted" {
		t.Errorf("pushes = %+v", s.sent)
	}
}

// An auto-accepted create sends the staff quiet notice and the customer
// "accepted" (driven through the listener directly; order creation itself
// is covered by TestCreateOrder_AutoAccept).
func TestPushOrderListener_AutoAcceptedCreate(t *testing.T) {
	s := &recordingPushSender{}
	f, d := newPushOrderFixture(t, s)
	f.seedOrder(t, "auto-order", f.customerID, statusConfirmed, 0, nil, 1)
	f.h.emitCreatedForTest(t, "auto-order", true)
	d.Stop()
	got := strings.Join(s.types(), ",")
	if got != "new_order_auto_accepted→cd,order_accepted→ab" {
		t.Errorf("pushes = %s", got)
	}
}

// emitCreatedForTest reloads an order and fires a created event, like
// HandleCreateOrder does after saving.
func (h *OrderHandler) emitCreatedForTest(t *testing.T, orderID string, autoAccepted bool) {
	t.Helper()
	order, lineItems, place, err := h.getOrderByID(orderID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	resp := h.buildOrderWithItemsResponse(order, lineItems)
	resp.setPlace(place)
	h.onOrderEvent(resp, OrderEvent{Kind: OrderEventCreated, Actor: ActorCustomer, AutoAccepted: autoAccepted})
}

// A failing sender never affects the API response.
func TestPushOrderListener_SenderErrorDoesNotFailRequest(t *testing.T) {
	s := &recordingPushSender{err: errors.New("apns down")}
	f, d := newPushOrderFixture(t, s)
	f.seedOrder(t, "err-order", f.customerID, statusPending, 0, nil, 1)
	if w := putStatus(t, f.h, "err-order", `{"status":"confirmed"}`); w.Code != http.StatusOK {
		t.Fatalf("status update failed with a broken sender: %d %s", w.Code, w.Body)
	}
	d.Stop()
	if loadStoredOrder(t, f, "err-order").status != statusConfirmed {
		t.Error("order not updated")
	}
	if len(s.sent) != 1 {
		t.Errorf("expected one attempted push, got %d", len(s.sent))
	}
}

// A hung APNs must not delay the order request.
func TestPushOrderListener_SlowSenderDoesNotBlockRequest(t *testing.T) {
	s := &recordingPushSender{block: make(chan struct{})}
	f, d := newPushOrderFixture(t, s)
	f.seedOrder(t, "slow-order", f.customerID, statusPending, 0, nil, 1)

	done := make(chan int, 1)
	go func() { done <- putStatus(t, f.h, "slow-order", `{"status":"confirmed"}`).Code }()
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Errorf("status = %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("order request blocked on the push sender")
	}
	close(s.block)
	d.Stop()
}

// A 410 from APNs removes the registration end to end.
func TestPushOrderListener_DeadTokenRemoved(t *testing.T) {
	s := &recordingPushSender{err: &push.SendError{StatusCode: 410, Reason: "Unregistered", DeadToken: true}}
	f, d := newPushOrderFixture(t, s)
	f.seedOrder(t, "gone-order", f.customerID, statusConfirmed, 0, nil, 1)
	putStatus(t, f.h, "gone-order", `{"status":"ready"}`)
	d.Stop()
	if dev, _ := push.NewStore(f.db).Get(pushTokenA); dev != nil {
		t.Error("dead customer token should be gone")
	}
	if dev, _ := push.NewStore(f.db).Get(pushTokenB); dev == nil {
		t.Error("staff token should be untouched")
	}
}

func TestToPushOrder(t *testing.T) {
	reason, ready := "too_busy", "2026-12-01T12:45:00Z"
	bad := "garbage"
	o := toPushOrder(orderWithItemsResponse{ID: "o", CustomerID: "c", LocationID: "l", LocationName: "Shop",
		OrderType: "asap", Status: "cancelled", StatusReason: &reason, EstimatedReadyAt: &ready,
		RequestedPickupTime: &bad, TotalMinorUnits: 700, CurrencyCode: "USD", ItemCount: 2})
	if o.StatusReason != "too_busy" || o.StatusNote != "" || o.EstimatedReadyAt == nil ||
		!o.EstimatedReadyAt.Equal(time.Date(2026, 12, 1, 12, 45, 0, 0, time.UTC)) || o.RequestedPickupTime != nil ||
		o.ItemCount != 2 || o.LocationName != "Shop" {
		t.Errorf("toPushOrder = %+v", o)
	}
}
