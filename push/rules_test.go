package push

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Tests for BuildMessages: one per row of the contract's "Events and
// recipients" table, plus the "no push" cases.

var (
	ruleNow   = time.Date(2026, 12, 3, 17, 0, 0, 0, time.UTC)  // 11:00 AM Chicago
	rulePick  = time.Date(2026, 12, 3, 18, 45, 0, 0, time.UTC) // 12:45 PM Chicago
	ruleOrder = Order{
		ID: "a1b2c3d4-e5f6-7890-abcd-ef1234567890", CustomerID: "cust-1", LocationID: "loc-1",
		LocationName: "Brew & Bytes Coffee", OrderType: "asap", Status: "pending",
		EstimatedReadyAt: &rulePick, TotalMinorUnits: 2400, CurrencyCode: "USD", ItemCount: 3,
	}
)

func chicago(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skip("tzdata unavailable")
	}
	return loc
}

// one asserts exactly one message and returns it.
func one(t *testing.T, msgs []Message) Message {
	t.Helper()
	if len(msgs) != 1 {
		t.Fatalf("want 1 message, got %d: %+v", len(msgs), msgs)
	}
	return msgs[0]
}

func TestBuildMessages_NewOrder(t *testing.T) {
	m := one(t, BuildMessages(ruleOrder, Event{Kind: EventCreated, Actor: ActorCustomer}, chicago(t), ruleNow))
	if m.Audience != RoleStaff || m.Priority != 10 {
		t.Errorf("audience/priority = %s/%d", m.Audience, m.Priority)
	}
	p := m.Payload
	if p.Type != TypeNewOrder || p.APS.Alert.Title != "New order #A1B2" ||
		p.APS.Alert.Body != "3 items · $24.00 · pickup 12:45 PM" {
		t.Errorf("copy = %s / %q / %q", p.Type, p.APS.Alert.Title, p.APS.Alert.Body)
	}
	if p.APS.Sound != "default" || p.APS.InterruptionLevel != "time-sensitive" {
		t.Errorf("sound/level = %q/%q", p.APS.Sound, p.APS.InterruptionLevel)
	}
	if p.APS.ThreadID != "order-"+ruleOrder.ID || p.OrderID != ruleOrder.ID || p.LocationID != "loc-1" || p.Status != "pending" {
		t.Errorf("ids = %+v", p)
	}
}

func TestBuildMessages_NewOrderWithoutPickupTime(t *testing.T) {
	o := ruleOrder
	o.EstimatedReadyAt = nil
	o.ItemCount = 1
	m := one(t, BuildMessages(o, Event{Kind: EventCreated}, time.UTC, ruleNow))
	if m.Payload.APS.Alert.Body != "1 item · $24.00" {
		t.Errorf("body = %q", m.Payload.APS.Alert.Body)
	}
}

func TestBuildMessages_OrderAheadOtherDay(t *testing.T) {
	o := ruleOrder
	o.OrderType = "order-ahead"
	o.EstimatedReadyAt = nil
	sat := time.Date(2026, 12, 5, 18, 45, 0, 0, time.UTC)
	o.RequestedPickupTime = &sat
	m := one(t, BuildMessages(o, Event{Kind: EventCreated}, chicago(t), ruleNow))
	if m.Payload.APS.Alert.Body != "3 items · $24.00 · pickup Sat 12:45 PM" {
		t.Errorf("body = %q", m.Payload.APS.Alert.Body)
	}
	o.Status = "confirmed"
	acc := one(t, BuildMessages(o, Event{Kind: EventStatusChanged, PreviousStatus: "pending"}, chicago(t), ruleNow))
	if acc.Payload.APS.Alert.Body != "Scheduled for Sat 12:45 PM at Brew & Bytes Coffee" {
		t.Errorf("accepted body = %q", acc.Payload.APS.Alert.Body)
	}
}

// Auto-accept sends the customer "accepted" AND the staff quiet notice.
func TestBuildMessages_AutoAccepted(t *testing.T) {
	o := ruleOrder
	o.Status = "confirmed"
	msgs := BuildMessages(o, Event{Kind: EventCreated, Actor: ActorCustomer, AutoAccepted: true}, chicago(t), ruleNow)
	if len(msgs) != 2 {
		t.Fatalf("want 2 messages, got %d", len(msgs))
	}
	staff, cust := msgs[0], msgs[1]
	if staff.Audience != RoleStaff || staff.Payload.Type != TypeNewOrderAutoAccepted ||
		staff.Payload.APS.Alert.Title != "New order #A1B2 (auto-accepted)" ||
		staff.Payload.APS.Sound != "" || staff.Payload.APS.InterruptionLevel != "passive" || staff.Priority != 5 {
		t.Errorf("staff = %+v", staff)
	}
	if staff.Payload.Status != "confirmed" {
		t.Errorf("staff status = %q", staff.Payload.Status)
	}
	if cust.Audience != RoleCustomer || cust.Payload.Type != TypeOrderAccepted ||
		cust.Payload.APS.Alert.Body != "Ready around 12:45 PM at Brew & Bytes Coffee" {
		t.Errorf("customer = %+v", cust)
	}
	// sound is omitted from the JSON entirely for the silent banner.
	raw, _ := json.Marshal(staff.Payload)
	if strings.Contains(string(raw), `"sound"`) {
		t.Errorf("auto-accept payload should omit sound: %s", raw)
	}
}

