package push

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
)

// APNs gateways. Tokens from Xcode/debug builds only work on the sandbox
// gateway; TestFlight/App Store tokens only on production.
const (
	ProductionGateway = "https://api.push.apple.com"
	SandboxGateway    = "https://api.sandbox.push.apple.com"
)

// jwtLifetime is how long a provider token is reused. Apple rejects tokens
// older than one hour (403 ExpiredProviderToken) and throttles refreshing
// more often than every 20 minutes, so ~50 minutes sits safely in between.
const jwtLifetime = 50 * time.Minute

// APNsConfig is what's needed to talk to APNs with token-based auth.
type APNsConfig struct {
	// Key is the parsed .p8 signing key (ES256 / P-256). See LoadP8Key.
	Key    *ecdsa.PrivateKey
	KeyID  string // 10-char Key ID shown next to the key in the developer portal
	TeamID string // Apple Developer Team ID
	// BundleID is sent as apns-topic.
	BundleID string
	// UseSandbox = only the sandbox gateway is configured (local dev), so
	// every token is sent there regardless of its registered environment.
	UseSandbox bool
}

// APNsSender sends notifications to Apple over HTTP/2.
//
// Implementation choice: stdlib net/http. Go's default transport speaks
// HTTP/2 automatically over TLS (ALPN "h2"), which is all APNs needs, so we
// avoid a third-party APNs library and its dependency tree. A single
// http.Client reuses one HTTP/2 connection per gateway, as Apple recommends.
type APNsSender struct {
	cfg    APNsConfig
	client *http.Client

	// productionURL / sandboxURL default to Apple's gateways; tests point
	// them at an httptest server.
	productionURL string
	sandboxURL    string

	// now is the clock for JWT issued-at / caching (tests override it).
	now func() time.Time

	mu       sync.Mutex
	jwt      string
	jwtIssue time.Time
}

// NewAPNsSender builds a sender for real APNs. client may be nil to use a
// default client with a 15s timeout.
func NewAPNsSender(cfg APNsConfig, client *http.Client) (*APNsSender, error) {
	if cfg.Key == nil || cfg.KeyID == "" || cfg.TeamID == "" || cfg.BundleID == "" {
		return nil, errors.New("apns: key, key ID, team ID and bundle ID are all required")
	}
	if client == nil {
		// http.Transport negotiates HTTP/2 over TLS by default (ForceAttemptHTTP2
		// is set on DefaultTransport); a clone keeps that behavior.
		client = &http.Client{Timeout: 15 * time.Second, Transport: http.DefaultTransport.(*http.Transport).Clone()}
	}
	return &APNsSender{
		cfg:           cfg,
		client:        client,
		productionURL: ProductionGateway,
		sandboxURL:    SandboxGateway,
		now:           time.Now,
	}, nil
}

// LoadP8Key reads and parses an APNs Auth Key (.p8, PKCS#8 PEM, P-256).
func LoadP8Key(path string) (*ecdsa.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read APNs key: %w", err)
	}
	return ParseP8Key(raw)
}

// ParseP8Key parses the PEM contents of a .p8 key.
func ParseP8Key(pemBytes []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("APNs key: no PEM block found")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("APNs key: %w", err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("APNs key: not an ECDSA key")
	}
	return key, nil
}

// gatewayFor picks the base URL for a token's environment.
func (s *APNsSender) gatewayFor(env string) string {
	if s.cfg.UseSandbox || env == EnvSandbox {
		return s.sandboxURL
	}
	return s.productionURL
}

