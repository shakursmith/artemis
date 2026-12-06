package push

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- helpers ------------------------------------------------------------------

// newTestKey makes a P-256 key like the .p8 keys Apple issues.
func newTestKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// p8PEM encodes a key the way a downloaded AuthKey_XXXX.p8 file looks.
func p8PEM(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

// verifyJWT checks an ES256 JWT against pub and returns header + claims JSON.
func verifyJWT(t *testing.T, token string, pub *ecdsa.PublicKey) (header, claims map[string]any) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt has %d parts", len(parts))
	}
	enc := base64.RawURLEncoding
	decodeJSON := func(s string) map[string]any {
		raw, err := enc.DecodeString(s)
		if err != nil {
			t.Fatalf("jwt base64: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("jwt json: %v", err)
		}
		return m
	}
	sig, err := enc.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		t.Fatalf("jwt signature: len=%d err=%v", len(sig), err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("jwt signature does not verify")
	}
	return decodeJSON(parts[0]), decodeJSON(parts[1])
}

// fakeAPNs is an HTTP/2 TLS server that records requests and answers with
// a scripted status/reason.
type fakeAPNs struct {
	srv *httptest.Server

	mu       sync.Mutex
	requests []recordedRequest
	status   int
	reason   string
}

type recordedRequest struct {
	Proto  string
	Path   string
	Header http.Header
	Body   []byte
}

func newFakeAPNs(t *testing.T) *fakeAPNs {
	t.Helper()
	f := &fakeAPNs{status: http.StatusOK}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, recordedRequest{Proto: r.Proto, Path: r.URL.Path, Header: r.Header.Clone(), Body: body})
		status, reason := f.status, f.reason
		f.mu.Unlock()
		w.Header().Set("apns-id", "test-id")
		w.WriteHeader(status)
		if reason != "" {
			json.NewEncoder(w).Encode(map[string]string{"reason": reason})
		}
	}))
	f.srv.EnableHTTP2 = true
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPNs) respond(status int, reason string) {
	f.mu.Lock()
	f.status, f.reason = status, reason
	f.mu.Unlock()
}

func (f *fakeAPNs) last(t *testing.T) recordedRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		t.Fatal("no request reached fake APNs")
	}
	return f.requests[len(f.requests)-1]
}

