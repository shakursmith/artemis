package push

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/pantheon/artemis/db"
)

// -----------------------------------------------------------------------------
// Inputs: an order and what just happened to it
// -----------------------------------------------------------------------------

// Order is the slice of an order the push copy needs. handlers builds it
// from its OrderWithItems response (handlers/push_devices.go).
type Order struct {
	ID           string
	CustomerID   string
	LocationID   string
	LocationName string
	OrderType    string // "asap" | "order-ahead"
	Status       string // status after the change
	StatusReason string // cancel reason code, "" otherwise
	StatusNote   string
	// EstimatedReadyAt (asap) / RequestedPickupTime (order-ahead); nil = unknown.
	EstimatedReadyAt    *time.Time
	RequestedPickupTime *time.Time
	TotalMinorUnits     int
	CurrencyCode        string
	ItemCount           int
}

// Event kinds and actors mirror handlers.OrderEvent (MO-029).
const (
	EventCreated       = "created"
	EventStatusChanged = "status_changed"

	ActorBusiness = "business"
	ActorCustomer = "customer"
	ActorSystem   = "system"
)

// Event describes one order create or status change.
type Event struct {
	Kind           string // EventCreated | EventStatusChanged
	PreviousStatus string // "" for created
	Actor          string // ActorBusiness | ActorCustomer | ActorSystem
	AutoAccepted   bool   // created straight into confirmed
	Refunded       bool   // this change refunded the payment
}

// Push event types (PushEventType in the contract).
const (
	TypeNewOrder              = "new_order"
	TypeNewOrderAutoAccepted  = "new_order_auto_accepted"
	TypeOrderAccepted         = "order_accepted"
	TypeOrderReady            = "order_ready"
	TypeOrderDeclined         = "order_declined"
	TypeOrderCancelled        = "order_cancelled"
	interruptionPassive       = "passive"
	interruptionActive        = "active"
	interruptionTimeSensitive = "time-sensitive"
)

// Message is one push to one audience, before it's fanned out to devices.
type Message struct {
	Audience string // RoleStaff (devices at Order.LocationID) or RoleCustomer (Order.CustomerID)
	Priority int
	Payload  Payload
}

// -----------------------------------------------------------------------------
// The rules: event → messages
// -----------------------------------------------------------------------------

// BuildMessages applies the contract's "Events and recipients" table. It's a
// pure function (no DB, no clock) so every row of the table is easy to test.
// loc is the location's timezone; now is used to decide whether a pickup is
// "today" (just the time) or another day ("Sat 12:45 PM").
func BuildMessages(o Order, e Event, loc *time.Location, now time.Time) []Message {
	switch e.Kind {
	case EventCreated:
		if e.AutoAccepted {
			// Auto-accept: staff get a quiet heads-up, the customer gets the
			// same "accepted" push as a manual accept.
			return []Message{
				staffNewOrder(o, loc, now, true),
				customerAccepted(o, loc, now),
			}
		}
		return []Message{staffNewOrder(o, loc, now, false)}

	case EventStatusChanged:
		switch o.Status {
		case "confirmed":
			if e.PreviousStatus == "pending" {
				return []Message{customerAccepted(o, loc, now)}
			}
		case "ready":
			body := "Pick up at the counter"
			if o.LocationName != "" {
				body = "Pick up at " + o.LocationName
			}
			return []Message{customerMessage(o, TypeOrderReady, "Your order is ready", body, interruptionTimeSensitive)}
		case "cancelled":
			// The customer cancelling their own order gets no push: they just
			// did it. Staff see it on the kiosk via SSE.
			if e.Actor == ActorCustomer {
				return nil
			}
			return []Message{customerCancelled(o, e)}
		}
		// preparing / completed (and anything unexpected): no push.
	}
	return nil
}

// staffNewOrder: "New order #A1B2" / "3 items · $24.00 · pickup 12:45 PM".
func staffNewOrder(o Order, loc *time.Location, now time.Time, autoAccepted bool) Message {
	body := FormatItemCount(o.ItemCount) + " · " + FormatMoney(o.TotalMinorUnits, o.CurrencyCode)
	if t := pickupTime(o); t != nil {
		body += " · pickup " + FormatPickupTime(*t, now, loc)
	}
	m := Message{
		Audience: RoleStaff,
		Priority: 10,
		Payload:  basePayload(o, TypeNewOrder, "New order "+ShortOrderID(o.ID), body),
	}
	m.Payload.APS.Sound = "default"
	m.Payload.APS.InterruptionLevel = interruptionTimeSensitive
	if autoAccepted {
		// Informational only: silent, passive, low priority.
		m.Payload.Type = TypeNewOrderAutoAccepted
		m.Payload.APS.Alert.Title += " (auto-accepted)"
		m.Payload.APS.Sound = ""
		m.Payload.APS.InterruptionLevel = interruptionPassive
		m.Priority = 5
	}
	return m
}

