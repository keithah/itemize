package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	ebaygo "github.com/keithah/ebay-go"
	"github.com/keithah/ebay-go/signin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

func TestRouter_EbaySetup(t *testing.T) {
	var got EbaySetupOptions
	calls := 0
	r := newTestRouter(t, RouterDeps{
		// No Monarch or LLM credentials.
		LoadConfig: func() *config.Config { return &config.Config{} },
		RunEbaySetup: func(_ context.Context, cfg *config.Config, opts EbaySetupOptions) error {
			require.NotNil(t, cfg)
			calls++
			got = opts
			return nil
		},
	})

	code, _, stderr := runTestCLI(t, r, []string{"ebay", "setup"}, "")
	assert.Equal(t, ExitCodeOK, code, stderr)
	assert.Empty(t, got.CookieFile)
	assert.Empty(t, got.BrowserPath)
	assert.NotNil(t, got.Out)

	code, _, _ = runTestCLI(t, r, []string{"ebay", "setup", "-cookie-file", "/tmp/e.json", "-browser", "/opt/chrome"}, "")
	assert.Equal(t, ExitCodeOK, code)
	assert.Equal(t, "/tmp/e.json", got.CookieFile)
	assert.Equal(t, "/opt/chrome", got.BrowserPath)
	assert.Equal(t, 2, calls)

	code, _, stderr = runTestCLI(t, r, []string{"ebay", "setup", "-h"}, "")
	assert.Equal(t, ExitCodeOK, code)
	assert.Contains(t, stderr, "itemize ebay setup")
	assert.Contains(t, stderr, "-browser")

	for _, args := range [][]string{
		{"ebay", "setup", "extra"},
		{"ebay", "setup", "-dry-run"},
		{"ebay", "setup", "-account", "main"},
		{"ebay", "bogus"},
		{"walmart", "setup"},
	} {
		code, _, stderr = runTestCLI(t, r, args, "")
		assert.Equal(t, ExitCodeUsage, code, args)
		assert.NotEmpty(t, stderr, args)
	}
	assert.Equal(t, 2, calls, "help and invalid arguments must not open a browser")
}

func TestRouter_EbaySetupFailure(t *testing.T) {
	r := newTestRouter(t, RouterDeps{
		RunEbaySetup: func(context.Context, *config.Config, EbaySetupOptions) error { return errors.New("window closed") },
	})
	code, _, stderr := runTestCLI(t, r, []string{"ebay", "setup"}, "")
	assert.Equal(t, ExitCodeError, code)
	assert.Equal(t, "Error: eBay setup failed: window closed\n", stderr)
}

func TestRunEbaySetup_CookieFilePrecedence(t *testing.T) {
	home := setTestHome(t)
	for name, tc := range map[string]struct{ flag, config, want, hint string }{
		"default":     {"", "", filepath.Join(home, ".ebay-api", "cookies.json"), "  itemize ebay -dry-run -days 14\n"},
		"config":      {"", "/tmp/config.json", "/tmp/config.json", "  itemize ebay -dry-run -days 14\n"},
		"config home": {"", "~/config.json", filepath.Join(home, "config.json"), "  itemize ebay -dry-run -days 14\n"},
		"flag":        {"/tmp/flag.json", "/tmp/config.json", "/tmp/flag.json", "  itemize ebay -dry-run -days 14 -cookie-file /tmp/flag.json\n"},
		"flag shell":  {"/tmp/$USER.json", "", "/tmp/$USER.json", "  itemize ebay -dry-run -days 14 -cookie-file '/tmp/$USER.json'\n"},
		"flag home":   {"~/flag.json", "", filepath.Join(home, "flag.json"), "  itemize ebay -dry-run -days 14 -cookie-file '~/flag.json'\n"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Providers.Ebay.CookieFile = tc.config
			var out bytes.Buffer
			var got signin.Options
			err := runEbaySetup(t.Context(), cfg, EbaySetupOptions{CookieFile: tc.flag, BrowserPath: "~/chrome", Out: &out},
				func(_ context.Context, opts signin.Options) error { got = opts; return nil })
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.CookieFile)
			assert.Equal(t, filepath.Join(home, ".itemize", "ebay", "browser-profile"), got.ProfileDir)
			assert.Equal(t, filepath.Join(home, "chrome"), got.BrowserPath)
			assert.Contains(t, out.String(), tc.want)
			assert.Contains(t, out.String(), tc.hint)
		})
	}
}

func TestRunEbaySetup_FailurePrintsNoSuccess(t *testing.T) {
	setTestHome(t)
	var out bytes.Buffer
	err := runEbaySetup(t.Context(), &config.Config{}, EbaySetupOptions{Out: &out},
		func(context.Context, signin.Options) error { return errors.New("no") })
	require.Error(t, err)
	assert.NotContains(t, out.String(), "Signed in")
}

func TestRunEbaySetup_ErrorHints(t *testing.T) {
	setTestHome(t)
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{signin.ErrNoBrowser, "-browser <path>"},
		{signin.ErrUnsupportedPlatform, "docs/ebay-specifics.md"},
		{signin.ErrWindowClosed, signin.ErrWindowClosed.Error()},
		{ebaygo.ErrCaptcha, "then run `itemize ebay setup`"},
		{ebaygo.ErrDailyLimit, "ebay daily page limit reached"},
		{ebaygo.ErrRateLimited, "ebay rate-limited the request"},
		{ebaygo.ErrUnexpectedResponse, "ebay returned data that itemize cannot read"},
		{&ebaygo.APIError{StatusCode: 503}, "ebay returned status 503"},
		{&os.PathError{Op: "mkdir", Path: "/x", Err: os.ErrPermission}, "mkdir /x"},
	} {
		err := runEbaySetup(t.Context(), &config.Config{}, EbaySetupOptions{Out: io.Discard},
			func(context.Context, signin.Options) error { return fmt.Errorf("check: %w", tc.cause) })
		assert.ErrorContains(t, err, tc.want)
	}
}

// Setup saves to the expanded path, so a sync must read from it as well.
func TestEbayCookieFile_HomeRelative(t *testing.T) {
	cfg := ebayTestConfig(t, "~/ebay.json")
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(home, "ebay.json"), []byte(testEbayCookies), 0o600))

	ok, detail := HasEbayCredentials(cfg)
	assert.True(t, ok, detail)
	_, err = NewEbayProviderWithLogger(cfg, nil)
	require.NoError(t, err)
}

// The printed fix command must be one that the router accepts.
func TestEbayFixCommandRoutes(t *testing.T) {
	const path = "~/ebay.json"
	require.Equal(t, "itemize ebay setup -cookie-file '~/ebay.json'", targets.FixCommand(targets.ProviderEbay, "", path))
	got := ""
	r := newTestRouter(t, RouterDeps{
		RunEbaySetup: func(_ context.Context, _ *config.Config, opts EbaySetupOptions) error {
			got = opts.CookieFile
			return nil
		},
	})
	// A shell does not expand the quoted ~, so setup receives it as is.
	code, _, stderr := runTestCLI(t, r, []string{"ebay", "setup", "-cookie-file", path}, "")
	assert.Equal(t, ExitCodeOK, code, stderr)
	assert.Equal(t, path, got)
}

func TestPrintUsage_ListsEbaySetup(t *testing.T) {
	var out bytes.Buffer
	PrintUsage(&out)
	assert.Contains(t, out.String(), "ebay setup")
}
