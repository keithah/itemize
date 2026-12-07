package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBestBuyConfig(t *testing.T) {
	t.Setenv("BESTBUY_LOOKBACK_DAYS", "30")
	t.Setenv("BESTBUY_MAX_ORDERS", "5")
	env := LoadFromEnv().Providers.BestBuy
	assert.True(t, env.IsEnabled())
	assert.Equal(t, 30, env.LookbackDays)
	assert.Equal(t, 5, env.MaxOrders)
	assert.True(t, BestBuyConfig{}.IsEnabled())

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("providers:\n  bestbuy:\n    enabled: false\n    rate_limit: 3s\n    browser_path: /b\n    owner: Shared\n"), 0o600))
	cfg, err := Load(path)
	require.NoError(t, err)
	assert.False(t, cfg.Providers.BestBuy.IsEnabled())
	assert.Equal(t, "/b", cfg.Providers.BestBuy.BrowserPath)
	d, err := cfg.Providers.BestBuy.RateLimitDuration()
	require.NoError(t, err)
	assert.Equal(t, 3*time.Second, d)
	_, err = BestBuyConfig{RateLimit: "-1s"}.RateLimitDuration()
	require.ErrorContains(t, err, "providers.bestbuy.rate_limit")
	assert.Equal(t, "Shared", cfg.ResolveOwner("bestbuy", ""))
	assert.Contains(t, cfg.ConfiguredOwners(), OwnerConfigEntry{Provider: "bestbuy", Owner: "Shared"})
}