// newTestSender points an APNsSender at the fake server for both gateways
// (with distinct path prefixes so tests can tell which gateway was used).
func newTestSender(t *testing.T, f *fakeAPNs, key *ecdsa.PrivateKey, sandboxOnly bool) *APNsSender {
	t.Helper()
	s, err := NewAPNsSender(APNsConfig{Key: key, KeyID: "KEY123", TeamID: "TEAM456", BundleID: "com.pantheon.apollo", UseSandbox: sandboxOnly},
		f.srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	s.productionURL = f.srv.URL + "/prod"
	s.sandboxURL = f.srv.URL + "/sandbox"
	return s
}

const testToken = "740f4707bebcf74f9b7c25d48e3358945f6aa01da5ddb387462c7eaf61bb78ad"

func testNotification(env string) Notification {
	return Notification{
		Token: testToken, Environment: env, Priority: 10, CollapseID: "order-1-new_order",
		Payload: Payload{
			APS:  APS{Alert: Alert{Title: "New order #A1B2", Body: "3 items · $24.00"}, Sound: "default", InterruptionLevel: "time-sensitive", ThreadID: "order-1"},
			Type: "new_order", OrderID: "1", LocationID: "loc", Status: "pending",
		},
	}
}

// --- tests ----------------------------------------------------------------------

// TestAPNsSender_PushRequest checks the full request: HTTP/2, path, headers,
// payload JSON, and a valid ES256 JWT with the right claims.
func TestAPNsSender_PushRequest(t *testing.T) {
	f := newFakeAPNs(t)
	key := newTestKey(t)
	s := newTestSender(t, f, key, false)
	fixed := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return fixed }

	if err := s.Send(context.Background(), testNotification(EnvProduction)); err != nil {
		t.Fatalf("Send: %v", err)
	}
	req := f.last(t)
	if req.Proto != "HTTP/2.0" {
		t.Errorf("proto = %s, want HTTP/2.0", req.Proto)
	}
	if req.Path != "/prod/3/device/"+testToken {
		t.Errorf("path = %s", req.Path)
	}
	for k, want := range map[string]string{
		"apns-topic":       "com.pantheon.apollo",
		"apns-push-type":   "alert",
		"apns-priority":    "10",
		"apns-collapse-id": "order-1-new_order",
	} {
		if got := req.Header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}

	auth := req.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "bearer ") {
		t.Fatalf("authorization = %q", auth)
	}
	header, claims := verifyJWT(t, strings.TrimPrefix(auth, "bearer "), &key.PublicKey)
	if header["alg"] != "ES256" || header["kid"] != "KEY123" {
		t.Errorf("jwt header = %v", header)
	}
	if claims["iss"] != "TEAM456" || claims["iat"] != float64(fixed.Unix()) {
		t.Errorf("jwt claims = %v", claims)
	}

	var body map[string]any
	if err := json.Unmarshal(req.Body, &body); err != nil {
		t.Fatalf("payload: %v", err)
	}
	aps := body["aps"].(map[string]any)
	alert := aps["alert"].(map[string]any)
	if alert["title"] != "New order #A1B2" || aps["sound"] != "default" || aps["thread-id"] != "order-1" ||
		aps["interruption-level"] != "time-sensitive" || body["type"] != "new_order" || body["orderId"] != "1" ||
		body["locationId"] != "loc" || body["status"] != "pending" {
		t.Errorf("payload = %s", req.Body)
	}
	if _, ok := body["reason"]; ok {
		t.Error("reason should be omitted when empty")
	}
}

// Tokens go to the gateway they were registered for, unless only the
// sandbox is configured.
func TestAPNsSender_GatewayRouting(t *testing.T) {
	f := newFakeAPNs(t)
	key := newTestKey(t)
	s := newTestSender(t, f, key, false)
	s.Send(context.Background(), testNotification(EnvSandbox))
	if p := f.last(t).Path; !strings.HasPrefix(p, "/sandbox/") {
		t.Errorf("sandbox token went to %s", p)
	}
	sandboxOnly := newTestSender(t, f, key, true)
	sandboxOnly.Send(context.Background(), testNotification(EnvProduction))
	if p := f.last(t).Path; !strings.HasPrefix(p, "/sandbox/") {
		t.Errorf("APNS_USE_SANDBOX: production token went to %s", p)
	}
}

// The JWT is reused for ~50 minutes, then re-signed.
func TestAPNsSender_JWTCaching(t *testing.T) {
	f := newFakeAPNs(t)
	s := newTestSender(t, f, newTestKey(t), false)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	s.Send(context.Background(), testNotification(EnvProduction))
	first := f.last(t).Header.Get("Authorization")
	now = now.Add(49 * time.Minute)
	s.Send(context.Background(), testNotification(EnvProduction))
	if got := f.last(t).Header.Get("Authorization"); got != first {
		t.Error("JWT should be reused within 50 minutes")
	}
	now = now.Add(2 * time.Minute)
	s.Send(context.Background(), testNotification(EnvProduction))
	if got := f.last(t).Header.Get("Authorization"); got == first {
		t.Error("JWT should be refreshed after 50 minutes")
	}
}

