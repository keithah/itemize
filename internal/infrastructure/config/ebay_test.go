package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadFromEnv_Ebay(t *testing.T) {
	t.Setenv("EBAY_LOOKBACK_DAYS", "30")
	t.Setenv("EBAY_MAX_ORDERS", "5")
	t.Setenv("EBAY_COOKIE_FILE", "/tmp/ebay-cookies.json")

	cfg := LoadFromEnv()
	eb := cfg.Providers.Ebay
	assert.True(t, eb.IsEnabled())
	assert.Equal(t, 30, eb.LookbackDays)
	assert.Equal(t, 5, eb.MaxOrders)
	assert.Equal(t, "/tmp/ebay-cookies.json", eb.CookieFile)
}

func TestEbayConfig_IsEnabledDefaultsTrue(t *testing.T) {
	assert.True(t, EbayConfig{}.IsEnabled())
	off := false
	assert.False(t, EbayConfig{Enabled: &off}.IsEnabled())
}

func TestEbayConfig_RateLimitDuration(t *testing.T) {
	d, err := EbayConfig{}.RateLimitDuration()
	require.NoError(t, err)
	assert.Zero(t, d, "empty means provider default")

	d, err = EbayConfig{RateLimit: "2s"}.RateLimitDuration()
	require.NoError(t, err)
	assert.Equal(t, 2*time.Second, d)

	_, err = EbayConfig{RateLimit: "fast"}.RateLimitDuration()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "providers.ebay.rate_limit")

	_, err = EbayConfig{RateLimit: "-1s"}.RateLimitDuration()
	require.Error(t, err)
}

func TestLoad_EbayYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
providers:
  ebay:
    enabled: false
    rate_limit: 3s
    lookback_days: 21
    max_orders: 4
    cookie_file: /tmp/ebay.json
    owner: Shared
`), 0o600))
	cfg, err := Load(path)
	require.NoError(t, err)
	eb := cfg.Providers.Ebay
	assert.False(t, eb.IsEnabled())
	assert.Equal(t, "3s", eb.RateLimit)
	assert.Equal(t, 21, eb.LookbackDays)
	assert.Equal(t, 4, eb.MaxOrders)
	assert.Equal(t, "/tmp/ebay.json", eb.CookieFile)
	assert.Equal(t, "Shared", cfg.ResolveOwner("ebay", ""))
	assert.Contains(t, cfg.ConfiguredOwners(), OwnerConfigEntry{Provider: "ebay", Owner: "Shared"})
}

func TestLoadOrEnv_EbayCookieFileEnvFillsUnsetConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("EBAY_COOKIE_FILE", " /tmp/env.json ")
	path := filepath.Join(t.TempDir(), "config.yaml")

	require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
	assert.Equal(t, "/tmp/env.json", LoadOrEnv_WithPath(path).Providers.Ebay.CookieFile)

	require.NoError(t, os.WriteFile(path, []byte("providers:\n  ebay:\n    cookie_file: /tmp/yaml.json\n"), 0o600))
	assert.Equal(t, "/tmp/yaml.json", LoadOrEnv_WithPath(path).Providers.Ebay.CookieFile)
}

func TestOwnersFile_EbayRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owners.yaml")
	require.NoError(t, UpdateOwnersInFile(path, []OwnerUpdate{{Provider: "ebay", Owner: "Shared"}}))
	cfg := &Config{}
	require.NoError(t, MergeOwnersFromFile(cfg, path))
	assert.Equal(t, "Shared", cfg.ResolveOwner("ebay", ""))

	require.Error(t, UpdateOwnersInFile(path, []OwnerUpdate{{Provider: "ebay", Account: "main", Owner: "Shared"}}))
}
