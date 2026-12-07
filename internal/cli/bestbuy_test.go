package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/providers/bestbuy/browser"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

func TestBestBuyProvider_NeedsSetup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfg := config.LoadFromEnv()
	_, err := newServeProviderFactory(nil)["bestbuy"](context.Background(), cfg, "", false)
	require.ErrorIs(t, err, browser.ErrNotSetUp)
	assert.Equal(t, "best buy has no saved sign-in", cleanProviderError(targets.ProviderBestBuy, err))
	assert.Equal(t, ExitCodeAuth, exitCodeForError(err, targets.ProviderBestBuy))

	dir := filepath.Join(home, ".itemize", "bestbuy")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "session.json"), []byte("[]"), 0o600))
	provider, err := NewBestBuyProviderWithLogger(cfg, nil)
	require.NoError(t, err)
	assert.Equal(t, "bestbuy", provider.Name())
	disc, err := DiscoverTargets(cfg)
	require.NoError(t, err)
	assert.True(t, disc.HasBestBuy)

	cfg.Providers.BestBuy.RateLimit = "soon"
	_, err = NewBestBuyProviderWithLogger(cfg, nil)
	require.ErrorContains(t, err, "providers.bestbuy.rate_limit")
}

func TestBestBuySetup_RejectsSyncFlags(t *testing.T) {
	r := NewRouter(RouterDeps{})
	var out, errOut bytes.Buffer
	for _, args := range [][]string{{"bestbuy", "setup", "-days", "3"}, {"bestbuy", "setup", "extra"}} {
		assert.Equal(t, ExitCodeUsage, r.Run(context.Background(), args, nil, &out, &errOut))
	}
	assert.Equal(t, ExitCodeOK, r.Run(context.Background(), []string{"bestbuy", "setup", "-h"}, nil, &out, &errOut))
}

// Signing in again does not help when Best Buy is unreachable.
func TestBestBuyDoctorFailure_FixOnlyForSignIn(t *testing.T) {
	out := bestBuyDoctorFailure(fmt.Errorf("best buy health check failed: %w", browser.ErrSignedOut))
	assert.Equal(t, "best buy sign-in expired", out.Detail)
	assert.Equal(t, "itemize bestbuy setup", out.Fix)

	out = bestBuyDoctorFailure(errors.New("best buy health check failed: best buy had a server error; try again later"))
	assert.Equal(t, "best buy had a server error; try again later", out.Detail)
	assert.Empty(t, out.Fix)
}

func TestRenderDoctorReport_OwnTimeout(t *testing.T) {
	var out bytes.Buffer
	RenderDoctorReport(&out, doctor.Report{Timeout: "15s", Checks: []doctor.CheckResult{{Name: "Costco"}, {Name: "Best Buy", Timeout: "2m30s"}}})
	assert.Contains(t, out.String(), "timeout: 15s, Best Buy: 2m30s")
}