// Error mapping: which answers mark the token dead.
func TestAPNsSender_Errors(t *testing.T) {
	cases := []struct {
		status      int
		reason      string
		env         string
		sandboxOnly bool
		dead        bool
	}{
		{http.StatusGone, "Unregistered", EnvProduction, false, true},
		{http.StatusGone, "", EnvProduction, false, true},
		{http.StatusBadRequest, "BadDeviceToken", EnvSandbox, false, true},
		// A production token sent to the sandbox (sandbox-only mode) is
		// "bad" there but fine in production → keep it.
		{http.StatusBadRequest, "BadDeviceToken", EnvProduction, true, false},
		{http.StatusTooManyRequests, "TooManyRequests", EnvProduction, false, false},
		{http.StatusInternalServerError, "InternalServerError", EnvProduction, false, false},
		{http.StatusBadRequest, "BadCollapseId", EnvProduction, false, false},
	}
	for _, c := range cases {
		f := newFakeAPNs(t)
		f.respond(c.status, c.reason)
		s := newTestSender(t, f, newTestKey(t), c.sandboxOnly)
		err := s.Send(context.Background(), testNotification(c.env))
		var se *SendError
		if !errors.As(err, &se) {
			t.Fatalf("%d %s: want *SendError, got %v", c.status, c.reason, err)
		}
		if se.StatusCode != c.status || se.Reason != c.reason || IsDeadToken(err) != c.dead {
			t.Errorf("%d %s (%s, sandboxOnly=%v): got %+v, dead=%v want %v", c.status, c.reason, c.env, c.sandboxOnly, se, IsDeadToken(err), c.dead)
		}
	}
}

// A rejected provider token is dropped so the next send signs a new one.
func TestAPNsSender_ExpiredProviderTokenResigns(t *testing.T) {
	f := newFakeAPNs(t)
	s := newTestSender(t, f, newTestKey(t), false)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	f.respond(http.StatusForbidden, "ExpiredProviderToken")
	s.Send(context.Background(), testNotification(EnvProduction))
	first := f.last(t).Header.Get("Authorization")
	now = now.Add(time.Second) // new iat → different token
	f.respond(http.StatusOK, "")
	if err := s.Send(context.Background(), testNotification(EnvProduction)); err != nil {
		t.Fatal(err)
	}
	if f.last(t).Header.Get("Authorization") == first {
		t.Error("expected a freshly signed JWT after ExpiredProviderToken")
	}
}

func TestParseP8Key(t *testing.T) {
	key := newTestKey(t)
	parsed, err := ParseP8Key(p8PEM(t, key))
	if err != nil {
		t.Fatal(err)
	}
	if !parsed.Equal(key) {
		t.Error("parsed key differs")
	}
	if _, err := ParseP8Key([]byte("not a pem")); err == nil {
		t.Error("garbage should fail")
	}
}

// NewSenderFromSettings: real sender only with full config and a good key;
// anything else falls back to LogSender without crashing.
func TestNewSenderFromSettings(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "AuthKey.p8")
	os.WriteFile(good, p8PEM(t, newTestKey(t)), 0o600)
	bad := filepath.Join(dir, "bad.p8")
	os.WriteFile(bad, []byte("nope"), 0o600)

	full := Settings{KeyPath: good, KeyID: "K", TeamID: "T", BundleID: "com.x"}
	if _, ok := NewSenderFromSettings(full, nil).(*APNsSender); !ok {
		t.Error("full config should give an APNsSender")
	}
	for name, s := range map[string]Settings{
		"empty":       {},
		"no bundle":   {KeyPath: good, KeyID: "K", TeamID: "T"},
		"bad key":     {KeyPath: bad, KeyID: "K", TeamID: "T", BundleID: "com.x"},
		"missing key": {KeyPath: filepath.Join(dir, "missing.p8"), KeyID: "K", TeamID: "T", BundleID: "com.x"},
	} {
		if _, ok := NewSenderFromSettings(s, nil).(LogSender); !ok {
			t.Errorf("%s: want LogSender", name)
		}
	}
}

func TestLogSender_LogsWouldBePush(t *testing.T) {
	var lines []string
	s := LogSender{Logf: func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}}
	if err := s.Send(context.Background(), testNotification(EnvSandbox)); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "740f4707…") || !strings.Contains(lines[0], "New order #A1B2") ||
		!strings.Contains(lines[0], "type=new_order") || strings.Contains(lines[0], testToken) {
		t.Errorf("log line = %v", lines)
	}
}