// Send POSTs one notification to /3/device/<token>.
//
// Errors: a *SendError for any non-200 answer from APNs (DeadToken set when
// the registration should be removed), or a wrapped transport error.
func (s *APNsSender) Send(ctx context.Context, n Notification) error {
	body, err := json.Marshal(n.Payload)
	if err != nil {
		return fmt.Errorf("apns: encode payload: %w", err)
	}
	token, err := s.providerToken()
	if err != nil {
		return err
	}

	gateway := s.gatewayFor(n.Environment)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gateway+"/3/device/"+n.Token, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("apns: build request: %w", err)
	}
	priority := n.Priority
	if priority == 0 {
		priority = 10
	}
	req.Header.Set("authorization", "bearer "+token)
	req.Header.Set("apns-topic", s.cfg.BundleID)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("apns-priority", strconv.Itoa(priority))
	if n.CollapseID != "" {
		req.Header.Set("apns-collapse-id", n.CollapseID)
	}
	req.Header.Set("content-type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("apns: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		io.Copy(io.Discard, resp.Body) // let the connection be reused
		return nil
	}

	// Error bodies look like {"reason":"BadDeviceToken"} (410 adds "timestamp").
	var apnsErr struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&apnsErr)
	se := &SendError{StatusCode: resp.StatusCode, Reason: apnsErr.Reason}

	switch {
	case resp.StatusCode == http.StatusGone || apnsErr.Reason == "Unregistered":
		// The app was uninstalled / the token expired.
		se.DeadToken = true
	case apnsErr.Reason == "BadDeviceToken":
		// Only trust BadDeviceToken from the token's own gateway. With
		// UseSandbox a production token is (deliberately) sent to the
		// sandbox, where it's "bad" but still valid in production.
		se.DeadToken = !(s.cfg.UseSandbox && n.Environment == EnvProduction)
	case apnsErr.Reason == "ExpiredProviderToken" || apnsErr.Reason == "InvalidProviderToken":
		// Our JWT was rejected: drop it so the next send signs a fresh one.
		s.mu.Lock()
		s.jwt = ""
		s.mu.Unlock()
	}
	return se
}

// providerToken returns the cached JWT, signing a new one when it's older
// than jwtLifetime.
func (s *APNsSender) providerToken() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.jwt != "" && now.Sub(s.jwtIssue) < jwtLifetime {
		return s.jwt, nil
	}
	tok, err := signJWT(s.cfg.Key, s.cfg.KeyID, s.cfg.TeamID, now)
	if err != nil {
		return "", err
	}
	s.jwt, s.jwtIssue = tok, now
	return tok, nil
}

// signJWT builds the APNs provider token: an ES256 JWT with header
// {"alg":"ES256","kid":<key id>} and claims {"iss":<team id>,"iat":<unix>}.
// Done by hand (it's ~20 lines) rather than pulling in a JWT library.
func signJWT(key *ecdsa.PrivateKey, keyID, teamID string, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	header, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": keyID})
	claims, _ := json.Marshal(map[string]any{"iss": teamID, "iat": now.Unix()})
	signingInput := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)

	digest := sha256.Sum256([]byte(signingInput))
	r, sVal, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", fmt.Errorf("apns: sign JWT: %w", err)
	}
	// JWS ES256 signatures are r || s, each left-padded to 32 bytes (not ASN.1).
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	sVal.FillBytes(sig[32:])
	return signingInput + "." + enc.EncodeToString(sig), nil
}

// Settings are the APNS_* env vars (config.Config fields), kept as a plain
// struct so push doesn't depend on the config package.
type Settings struct {
	KeyPath, KeyID, TeamID, BundleID string
	UseSandbox                       bool
}

// NewSenderFromSettings returns an APNsSender when every setting is present
// and the key loads, and a LogSender otherwise. A missing or broken key is
// logged, never fatal (contract "Server configuration"): device
// registration and the rest of the server keep working.
func NewSenderFromSettings(s Settings, logf func(format string, args ...any)) Sender {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if s.KeyPath == "" || s.KeyID == "" || s.TeamID == "" || s.BundleID == "" {
		logf("🔔 APNs not configured (APNS_KEY_PATH / APNS_KEY_ID / APNS_TEAM_ID / APNS_BUNDLE_ID) — push notifications are log-only")
		return LogSender{}
	}
	key, err := LoadP8Key(s.KeyPath)
	if err != nil {
		logf("⚠️ APNs key at %s could not be loaded (%v) — push notifications are log-only", s.KeyPath, err)
		return LogSender{}
	}
	sender, err := NewAPNsSender(APNsConfig{Key: key, KeyID: s.KeyID, TeamID: s.TeamID, BundleID: s.BundleID, UseSandbox: s.UseSandbox}, nil)
	if err != nil {
		logf("⚠️ APNs sender setup failed (%v) — push notifications are log-only", err)
		return LogSender{}
	}
	gateways := "production + sandbox (by token environment)"
	if s.UseSandbox {
		gateways = "sandbox only"
	}
	logf("🔔 APNs push enabled for %s via %s", s.BundleID, gateways)
	return sender
}