// customerAccepted: "Order accepted" / "Ready around 12:45 PM at <shop>"
// (asap) or "Scheduled for 12:45 PM at <shop>" (order-ahead).
func customerAccepted(o Order, loc *time.Location, now time.Time) Message {
	var body string
	if t := pickupTime(o); t != nil {
		if o.OrderType == "order-ahead" {
			body = "Scheduled for " + FormatPickupTime(*t, now, loc)
		} else {
			body = "Ready around " + FormatPickupTime(*t, now, loc)
		}
		if o.LocationName != "" {
			body += " at " + o.LocationName
		}
	} else if o.LocationName != "" {
		// No time known: still say who accepted it.
		body = "Accepted by " + o.LocationName
	} else {
		body = "The shop accepted your order."
	}
	return customerMessage(o, TypeOrderAccepted, "Order accepted", body, interruptionActive)
}

// customerCancelled picks declined vs cancelled wording:
//   - pending → cancelled by the timeout job (no_response): "Order not accepted"
//   - pending → cancelled by staff: "Order declined", unless the reason is
//     customer_request (the shop didn't refuse it) → "Order cancelled"
//   - confirmed/preparing/ready → cancelled: "Order cancelled"
func customerCancelled(o Order, e Event) Message {
	pushType, title := TypeOrderCancelled, "Order cancelled"
	if e.PreviousStatus == "pending" {
		switch o.StatusReason {
		case "no_response":
			pushType, title = TypeOrderDeclined, "Order not accepted"
		case "customer_request":
			// keep "Order cancelled"
		default:
			pushType, title = TypeOrderDeclined, "Order declined"
		}
	}
	body := ReasonText(o.StatusReason, o.StatusNote)
	if body == "" {
		// Legacy reason-less cancel (stored as `other` with no note).
		body = "Your order was cancelled."
	}
	if e.Refunded {
		// Staff notes may lack end punctuation ("Out of oat milk"); add a
		// period so the two sentences don't run together.
		if !strings.HasSuffix(body, ".") && !strings.HasSuffix(body, "!") && !strings.HasSuffix(body, "?") {
			body += "."
		}
		body += " You've been refunded."
	}
	m := customerMessage(o, pushType, title, body, interruptionActive)
	m.Payload.Reason = o.StatusReason
	return m
}

func customerMessage(o Order, pushType, title, body, level string) Message {
	m := Message{Audience: RoleCustomer, Priority: 10, Payload: basePayload(o, pushType, title, body)}
	m.Payload.APS.Sound = "default"
	m.Payload.APS.InterruptionLevel = level
	return m
}

func basePayload(o Order, pushType, title, body string) Payload {
	return Payload{
		APS: APS{
			Alert:    Alert{Title: title, Body: body},
			ThreadID: "order-" + o.ID, // groups one order's pushes in Notification Center
		},
		Type:       pushType,
		OrderID:    o.ID,
		LocationID: o.LocationID,
		Status:     o.Status,
	}
}

// pickupTime is estimatedReadyAt for asap orders and requestedPickupTime for
// order-ahead ones (nil when unknown → the time is left out of the copy).
func pickupTime(o Order) *time.Time {
	if o.OrderType == "order-ahead" {
		return o.RequestedPickupTime
	}
	return o.EstimatedReadyAt
}

// -----------------------------------------------------------------------------
// Dispatcher: async fan-out to devices
// -----------------------------------------------------------------------------

// DefaultQueueSize is how many order events can wait for the worker before
// new ones are dropped (and logged). Order volume per server is tiny next to
// this; it only matters if APNs hangs for a long time.
const DefaultQueueSize = 256

// sendTimeout bounds one APNs request so a hung connection can't stall the
// worker forever.
const sendTimeout = 10 * time.Second

