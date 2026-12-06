package push

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pantheon/artemis/db"
)

// --- fixtures -------------------------------------------------------------------

// testDB opens a fresh in-memory DB with migrations, unique per test so
// parallel packages/tests never share state.
func testDB(t *testing.T) *sql.DB {
	t.Helper()
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	database, err := db.InitDB(fmt.Sprintf("file:push_%s?mode=memory&cache=shared", name))
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	return database
}

// pushFixture: two customers and two locations, each with registered devices.
type pushFixture struct {
	db                   *sql.DB
	store                *Store
	cust1, cust2         string
	loc1, loc2           string
	cust1Phone, cust1Pad string
	cust2Phone           string
	staff1, staff2       string
}

func hexToken(prefix byte) string { return strings.Repeat(string(prefix), 64) }

func newPushFixture(t *testing.T) *pushFixture {
	t.Helper()
	database := testDB(t)
	c1, _ := db.CreateCustomer(database, "Robin")
	c2, _ := db.CreateCustomer(database, "Sam")
	biz, _ := db.CreateBusiness(database, "Brew & Bytes Coffee", nil)
	l1, _ := db.CreateLocation(database, biz.ID, "Downtown", nil)
	l2, _ := db.CreateLocation(database, biz.ID, "Uptown", nil)
	f := &pushFixture{db: database, store: NewStore(database),
		cust1: c1.ID, cust2: c2.ID, loc1: l1.ID, loc2: l2.ID,
		cust1Phone: hexToken('a'), cust1Pad: hexToken('b'), cust2Phone: hexToken('c'),
		staff1: hexToken('d'), staff2: hexToken('e')}
	for _, d := range []Device{
		{Token: f.cust1Phone, Platform: "ios", Environment: EnvSandbox, Role: RoleCustomer, CustomerID: f.cust1},
		{Token: f.cust1Pad, Platform: "ios", Environment: EnvProduction, Role: RoleCustomer, CustomerID: f.cust1},
		{Token: f.cust2Phone, Platform: "ios", Environment: EnvSandbox, Role: RoleCustomer, CustomerID: f.cust2},
		{Token: f.staff1, Platform: "ios", Environment: EnvSandbox, Role: RoleStaff, LocationID: f.loc1},
		{Token: f.staff2, Platform: "ios", Environment: EnvSandbox, Role: RoleStaff, LocationID: f.loc2},
	} {
		if err := f.store.Upsert(d); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *pushFixture) order(status string) Order {
	ready := time.Date(2026, 12, 6, 18, 45, 0, 0, time.UTC)
	return Order{ID: "a1b2c3d4-0000", CustomerID: f.cust1, LocationID: f.loc1, LocationName: "Downtown",
		OrderType: "asap", Status: status, EstimatedReadyAt: &ready, TotalMinorUnits: 500, CurrencyCode: "USD", ItemCount: 1}
}

// fakeSender records sends; errFor lets a test fail specific tokens, and
// block (if set) makes every Send wait until it's closed.
type fakeSender struct {
	mu     sync.Mutex
	sent   []Notification
	errFor map[string]error
	block  chan struct{}
}

func (s *fakeSender) Send(ctx context.Context, n Notification) error {
	if s.block != nil {
		<-s.block
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, n)
	return s.errFor[n.Token]
}

// sentTo maps token → push types it received.
func (s *fakeSender) sentTo() map[string][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]string{}
	for _, n := range s.sent {
		out[n.Token] = append(out[n.Token], n.Payload.Type)
	}
	return out
}

// dispatchAndDrain runs one event through a fresh dispatcher and waits for
// the worker to finish.
func dispatchAndDrain(t *testing.T, f *pushFixture, sender Sender, o Order, e Event) {
	t.Helper()
	d := NewDispatcher(f.store, sender)
	d.Timezone = func(string) *time.Location { return time.UTC }
	d.Logf = t.Logf
	d.Start()
	if !d.Dispatch(o, e) {
		t.Fatal("Dispatch dropped the event")
	}
	d.Stop()
}

// --- store ----------------------------------------------------------------------

