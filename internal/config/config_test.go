package config

import (
	"strings"
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.ListenAddr != ":8080" || c.ChainID != "thorchain-1" || c.PollInterval != 10*time.Second ||
		c.MaxAmountDeviationBps != 500 || !c.OneClickAssetIDs || !c.IncludeDepositMemo || c.AllowTokenOrigins || c.HasWallet() {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestLoadOverridesAndErrors(t *testing.T) {
	t.Setenv("API_KEYS", " a , b,, ")
	t.Setenv("ALLOWED_ORIGIN_ASSETS", "BTC.BTC")
	t.Setenv("POLL_INTERVAL", "3s")
	t.Setenv("THOR_PRIVATE_KEY", "abc")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.APIKeys) != 2 || c.APIKeys[1] != "b" || c.AllowedOrigins[0] != "BTC.BTC" || c.PollInterval != 3*time.Second || !c.HasWallet() {
		t.Fatalf("overrides not applied: %+v", c)
	}

	t.Setenv("THOR_MNEMONIC", "one two")
	t.Setenv("AFFILIATE_BPS", "50")
	t.Setenv("POLL_INTERVAL", "soon")
	t.Setenv("THORNODE_URL", "thornode.example")
	t.Setenv("ALLOW_TOKEN_ORIGINS", "maybe")
	_, err = Load()
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"only one of THOR_MNEMONIC", "AFFILIATE_BPS requires AFFILIATE", "POLL_INTERVAL", "THORNODE_URL", "ALLOW_TOKEN_ORIGINS"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}