// Dispatcher turns order events into pushes. Dispatch only enqueues, so the
// HTTP request that changed the order never waits on APNs; a single worker
// goroutine builds the messages, looks up devices and sends. Every failure
// is logged and swallowed.
type Dispatcher struct {
	Store  *Store
	Sender Sender
	// Timezone returns the location's timezone for formatting times.
	// Defaults to db.LocationTimezone (falls back to UTC).
	Timezone func(locationID string) *time.Location
	// Logf defaults to log.Printf.
	Logf func(format string, args ...any)
	// Now is the clock used for "today" checks; defaults to time.Now.
	Now func() time.Time

	queue    chan job
	mu       sync.Mutex
	stopped  bool
	done     chan struct{}
	startOne sync.Once
}

type job struct {
	order Order
	event Event
	at    time.Time
}

// NewDispatcher builds a dispatcher with a buffered queue. Call Start to run
// the worker, and Stop on shutdown (or in tests, to wait for the queue to
// drain).
func NewDispatcher(store *Store, sender Sender) *Dispatcher {
	return &Dispatcher{
		Store:  store,
		Sender: sender,
		queue:  make(chan job, DefaultQueueSize),
		done:   make(chan struct{}),
	}
}

// Start launches the worker goroutine (once).
func (d *Dispatcher) Start() {
	d.startOne.Do(func() { go d.run() })
}

// Stop stops accepting events, lets the worker finish what's queued, and
// waits for it. Safe to call more than once.
func (d *Dispatcher) Stop() {
	d.mu.Lock()
	if !d.stopped {
		d.stopped = true
		close(d.queue)
	}
	d.mu.Unlock()
	d.Start() // make sure there is a worker to drain and close done
	<-d.done
}

// Dispatch queues an order event without blocking. It returns false if the
// event was dropped (queue full or dispatcher stopped).
func (d *Dispatcher) Dispatch(o Order, e Event) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return false
	}
	select {
	case d.queue <- job{order: o, event: e, at: d.now()}:
		return true
	default:
		d.logf("⚠️ Push queue full — dropping %s push for order %s", e.Kind, o.ID)
		return false
	}
}

func (d *Dispatcher) run() {
	defer close(d.done)
	for j := range d.queue {
		d.process(j)
	}
}

// process handles one event. A panic here would kill the worker and silently
// stop all pushes, so it's recovered and logged.
func (d *Dispatcher) process(j job) {
	defer func() {
		if r := recover(); r != nil {
			d.logf("❌ Push worker panicked on order %s: %v", j.order.ID, r)
		}
	}()
	msgs := BuildMessages(j.order, j.event, d.timezone(j.order.LocationID), j.at)
	for _, m := range msgs {
		devices, err := d.recipients(m.Audience, j.order)
		if err != nil {
			d.logf("❌ Push: device lookup failed for order %s (%s): %v", j.order.ID, m.Payload.Type, err)
			continue
		}
		for _, dev := range devices {
			d.send(dev, m)
		}
	}
}

func (d *Dispatcher) recipients(audience string, o Order) ([]Device, error) {
	if audience == RoleStaff {
		return d.Store.StaffDevices(o.LocationID)
	}
	if o.CustomerID == "" {
		return nil, nil
	}
	return d.Store.CustomerDevices(o.CustomerID)
}

// send delivers to one device and removes its registration if APNs says the
// token is dead. Other errors are logged and the push is dropped (no retry
// queue in this version, per the contract).
func (d *Dispatcher) send(dev Device, m Message) {
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	n := Notification{
		Token:       dev.Token,
		Environment: dev.Environment,
		Priority:    m.Priority,
		CollapseID:  m.Payload.OrderID + "-" + m.Payload.Type,
		Payload:     m.Payload,
	}
	err := d.Sender.Send(ctx, n)
	if err == nil {
		return
	}
	if IsDeadToken(err) {
		if derr := d.Store.Delete(dev.Token); derr != nil {
			d.logf("❌ Push: failed to remove dead token %s…: %v", tokenPrefix(dev.Token), derr)
		} else {
			d.logf("🧹 Push: removed dead token %s… (%v)", tokenPrefix(dev.Token), err)
		}
		return
	}
	d.logf("❌ Push %s to %s… for order %s failed: %v", m.Payload.Type, tokenPrefix(dev.Token), m.Payload.OrderID, err)
}

func (d *Dispatcher) timezone(locationID string) *time.Location {
	if d.Timezone != nil {
		return d.Timezone(locationID)
	}
	loc, err := db.GetLocation(d.Store.DB, locationID)
	if err != nil {
		return time.UTC
	}
	return db.LocationTimezone(loc)
}

func (d *Dispatcher) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Dispatcher) logf(format string, args ...any) {
	if d.Logf != nil {
		d.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}
