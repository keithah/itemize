package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

const testEbayCookies = `[{"name":"fake","value":"COOKIE-VALUE","domain":".ebay.com","path":"/"}]`

// setTestHome points the home directory at a temporary one. Windows uses
// USERPROFILE.
func setTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

// ebayTestConfig returns a config that points at cookieFile. HOME is a
// temporary directory, so no test reads the real ~/.ebay-api.
func ebayTestConfig(t *testing.T, cookieFile string) *config.Config {
	t.Helper()
	setTestHome(t)
	cfg := &config.Config{}
	cfg.Providers.Ebay.CookieFile = cookieFile
	return cfg
}

func writeEbayCookies(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cookies.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// stubEbayHTTP answers every request of the default transport, which ebay-go
// uses, so no test reaches eBay. It returns the number of requests made.
func stubEbayHTTP(t *testing.T, status int, header http.Header, body string) *int {
	t.Helper()
	calls := 0
	original := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if header == nil {
			header = http.Header{}
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	return &calls
}

func TestNewEbayProvider(t *testing.T) {
	cfg := ebayTestConfig(t, writeEbayCookies(t, testEbayCookies))
	cfg.Providers.Ebay.RateLimit = "5s"
	provider, err := NewEbayProviderWithLogger(cfg, nil)
	require.NoError(t, err)
	assert.Equal(t, "ebay", provider.Name())
	assert.Equal(t, "eBay", provider.DisplayName())
	assert.Equal(t, 5*time.Second, provider.GetRateLimit())
}

func TestNewEbayProvider_ErrorsOmitCookiePath(t *testing.T) {
	cfg := ebayTestConfig(t, filepath.Join(t.TempDir(), "secret-username", "cookies.json"))
	_, err := NewEbayProviderWithLogger(cfg, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-username", "cookie paths must not reach telemetry")
	assert.Contains(t, err.Error(), "cookie file not found")
	assert.Equal(t, ExitCodeAuth, exitCodeForError(err, "ebay"), "a missing sign-in is an auth failure, as for Home Depot")
}

func TestNewEbayProvider_InvalidCookieContentOmitted(t *testing.T) {
	path := writeEbayCookies(t, `{"not":"SECRET-COOKIE-VALUE"`)
	_, err := NewEbayProviderWithLogger(ebayTestConfig(t, path), nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "SECRET-COOKIE-VALUE")
	assert.NotContains(t, err.Error(), path)
}

func TestNewEbayProvider_InvalidRateLimit(t *testing.T) {
	cfg := ebayTestConfig(t, "")
	cfg.Providers.Ebay.RateLimit = "soon"
	_, err := NewEbayProviderWithLogger(cfg, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "providers.ebay.rate_limit")
}

func TestHasEbayCredentials(t *testing.T) {
	cfg := ebayTestConfig(t, "")
	ok, detail := HasEbayCredentials(cfg)
	assert.False(t, ok)
	assert.Contains(t, detail, filepath.Join("~", ".ebay-api", "cookies.json"))

	cfg.Providers.Ebay.CookieFile = writeEbayCookies(t, testEbayCookies)
	ok, _ = HasEbayCredentials(cfg)
	assert.True(t, ok)
}

func TestServeProviderFactory_IncludesEbay(t *testing.T) {
	factory, ok := newServeProviderFactory(nil)["ebay"]
	require.True(t, ok, "POST /api/sync with provider=ebay must be accepted")

	cfg := ebayTestConfig(t, writeEbayCookies(t, testEbayCookies))
	provider, err := factory(context.Background(), cfg, "", false)
	require.NoError(t, err)
	assert.Equal(t, "ebay", provider.Name())
}

func TestCreateProviderForTarget_Ebay(t *testing.T) {
	cfg := ebayTestConfig(t, writeEbayCookies(t, testEbayCookies))
	provider, err := createProviderForTarget(context.Background(), cfg, nil, targets.Target{Provider: targets.ProviderEbay})
	require.NoError(t, err)
	assert.Equal(t, "ebay", provider.Name())
}

func TestCheckEbayDoctor(t *testing.T) {
	target := targets.Target{Provider: targets.ProviderEbay, DisplayName: "eBay", Configured: true}
	signedOut := http.Header{"Location": {"https://signin.ebay.com/signin/"}}

	t.Run("offline checks only the file", func(t *testing.T) {
		calls := stubEbayHTTP(t, http.StatusFound, signedOut, "")
		cfg := ebayTestConfig(t, writeEbayCookies(t, testEbayCookies))
		outcome := checkConcreteProvider(context.Background(), cfg, target, true, nil)
		assert.Equal(t, doctor.StatusOK, outcome.Status)
		assert.Contains(t, outcome.Detail, "offline")
		assert.Zero(t, *calls)
	})

	t.Run("signed in", func(t *testing.T) {
		calls := stubEbayHTTP(t, http.StatusOK, nil, `{"isSignin":true,"modules":{"RIVER":[{"moduleLocator":"ALL_TRANSACTIONS","data":{"items":[]}}]}}`)
		cfg := ebayTestConfig(t, writeEbayCookies(t, testEbayCookies))
		outcome := checkConcreteProvider(context.Background(), cfg, target, false, nil)
		assert.Equal(t, doctor.ProviderOutcome{Status: doctor.StatusOK, Detail: "valid"}, outcome)
		assert.Equal(t, 1, *calls)
	})

	t.Run("signed out", func(t *testing.T) {
		stubEbayHTTP(t, http.StatusFound, signedOut, "")
		path := writeEbayCookies(t, testEbayCookies)
		outcome := checkConcreteProvider(context.Background(), ebayTestConfig(t, path), target, false, nil)
		assert.Equal(t, doctor.StatusFail, outcome.Status)
		assert.Equal(t, "ebay sign-in expired", outcome.Detail, "the Fix line already names the command")
		assert.Equal(t, targets.FixCommand(targets.ProviderEbay, "", path), outcome.Fix)
	})

	t.Run("unreadable and missing cookie files", func(t *testing.T) {
		calls := stubEbayHTTP(t, http.StatusFound, signedOut, "")
		outcome := checkConcreteProvider(context.Background(), ebayTestConfig(t, writeEbayCookies(t, "{")), target, false, nil)
		assert.Equal(t, doctor.StatusFail, outcome.Status)
		assert.Equal(t, "ebay cookie file is empty or invalid", outcome.Detail)

		outcome = checkConcreteProvider(context.Background(), ebayTestConfig(t, ""), target, false, nil)
		assert.Equal(t, doctor.StatusFail, outcome.Status)
		assert.Equal(t, "itemize ebay setup", outcome.Fix)
		assert.Zero(t, *calls)
	})
}

// Users who never set up eBay must see no eBay attempt or failure.
func TestRunMultiSync_EbayWithoutCookieFileIsSkipped(t *testing.T) {
	cfg := ebayTestConfig(t, "")
	var ran []string
	deps := MultiSyncDeps{
		Discover: func(cfg *config.Config) (targets.Discovery, error) {
			hasEbay, detail := HasEbayCredentials(cfg)
			return targets.Discovery{HasCostco: true, HasEbay: hasEbay, EbayDetail: detail}, nil
		},
		Preflight: func(context.Context) (sync.PreflightSummary, error) {
			return sync.PreflightSummary{TotalCategories: 1, EligibleCategories: 1}, nil
		},
		RunTarget: func(_ context.Context, target targets.Target, _ map[string]bool) (*sync.Result, error) {
			ran = append(ran, target.Provider)
			return &sync.Result{}, nil
		},
	}

	res, err := RunMultiSyncWithDeps(context.Background(), cfg, MultiSyncFlags{DryRun: true}, nil, deps, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, []string{"costco"}, ran)
	assert.Zero(t, res.FailedTargets)

	// Naming eBay explicitly reports the missing sign-in, without a fetch.
	ran = nil
	res, err = RunMultiSyncWithDeps(context.Background(), cfg, MultiSyncFlags{DryRun: true, Providers: "ebay"}, nil, deps, io.Discard)
	require.NoError(t, err)
	assert.Empty(t, ran)
	require.Len(t, res.Targets, 1)
	assert.Equal(t, "itemize ebay setup", res.Targets[0].FixHint)
}

func TestDiscoverTargets_Ebay(t *testing.T) {
	cfg := ebayTestConfig(t, "")
	t.Setenv("ITEMIZE_TARGET_DIR", t.TempDir())
	t.Setenv("COSTCO_TEST_CONFIG_PATH", t.TempDir())

	disc, err := DiscoverTargets(cfg)
	require.NoError(t, err)
	assert.False(t, disc.HasEbay)
	assert.Contains(t, disc.EbayDetail, "not found")

	cfg.Providers.Ebay.CookieFile = writeEbayCookies(t, testEbayCookies)
	disc, err = DiscoverTargets(cfg)
	require.NoError(t, err)
	assert.True(t, disc.HasEbay)
}

// eBay's fix command names a cookie file, so it must never name Amazon's:
// setup would overwrite it.
func TestEbayFixUsesOwnCookieFile(t *testing.T) {
	cfg := &config.Config{}
	cfg.Providers.Amazon.CookieFile = "/a.json"
	assert.Equal(t, "", providerCookieFile(cfg, "ebay"))
	assert.Equal(t, "/a.json", providerCookieFile(cfg, "amazon"))

	authErr := errors.New("ebay sign-in expired")
	multi := &sync.MultiRunResult{Targets: []sync.TargetRunResult{{
		Target: targets.Target{Provider: targets.ProviderEbay, DisplayName: "eBay", Configured: true},
		Result: &sync.Result{ErrorCount: 1, NonOrderErrors: []error{authErr}},
	}}}
	out, err := buildMultiSyncJSONOutput(cfg, MultiSyncFlags{JSON: true}, multi, nil, time.Now(), 0)
	require.NoError(t, err)
	require.Len(t, out.ActionRequired.AuthErrors, 1)
	assert.Equal(t, "itemize ebay setup", out.ActionRequired.AuthErrors[0].Fix)
}

func TestRouter_EbayCookieFileFlag(t *testing.T) {
	r := newTestRouter(t, RouterDeps{
		RunProviderSync: func(_ context.Context, cfg *config.Config, _ *slog.Logger, _, _ string, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
			assert.Equal(t, "/tmp/ebay.json", cfg.Providers.Ebay.CookieFile)
			assert.Empty(t, cfg.Providers.Amazon.CookieFile)
			assert.Empty(t, cfg.Providers.HomeDepot.CookieFile)
			return nil, errors.New("ebay sign-in expired")
		},
	})
	code, _, stderr := runTestCLI(t, r, []string{"ebay", "-dry-run", "-cookie-file", "/tmp/ebay.json"}, "")
	assert.Equal(t, ExitCodeAuth, code)
	assert.Contains(t, stderr, "itemize ebay setup -cookie-file /tmp/ebay.json")
}

// Runs are stored under the display name ("eBay"), while -provider takes "ebay".
func TestRunStatusCommand_EbayFilterFindsRun(t *testing.T) {
	store := newTestSQLiteStorage(t)
	run, err := store.StartSyncRun("eBay", 14, true)
	require.NoError(t, err)
	require.NoError(t, store.CompleteSyncRun(run, 1, 1, 0, 0))

	var out bytes.Buffer
	require.NoError(t, RunStatusCommand(store, StatusFlags{Provider: "ebay", Days: 30, JSON: true}, &out))
	var report StatusReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	assert.Len(t, report.LastRuns, 1)
}

func TestLearnTelemetryTags_Ebay(t *testing.T) {
	assert.Equal(t, "ebay", learnTelemetryTags(LearnFlags{Provider: "eBay"})["provider"])
}
