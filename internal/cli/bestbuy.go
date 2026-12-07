package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/adapters/providers/bestbuy"
	"github.com/eshaffer321/itemize/internal/adapters/providers/bestbuy/browser"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/logging"
)

func bestBuyBrowserOptions(cfg *config.Config) (browser.Options, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return browser.Options{}, errors.New("could not resolve the home directory for best buy")
	}
	opts := browser.Options{Dir: filepath.Join(home, ".itemize", "bestbuy")}
	if cfg != nil {
		opts.BrowserPath = strings.TrimSpace(cfg.Providers.BestBuy.BrowserPath)
	}
	if rest, ok := strings.CutPrefix(opts.BrowserPath, "~/"); ok {
		opts.BrowserPath = filepath.Join(home, rest)
	}
	return opts, nil
}

func verifyBestBuy(ctx context.Context, page *browser.Page) error {
	return bestbuy.Verify(ctx, page)
}

// NewBestBuyProviderWithLogger creates a Best Buy provider. It fails if setup
// has not been run; the browser opens only when orders are fetched.
func NewBestBuyProviderWithLogger(cfg *config.Config, base *slog.Logger) (providers.OrderProvider, error) {
	rateLimit, err := cfg.Providers.BestBuy.RateLimitDuration()
	if err != nil {
		return nil, err
	}
	opts, err := bestBuyBrowserOptions(cfg)
	if err != nil {
		return nil, err
	}
	if ok, _ := HasBestBuyCredentials(); !ok {
		return nil, browser.ErrNotSetUp
	}
	open := func(ctx context.Context) (bestbuy.Page, error) {
		page, err := browser.Open(ctx, opts, verifyBestBuy)
		if err != nil {
			return nil, err // not a nil *browser.Page in a non-nil interface
		}
		return page, nil
	}
	return bestbuy.NewProvider(open, logging.WithSystem(base, "bestbuy"), rateLimit), nil
}

// HasBestBuyCredentials reports whether `itemize bestbuy setup` saved a sign-in.
func HasBestBuyCredentials() (bool, string) {
	opts, err := bestBuyBrowserOptions(nil)
	if err != nil {
		return false, "could not resolve ~/.itemize/bestbuy/session.json"
	}
	return checkNonEmptyCredentialFile(opts.SessionFile())
}

// runBestBuySetup parses its own flags, so that sync flags are rejected instead
// of ignored.
func (r *Router) runBestBuySetup(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bestbuy setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprint(stderr, "Usage: itemize bestbuy setup\n\nOpens a browser for you to sign in to Best Buy, then saves the sign-in for syncs.\n")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitCodeOK
		}
		return ExitCodeUsage
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return ExitCodeUsage
	}
	opts, err := bestBuyBrowserOptions(r.deps.LoadConfig())
	if err != nil {
		return errorf(stderr, "%v", err)
	}
	// An interrupt must still close the browser.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = browser.SignIn(ctx, opts, stdout, verifyBestBuy)
	if err != nil {
		return errorf(stderr, "%v", err)
	}
	_, _ = fmt.Fprint(stdout, "\nSigned in. Test safely with:\n  itemize bestbuy -dry-run -days 14\n")
	return ExitCodeOK
}