func TestBuildMessages_AcceptedAndReady(t *testing.T) {
	o := ruleOrder
	o.Status = "confirmed"
	m := one(t, BuildMessages(o, Event{Kind: EventStatusChanged, PreviousStatus: "pending", Actor: ActorBusiness}, chicago(t), ruleNow))
	if m.Audience != RoleCustomer || m.Payload.APS.Alert.Title != "Order accepted" ||
		m.Payload.APS.Alert.Body != "Ready around 12:45 PM at Brew & Bytes Coffee" || m.Payload.APS.InterruptionLevel != "active" {
		t.Errorf("accepted = %+v", m)
	}

	for _, prev := range []string{"confirmed", "preparing"} {
		o.Status = "ready"
		m := one(t, BuildMessages(o, Event{Kind: EventStatusChanged, PreviousStatus: prev, Actor: ActorBusiness}, chicago(t), ruleNow))
		if m.Audience != RoleCustomer || m.Payload.Type != TypeOrderReady || m.Payload.APS.Alert.Title != "Your order is ready" ||
			m.Payload.APS.Alert.Body != "Pick up at Brew & Bytes Coffee" || m.Payload.APS.InterruptionLevel != "time-sensitive" {
			t.Errorf("ready from %s = %+v", prev, m)
		}
	}
}

func TestBuildMessages_NoPushForPreparingCompletedOrOwnCancel(t *testing.T) {
	cases := []struct {
		status, prev, actor string
	}{
		{"preparing", "confirmed", ActorBusiness},
		{"completed", "ready", ActorBusiness},
		{"cancelled", "pending", ActorCustomer},   // customer cancelled their own order
		{"cancelled", "confirmed", ActorCustomer}, // same
	}
	for _, c := range cases {
		o := ruleOrder
		o.Status = c.status
		o.StatusReason = "customer_request"
		if got := BuildMessages(o, Event{Kind: EventStatusChanged, PreviousStatus: c.prev, Actor: c.actor}, time.UTC, ruleNow); len(got) != 0 {
			t.Errorf("%s→%s by %s should send nothing, got %+v", c.prev, c.status, c.actor, got)
		}
	}
}

func TestBuildMessages_Cancellations(t *testing.T) {
	cases := []struct {
		name, prev, actor, reason, note string
		refunded                        bool
		wantType, wantTitle, wantBody   string
	}{
		{"staff decline", "pending", ActorBusiness, "item_unavailable", "", true,
			TypeOrderDeclined, "Order declined", "An item in your order is unavailable. You've been refunded."},
		{"timeout", "pending", ActorSystem, "no_response", "", true,
			TypeOrderDeclined, "Order not accepted", "The shop didn't respond in time. You've been refunded."},
		{"pending + customer_request", "pending", ActorBusiness, "customer_request", "", true,
			TypeOrderCancelled, "Order cancelled", "Cancelled at your request. You've been refunded."},
		{"after accept, other note", "preparing", ActorBusiness, "other", "Out of oat milk", true,
			TypeOrderCancelled, "Order cancelled", "Out of oat milk. You've been refunded."},
		{"not refunded", "ready", ActorBusiness, "kitchen_issue", "", false,
			TypeOrderCancelled, "Order cancelled", "The shop is having a kitchen issue."},
		{"legacy reason-less", "confirmed", ActorBusiness, "other", "", false,
			TypeOrderCancelled, "Order cancelled", "Your order was cancelled."},
	}
	for _, c := range cases {
		o := ruleOrder
		o.Status, o.StatusReason, o.StatusNote = "cancelled", c.reason, c.note
		m := one(t, BuildMessages(o, Event{Kind: EventStatusChanged, PreviousStatus: c.prev, Actor: c.actor, Refunded: c.refunded}, time.UTC, ruleNow))
		p := m.Payload
		if m.Audience != RoleCustomer || p.Type != c.wantType || p.APS.Alert.Title != c.wantTitle || p.APS.Alert.Body != c.wantBody {
			t.Errorf("%s: got %s / %q / %q", c.name, p.Type, p.APS.Alert.Title, p.APS.Alert.Body)
		}
		if p.Reason != c.reason || p.Status != "cancelled" {
			t.Errorf("%s: reason/status = %q/%q", c.name, p.Reason, p.Status)
		}
	}
}
