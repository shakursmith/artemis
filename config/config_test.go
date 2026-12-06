package config

import "testing"

// TestEffectiveTaxProvider checks the TAX_PROVIDER / STRIPE_SECRET_KEY gating:
// Stripe only runs when it's selected AND a key is present.
func TestEffectiveTaxProvider(t *testing.T) {
	cases := []struct {
		provider, key, want string
	}{
		{"", "", "manual"},
		{"manual", "sk_test_x", "manual"},
		{"stripe", "", "manual"}, // selected but no key → safe fallback
		{"stripe", "sk_test_x", "stripe"},
		{"avalara", "sk_test_x", "manual"}, // unknown provider
	}
	for _, c := range cases {
		cfg := &Config{TaxProvider: c.provider, StripeSecretKey: c.key}
		if got := cfg.EffectiveTaxProvider(); got != c.want {
			t.Errorf("provider=%q key=%q → %q, want %q", c.provider, c.key, got, c.want)
		}
	}
}

func TestLoad_TaxProviderFromEnv(t *testing.T) {
	t.Setenv("TAX_PROVIDER", " Stripe ")
	t.Setenv("STRIPE_SECRET_KEY", "sk_test_abc")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.TaxProvider != "stripe" || cfg.StripeSecretKey != "sk_test_abc" {
		t.Errorf("got provider=%q key=%q", cfg.TaxProvider, cfg.StripeSecretKey)
	}
	if cfg.EffectiveTaxProvider() != "stripe" {
		t.Errorf("effective provider = %q, want stripe", cfg.EffectiveTaxProvider())
	}
}

// TestValidate_GoveeOptional guards the rule that Artemis must boot without
// any Govee credentials.
func TestValidate_GoveeOptional(t *testing.T) {
	cfg := &Config{GoveeAPIKey: ""}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate() with no Govee key = %v, want nil", err)
	}
}

// TestAPNsConfigured: real pushes need all four APNs settings; any one
// missing means the log-only sender (MO-030).
func TestAPNsConfigured(t *testing.T) {
	full := Config{APNsKeyPath: "/k.p8", APNsKeyID: "KEY", APNsTeamID: "TEAM", APNsBundleID: "com.x"}
	if !full.APNsConfigured() {
		t.Error("all four set → configured")
	}
	for _, strip := range []func(*Config){
		func(c *Config) { c.APNsKeyPath = "" },
		func(c *Config) { c.APNsKeyID = "" },
		func(c *Config) { c.APNsTeamID = "" },
		func(c *Config) { c.APNsBundleID = "" },
	} {
		c := full
		strip(&c)
		if c.APNsConfigured() {
			t.Errorf("missing one field should not be configured: %+v", c)
		}
	}
}

func TestLoad_APNsFromEnv(t *testing.T) {
	t.Setenv("APNS_KEY_PATH", " /keys/AuthKey.p8 ")
	t.Setenv("APNS_KEY_ID", "ABC123DEFG")
	t.Setenv("APNS_TEAM_ID", "TEAM123456")
	t.Setenv("APNS_BUNDLE_ID", "com.example.apollo")
	t.Setenv("APNS_USE_SANDBOX", "true")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.APNsKeyPath != "/keys/AuthKey.p8" || cfg.APNsKeyID != "ABC123DEFG" || cfg.APNsTeamID != "TEAM123456" ||
		cfg.APNsBundleID != "com.example.apollo" || !cfg.APNsUseSandbox {
		t.Errorf("unexpected APNs config: %+v", cfg)
	}
	if !cfg.APNsConfigured() {
		t.Error("expected APNsConfigured")
	}
}