func TestStore_UpsertReplacesInsteadOfDuplicating(t *testing.T) {
	f := newPushFixture(t)
	// The customer phone switches to business mode for location 2.
	if err := f.store.Upsert(Device{Token: f.cust1Phone, Platform: "ios", Environment: EnvProduction, Role: RoleStaff, LocationID: f.loc2}); err != nil {
		t.Fatal(err)
	}
	var n int
	f.db.QueryRow(`SELECT COUNT(*) FROM push_devices WHERE token = ?`, f.cust1Phone).Scan(&n)
	if n != 1 {
		t.Fatalf("rows for token = %d, want 1", n)
	}
	got, _ := f.store.Get(f.cust1Phone)
	if got.Role != RoleStaff || got.LocationID != f.loc2 || got.CustomerID != "" || got.Environment != EnvProduction {
		t.Errorf("after re-register = %+v", got)
	}
	if devs, _ := f.store.CustomerDevices(f.cust1); len(devs) != 1 {
		t.Errorf("cust1 should have 1 device left, got %d", len(devs))
	}
	if devs, _ := f.store.StaffDevices(f.loc2); len(devs) != 2 {
		t.Errorf("loc2 should have 2 staff devices, got %d", len(devs))
	}
}

func TestStore_DeleteIsIdempotent(t *testing.T) {
	f := newPushFixture(t)
	if err := f.store.Delete(f.staff1); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Delete(f.staff1); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	if d, _ := f.store.Get(f.staff1); d != nil {
		t.Error("device still present")
	}
}

// --- dispatcher: recipients ---------------------------------------------------

func TestDispatcher_NewOrderGoesToThatLocationsStaffOnly(t *testing.T) {
	f := newPushFixture(t)
	s := &fakeSender{}
	dispatchAndDrain(t, f, s, f.order("pending"), Event{Kind: EventCreated, Actor: ActorCustomer})
	got := s.sentTo()
	if len(got) != 1 || len(got[f.staff1]) != 1 || got[f.staff1][0] != TypeNewOrder {
		t.Errorf("sent = %v, want only staff1 new_order", got)
	}
	// Notification fields come from the device + message.
	n := s.sent[0]
	if n.Environment != EnvSandbox || n.Priority != 10 || n.CollapseID != "a1b2c3d4-0000-new_order" {
		t.Errorf("notification = %+v", n)
	}
}

func TestDispatcher_CustomerEventsGoToThatCustomersDevicesOnly(t *testing.T) {
	cases := []struct {
		status, prev, wantType string
	}{
		{"confirmed", "pending", TypeOrderAccepted},
		{"ready", "preparing", TypeOrderReady},
		{"cancelled", "confirmed", TypeOrderCancelled},
	}
	for _, c := range cases {
		f := newPushFixture(t)
		s := &fakeSender{}
		o := f.order(c.status)
		o.StatusReason = "too_busy"
		dispatchAndDrain(t, f, s, o, Event{Kind: EventStatusChanged, PreviousStatus: c.prev, Actor: ActorBusiness})
		got := s.sentTo()
		if len(got) != 2 || len(got[f.cust1Phone]) != 1 || len(got[f.cust1Pad]) != 1 ||
			got[f.cust1Phone][0] != c.wantType || got[f.cust1Pad][0] != c.wantType {
			t.Errorf("%s: sent = %v, want both of cust1's devices only", c.status, got)
		}
		// Each device is sent to its own gateway.
		for _, n := range s.sent {
			want := EnvSandbox
			if n.Token == f.cust1Pad {
				want = EnvProduction
			}
			if n.Environment != want {
				t.Errorf("%s: token %s env = %s", c.status, n.Token[:4], n.Environment)
			}
		}
	}
}

func TestDispatcher_PreparingAndCompletedSendNothing(t *testing.T) {
	for _, c := range [][2]string{{"preparing", "confirmed"}, {"completed", "ready"}} {
		f := newPushFixture(t)
		s := &fakeSender{}
		dispatchAndDrain(t, f, s, f.order(c[0]), Event{Kind: EventStatusChanged, PreviousStatus: c[1], Actor: ActorBusiness})
		if len(s.sent) != 0 {
			t.Errorf("%s sent %d pushes", c[0], len(s.sent))
		}
	}
}

func TestDispatcher_AutoAcceptedNotifiesCustomerAndStaff(t *testing.T) {
	f := newPushFixture(t)
	s := &fakeSender{}
	dispatchAndDrain(t, f, s, f.order("confirmed"), Event{Kind: EventCreated, Actor: ActorCustomer, AutoAccepted: true})
	got := s.sentTo()
	if len(got[f.staff1]) != 1 || got[f.staff1][0] != TypeNewOrderAutoAccepted {
		t.Errorf("staff1 = %v", got[f.staff1])
	}
	if len(got[f.cust1Phone]) != 1 || got[f.cust1Phone][0] != TypeOrderAccepted || len(got[f.cust1Pad]) != 1 {
		t.Errorf("customer = %v / %v", got[f.cust1Phone], got[f.cust1Pad])
	}
	if len(got[f.staff2]) != 0 || len(got[f.cust2Phone]) != 0 {
		t.Errorf("unrelated devices got pushes: %v", got)
	}
	for _, n := range s.sent {
		if n.Payload.Type == TypeNewOrderAutoAccepted && n.Priority != 5 {
			t.Errorf("auto-accept priority = %d, want 5", n.Priority)
		}
	}
}

