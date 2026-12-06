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
