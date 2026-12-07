package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	ebaygo "github.com/keithah/ebay-go"
	"github.com/keithah/ebay-go/signin"

	"github.com/eshaffer321/itemize/internal/adapters/providers/ebay"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

// EbaySetupOptions are the arguments of `itemize ebay setup`.
type EbaySetupOptions struct {
	CookieFile  string // overrides the configured cookie file
	BrowserPath string
	Out         io.Writer
}

// RunEbaySetup opens a browser for the user to sign in to eBay and saves the
// cookies. An interrupt closes the browser and fails the setup.
func RunEbaySetup(ctx context.Context, cfg *config.Config, opts EbaySetupOptions) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	return runEbaySetup(ctx, cfg, opts, signin.Run)
}

func runEbaySetup(ctx context.Context, cfg *config.Config, opts EbaySetupOptions, signIn func(context.Context, signin.Options) error) error {
	configured := opts.CookieFile
	if configured == "" && cfg != nil {
		configured = cfg.Providers.Ebay.CookieFile
	}
	cookieFile, err := resolveEbayCookieFile(configured)
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home directory: %w", err)
	}
	browser := opts.BrowserPath
	if rest, ok := strings.CutPrefix(browser, "~/"); ok {
		browser = filepath.Join(home, rest)
	}
	if _, err := fmt.Fprintln(opts.Out, "Starting eBay sign-in. Press Ctrl-C to cancel."); err != nil {
		return fmt.Errorf("write instructions: %w", err)
	}
	if err := signIn(ctx, signin.Options{
		BrowserPath: browser,
		ProfileDir:  filepath.Join(home, ".itemize", "ebay", "browser-profile"),
		CookieFile:  cookieFile,
		Out:         opts.Out,
	}); err != nil {
		return explainSignInError(err)
	}

	next := "itemize ebay -dry-run -days 14"
	if opts.CookieFile != "" {
		next += " -cookie-file " + targets.ShellQuote(opts.CookieFile)
	}
	_, err = fmt.Fprintf(opts.Out, "\nSigned in. eBay cookies saved to %s\nKeep this file private. Test safely with:\n  %s\n", cookieFile, next)
	return err
}

// explainSignInError adds what to do about err in itemize. eBay's refusals get
// the same text as in a sync.
func explainSignInError(err error) error {
	switch {
	case errors.Is(err, signin.ErrNoBrowser):
		return fmt.Errorf("%w; install one, or name its program with -browser <path>", err)
	case errors.Is(err, signin.ErrUnsupportedPlatform):
		return fmt.Errorf("%w; create the cookie file by hand as described in docs/ebay-specifics.md", err)
	}
	var ebayErr *ebay.Error
	if errors.As(ebay.SanitizeError(err), &ebayErr) {
		switch ebayErr.Kind {
		case ebay.ErrorKindCaptcha, ebay.ErrorKindDailyLimit, ebay.ErrorKindRateLimited, ebay.ErrorKindUnexpected, ebay.ErrorKindAPI:
			return ebayErr
		}
	}
	// SanitizeError would call any other failure, such as a closed window, a
	// network error.
	return err
}

// resolveEbayCookieFile expands a leading ~/ in a configured path. Empty means
// ebay-go's default.
func resolveEbayCookieFile(configured string) (string, error) {
	configured = strings.TrimSpace(configured)
	if configured == "" {
		return ebaygo.DefaultCookiePath()
	}
	path, err := expandUserPath(configured)
	if err != nil {
		return "", fmt.Errorf("resolve eBay cookie file: %w", err)
	}
	return path, nil
}

// runEbaySetup parses its own flags, so that sync flags are rejected instead of
// ignored.
func (r *Router) runEbaySetup(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts := EbaySetupOptions{Out: stdout}
	fs := flag.NewFlagSet("ebay setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.CookieFile, "cookie-file", "", "Save the cookies to this `path` (overrides providers.ebay.cookie_file and EBAY_COOKIE_FILE; default ~/.ebay-api/cookies.json)")
	fs.StringVar(&opts.BrowserPath, "browser", "", "Use the browser program at this `path` (default: an installed Google Chrome, Microsoft Edge, or Chromium)")
	fs.Usage = func() {
		_, _ = fmt.Fprint(stderr, "Usage: itemize ebay setup [-cookie-file path] [-browser path]\n\nOpens a browser for you to sign in to eBay, then saves the cookies for syncs.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitCodeOK
		}
		return ExitCodeUsage
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "Error: ebay setup: unexpected argument %q\n", fs.Arg(0))
		return ExitCodeUsage
	}
	// Failures can include local paths, so they are not sent to telemetry.
	if err := r.deps.RunEbaySetup(ctx, r.deps.LoadConfig(), opts); err != nil {
		return errorf(stderr, "eBay setup failed: %v", err)
	}
	return ExitCodeOK
}