func TestDispatcher_NoDevicesIsFine(t *testing.T) {
	f := newPushFixture(t)
	f.store.Delete(f.staff1)
	s := &fakeSender{}
	dispatchAndDrain(t, f, s, f.order("pending"), Event{Kind: EventCreated})
	if len(s.sent) != 0 {
		t.Errorf("sent %d, want 0", len(s.sent))
	}
}

// --- dispatcher: failures -------------------------------------------------------

// A 410 removes that token; other devices still get their push and other
// errors leave the registration alone.
func TestDispatcher_DeadTokenIsRemoved(t *testing.T) {
	f := newPushFixture(t)
	s := &fakeSender{errFor: map[string]error{
		f.cust1Phone: &SendError{StatusCode: 410, Reason: "Unregistered", DeadToken: true},
		f.cust1Pad:   &SendError{StatusCode: 500, Reason: "InternalServerError"},
	}}
	dispatchAndDrain(t, f, s, f.order("ready"), Event{Kind: EventStatusChanged, PreviousStatus: "confirmed", Actor: ActorBusiness})
	if d, _ := f.store.Get(f.cust1Phone); d != nil {
		t.Error("dead token should have been deleted")
	}
	if d, _ := f.store.Get(f.cust1Pad); d == nil {
		t.Error("a 500 must not delete the token")
	}
	if len(s.sent) != 2 {
		t.Errorf("both devices should have been attempted, got %d", len(s.sent))
	}
}

// Dispatch must return immediately even while the sender is stuck.
func TestDispatcher_DispatchDoesNotBlockOnSlowSender(t *testing.T) {
	f := newPushFixture(t)
	s := &fakeSender{block: make(chan struct{})}
	d := NewDispatcher(f.store, s)
	d.Timezone = func(string) *time.Location { return time.UTC }
	d.Logf = t.Logf
	d.Start()

	done := make(chan struct{})
	go func() {
		for i := 0; i < 5; i++ {
			d.Dispatch(f.order("pending"), Event{Kind: EventCreated})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Dispatch blocked on a slow sender")
	}
	close(s.block) // let the worker drain
	d.Stop()
	if len(s.sent) != 5 {
		t.Errorf("sent %d, want 5", len(s.sent))
	}
}

// When the queue is full, events are dropped rather than blocking.
func TestDispatcher_FullQueueDrops(t *testing.T) {
	f := newPushFixture(t)
	d := NewDispatcher(f.store, &fakeSender{})
	d.queue = make(chan job, 1) // tiny queue, worker not started
	d.Logf = t.Logf
	if !d.Dispatch(f.order("pending"), Event{Kind: EventCreated}) {
		t.Fatal("first dispatch should fit")
	}
	if d.Dispatch(f.order("pending"), Event{Kind: EventCreated}) {
		t.Error("second dispatch should be dropped")
	}
	d.Stop()
	if d.Dispatch(f.order("pending"), Event{Kind: EventCreated}) {
		t.Error("dispatch after Stop should be dropped")
	}
	d.Stop() // idempotent
}

// The default timezone lookup reads locations.timezone.
func TestDispatcher_UsesLocationTimezone(t *testing.T) {
	f := newPushFixture(t)
	if _, err := time.LoadLocation("America/New_York"); err != nil {
		t.Skip("tzdata unavailable")
	}
	f.db.Exec(`UPDATE locations SET timezone = 'America/New_York' WHERE id = ?`, f.loc1)
	s := &fakeSender{}
	d := NewDispatcher(f.store, s)
	d.Logf = t.Logf
	d.Now = func() time.Time { return time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC) }
	d.Start()
	d.Dispatch(f.order("pending"), Event{Kind: EventCreated})
	d.Stop()
	if len(s.sent) != 1 || !strings.HasSuffix(s.sent[0].Payload.APS.Alert.Body, "pickup 1:45 PM") {
		t.Errorf("sent = %+v", s.sent)
	}
}
