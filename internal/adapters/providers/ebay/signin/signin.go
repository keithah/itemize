// Package signin saves an eBay sign-in for ebay-go. It opens an installed
// browser with its own profile, waits for the user to sign in by hand, and
// copies the eBay cookies.
package signin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	ebaygo "github.com/keithah/ebay-go"

	"github.com/eshaffer321/itemize/internal/adapters/providers/ebay"
)

const (
	purchasesURL  = "https://www.ebay.com/mye/myebay/purchase"
	signInTimeout = 10 * time.Minute
	pollInterval  = 2 * time.Second
	// checkPause is the pause between requests to eBay that test the cookies.
	checkPause = 10 * time.Second
)

var (
	errTimeout      = errors.New("timed out after 10 minutes without a completed sign-in")
	errCanceled     = errors.New("canceled before sign-in finished")
	errWindowClosed = errors.New("the browser window was closed before sign-in finished")
)

// Options configures Run.
type Options struct {
	// BrowserPath is the browser program. Empty means an installed Chrome,
	// Edge, or Chromium.
	BrowserPath string
	// ProfileDir is the browser's own profile. It is created if missing and
	// kept, so a later run can reuse the sign-in. A browser from a Snap uses a
	// profile in the Snap's data directory instead.
	ProfileDir string
	// CookieFile is replaced only after eBay has accepted the new cookies.
	CookieFile string
	// Out receives instructions for the user.
	Out io.Writer
}

// Run opens the browser and returns when the sign-in is saved, or with an
// error when it failed. The browser is closed in both cases.
func Run(ctx context.Context, opts Options) error {
	if err := checkPlatform(runtime.GOOS); err != nil {
		return err
	}
	path, err := findBrowser(opts.BrowserPath, runtime.GOOS, exec.LookPath)
	if err != nil {
		return err
	}
	opts.BrowserPath = path
	if runtime.GOOS == "linux" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("resolve home directory: %w", err)
		}
		opts.ProfileDir = browserProfileDir(path, home, opts.ProfileDir)
	}
	return (&flow{Options: opts, launch: launchBrowser}).run(ctx)
}

// flow is Run with the browser and the network replaceable by tests.
type flow struct {
	Options
	launch     func(path string, args []string) (*process, error)
	httpClient *http.Client // nil means ebay-go's default
}

func (f *flow) run(ctx context.Context) error {
	if info, err := os.Stat(f.CookieFile); err == nil && info.IsDir() {
		return fmt.Errorf("cookie file %q is a directory", f.CookieFile)
	}
	if err := os.MkdirAll(f.ProfileDir, 0o700); err != nil {
		return fmt.Errorf("create browser profile: %w", err)
	}
	// #nosec G302 -- a directory needs the execute bit; only the owner has access.
	if err := os.Chmod(f.ProfileDir, 0o700); err != nil {
		return fmt.Errorf("secure browser profile: %w", err)
	}
	if _, err := fmt.Fprint(f.Out, `Opening a browser window for eBay.
Sign in there, and tick "Stay signed in" if eBay offers it. If eBay shows a
CAPTCHA, complete it in the window. You sign in on eBay's own page; itemize
never sees your password.
Waiting up to 10 minutes. Press Ctrl-C to cancel.
`); err != nil {
		return fmt.Errorf("write instructions: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, signInTimeout)
	defer cancel()
	proc, err := f.launch(f.BrowserPath, browserArgs(f.ProfileDir))
	if err != nil {
		return err
	}
	b := attach(proc)
	defer b.shutdown()

	cookies, err := f.waitForSignIn(ctx, b)
	if err != nil {
		// A canceled context also fails the request that was in progress.
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			return errTimeout
		case ctx.Err() != nil:
			return errCanceled
		}
		return err
	}
	if err := ebaygo.SaveCookies(f.CookieFile, cookies); err != nil {
		return fmt.Errorf("save eBay cookies: %w", err)
	}
	return nil
}

// waitForSignIn returns cookies that eBay has accepted.
func (f *flow) waitForSignIn(ctx context.Context, b *browser) ([]ebaygo.Cookie, error) {
	var (
		connected  bool
		hadTab     bool
		emptyPolls int
		nextCheck  time.Time
	)
	poll := time.NewTicker(pollInterval)
	defer poll.Stop()
	for {
		urls, err := b.pageURLs(ctx)
		switch {
		case errors.Is(err, errDisconnected) && !connected:
			// A browser whose profile is already open exits at once.
			return nil, fmt.Errorf("the browser exited before sign-in could start; close any window that still uses the profile %q, and run setup in a desktop session", f.ProfileDir)
		case errors.Is(err, errDisconnected):
			return nil, errWindowClosed
		case err != nil:
			return nil, err
		}
		connected = true

		// On macOS the browser keeps running without windows. One empty poll
		// can be a tab that is being replaced.
		if len(urls) > 0 {
			hadTab, emptyPolls = true, 0
		} else if emptyPolls++; hadTab && emptyPolls >= 2 {
			return nil, errWindowClosed
		}

		// The purchases URL also shows briefly before eBay redirects to the
		// sign-in page, so only a request to eBay proves the sign-in.
		if anyPurchasesPage(urls) && !time.Now().Before(nextCheck) {
			cookies, err := b.cookies(ctx)
			if errors.Is(err, errDisconnected) {
				return nil, errWindowClosed
			}
			if err != nil {
				return nil, err
			}
			if len(cookies) > 0 {
				accepted, err := f.verify(ctx, cookies)
				if err == nil {
					return accepted, nil
				}
				var ebayErr *ebay.Error
				if !errors.As(err, &ebayErr) || ebayErr.Kind != ebay.ErrorKindAuth {
					return nil, err
				}
				nextCheck = time.Now().Add(checkPause)
			}
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-b.exited:
			return nil, errWindowClosed
		case <-poll.C:
		}
	}
}

// verify makes one request to eBay with the cookies. It returns them with the
// updates that eBay sent. The client needs a file, so they go through a private
// temporary directory, which also catches the client's own temporary files.
func (f *flow) verify(ctx context.Context, cookies []ebaygo.Cookie) (_ []ebaygo.Cookie, err error) {
	dir, err := os.MkdirTemp(filepath.Dir(f.ProfileDir), "verify-*")
	if err != nil {
		return nil, fmt.Errorf("create temporary directory: %w", err)
	}
	defer func() {
		if removeErr := os.RemoveAll(dir); removeErr != nil && err == nil {
			err = fmt.Errorf("remove temporary cookies: %w", removeErr)
		}
	}()
	file := filepath.Join(dir, "cookies.json")
	if err := ebaygo.SaveCookies(file, cookies); err != nil {
		return nil, fmt.Errorf("save temporary cookies: %w", err)
	}
	client, err := ebaygo.New(ebaygo.Options{CookieFile: file, HTTPClient: f.httpClient})
	if err != nil {
		return nil, fmt.Errorf("read temporary cookies: %w", err)
	}
	if err := client.HealthCheck(ctx); err != nil {
		return nil, ebay.SanitizeError(err)
	}
	updated, err := ebaygo.LoadCookies(file)
	if err != nil {
		return nil, fmt.Errorf("read temporary cookies: %w", err)
	}
	return updated, nil
}

func anyPurchasesPage(urls []string) bool {
	for _, raw := range urls {
		if isPurchasesPage(raw) {
			return true
		}
	}
	return false
}

func isPurchasesPage(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host == "www.ebay.com" && strings.HasPrefix(u.Path, "/mye/")
}
