// Package browser makes requests to bestbuy.com from a page in an installed
// browser that the user signed in to by hand. It does not alter or hide what
// the browser is.
package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	origin       = "https://www.bestbuy.com"
	purchasesURL = origin + "/purchasehistory/purchases"

	// loadTimeout includes a renewal of the sign-in, seen to take 50 s.
	loadTimeout   = 2 * time.Minute
	signInTimeout = 10 * time.Minute
	closeTimeout  = 10 * time.Second

	// maxDropped is how many requests in a row may get no answer. One can be
	// cut off when the page moves on.
	maxDropped = 3
)

// Errors have fixed texts: they can reach telemetry.
var (
	ErrNotSetUp = errors.New("best buy has no saved sign-in; run `itemize bestbuy setup`")
	// ErrBusy means another itemize run has the Best Buy browser open.
	ErrBusy      = errors.New("another itemize run is using best buy right now (`itemize serve` may be syncing); try again when it has finished")
	ErrSignedOut = errors.New("best buy sign-in expired; run `itemize bestbuy setup`")

	errNoBrowser    = errors.New("found no Google Chrome, Microsoft Edge, or Chromium; install one, or set providers.bestbuy.browser_path")
	errBrowserPath  = errors.New("providers.bestbuy.browser_path is not a program that can run; on macOS, name the file inside the app, such as \"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome\"")
	errPlatform     = errors.New("the best buy provider does not support Windows")
	errProfile      = errors.New("could not create the best buy browser profile in ~/.itemize/bestbuy")
	errStart        = errors.New("the best buy browser window could not start; close any window left from an earlier run, and run itemize on the desktop, not over SSH")
	errLoad         = errors.New("the best buy purchases page did not load; try again later")
	errRequest      = errors.New("best buy did not answer the browser; check the network connection, or try again later")
	errForbidden    = errors.New("best buy request is not on the list of allowed pages")
	errWindowClosed = errors.New("the browser window was closed before setup finished")
	errTimeout      = errors.New("timed out after 10 minutes without a completed setup")
)

// Request is a GET, or a JSON POST if Body is set.
type Request struct {
	Path string
	Body string
}

// Response is the answer. Path is where redirects ended.
type Response struct {
	Status int    `json:"status"`
	Path   string `json:"path"`
	Body   string `json:"body"`
}

// Options says which browser to run and where its data is.
type Options struct {
	BrowserPath string // empty means an installed Chrome, Edge, or Chromium
	Dir         string // holds the browser profile and the session file

	timeout time.Duration // for tests; replaces loadTimeout and signInTimeout
}

func (o Options) profileDir() string { return filepath.Join(o.Dir, "chrome-profile") }

// SessionFile is where the sign-in is kept between runs.
func (o Options) SessionFile() string { return filepath.Join(o.Dir, "session.json") }

// Page is a Best Buy page in a running browser. It is for one caller at a time.
type Page struct {
	opts      Options
	unlock    func() // releases the profile once the browser has ended
	proc      *process
	conn      *conn
	session   string
	exited    chan struct{}
	poll      time.Duration
	signedOut bool
}

// VerifyFunc reports whether Best Buy accepts requests from the page. It returns
// ErrSignedOut if not.
type VerifyFunc func(context.Context, *Page) error

// Open starts the browser, restores the saved sign-in, and loads the purchases
// page. It returns when verify accepts the page. Close must then be called.
func Open(ctx context.Context, opts Options, verify VerifyFunc) (*Page, error) {
	return open(ctx, opts, verify, launch)
}

func open(ctx context.Context, opts Options, verify VerifyFunc, start launcher) (_ *Page, err error) {
	// Best Buy's sign-in is a session cookie, which the browser drops when it
	// closes. So the cookies are kept in a file and put back.
	cookies, err := loadCookies(opts.SessionFile(), time.Now())
	if err != nil {
		return nil, err
	}
	p, err := startPage(opts, "about:blank", start)
	if err != nil {
		return nil, err
	}
	renewing, renewed := false, false
	defer func() {
		if err == nil {
			return
		}
		if renewed && !errors.Is(err, ErrSignedOut) {
			_ = p.Close() // a later failure must not lose the renewed sign-in
			return
		}
		p.shutdown()
	}()
	timeout := loadTimeout
	if opts.timeout > 0 {
		timeout = opts.timeout
	}
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := p.attach(ctx); err != nil {
		return nil, startError(ctx, err)
	}
	if err := p.conn.call(ctx, "", "Storage.setCookies", map[string]any{"cookies": cookies}, nil); err != nil {
		return nil, startError(ctx, err)
	}
	if err := p.conn.call(ctx, p.session, "Page.navigate", map[string]any{"url": purchasesURL}, nil); err != nil {
		return nil, startError(ctx, err)
	}
	// failure is what a timeout means at this point.
	failure := errLoad
	dropped := 0
	for {
		pause := 2 * p.poll
		var state struct{ URL, Ready string }
		// This fails while one page replaces another; then it is tried again.
		err := p.evaluate(ctx, `({URL: location.href, Ready: document.readyState})`, &state)
		if errors.Is(err, errDisconnected) {
			return nil, errStart
		}
		if err == nil && state.Ready != "loading" {
			switch {
			case isRenewalPage(state.URL): // it leads on to the purchases by itself
				failure = ErrSignedOut
				renewing = true
			case isSignInPage(state.URL):
				return nil, ErrSignedOut
			case isPurchasesPage(state.URL):
				// With a stale sign-in this page loads too. Its requests are
				// refused until it has moved to the renewal page and back.
				renewed = renewing
				p.signedOut = false // forget a refusal from before a renewal
				err := verify(ctx, p)
				switch {
				case err == nil:
					// Best Buy may have renewed the sign-in, and an interrupted run
					// never reaches Close. Close also reports a failure to write the file.
					if err := p.save(ctx); err != nil && !errors.Is(err, errSessionSave) {
						return nil, startError(ctx, err)
					}
					return p, nil
				case ctx.Err() != nil: // handled below
				case errors.Is(err, ErrSignedOut):
					failure, dropped = err, 0
				case errors.Is(err, errRequest):
					failure = err
					if dropped++; dropped == maxDropped {
						return nil, err
					}
					pause <<= dropped
				default:
					return nil, err
				}
			}
		}
		if err := wait(ctx, pause); err != nil {
			if caller.Err() != nil {
				return nil, caller.Err()
			}
			return nil, failure
		}
	}
}

func startError(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, errDisconnected) {
		return errStart
	}
	return errLoad
}

// SignIn opens a window for the user to sign in. It returns when verify accepts
// the page and the sign-in is saved. While the user signs in, it only looks at
// the addresses of the open tabs.
func SignIn(ctx context.Context, opts Options, out io.Writer, verify VerifyFunc) error {
	return signIn(ctx, opts, out, verify, launch)
}

func signIn(ctx context.Context, opts Options, out io.Writer, verify VerifyFunc, start launcher) error {
	p, err := startPage(opts, purchasesURL, start)
	if err != nil {
		return err
	}
	defer p.shutdown()
	if _, err := fmt.Fprint(out, `Opening a browser window for Best Buy.
Sign in there, and keep "Keep me signed in" ticked. You sign in on Best Buy's
own page; itemize never sees your password.
Waiting up to 10 minutes. Press Ctrl-C to cancel.
`); err != nil {
		return fmt.Errorf("write instructions: %w", err)
	}
	timeout := signInTimeout
	if opts.timeout > 0 {
		timeout = opts.timeout
	}
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	hadTab, emptyPolls, dropped := false, 0, 0
	for {
		tabs, err := p.tabs(ctx)
		if err == nil {
			// On macOS the browser keeps running without windows.
			if len(tabs) > 0 {
				hadTab, emptyPolls = true, 0
			} else if emptyPolls++; hadTab && emptyPolls > 1 {
				return errWindowClosed
			}
			for _, tab := range tabs {
				if !isPurchasesPage(tab.URL) {
					continue
				}
				// The address also shows briefly before the redirect to the
				// sign-in page, so only an accepted request proves the sign-in.
				p.signedOut = false
				if err = p.attachTo(ctx, tab.ID); err == nil {
					err = verify(ctx, p)
				}
				if err == nil {
					return p.save(ctx)
				}
				_ = p.conn.call(ctx, "", "Target.detachFromTarget", map[string]any{"sessionId": p.session}, nil)
				if !errors.Is(err, ErrSignedOut) {
					break
				}
			}
		}
		if errors.Is(err, errRequest) {
			dropped++
		} else {
			dropped = 0
		}
		switch {
		case caller.Err() != nil:
			return caller.Err()
		case ctx.Err() != nil:
			return errTimeout
		case errors.Is(err, errDisconnected) && !hadTab:
			return errStart
		case errors.Is(err, errDisconnected):
			return errWindowClosed
		case dropped == maxDropped:
			return err
		case err != nil && !errors.Is(err, ErrSignedOut) && !errors.Is(err, errRequest) && !errors.Is(err, errCall):
			return err
		}
		_ = wait(ctx, 4*p.poll<<dropped)
	}
}

// fetchScript runs in the page. It returns null if the request failed.
const fetchScript = `(async (url, body) => {
  try {
    const r = await fetch(url, {
      credentials: 'include',
      signal: AbortSignal.timeout(45000),
      ...(body ? {method: 'POST', body, headers: {'content-type': 'application/json'}} : {}),
    });
    return {status: r.status, path: new URL(r.url).pathname, body: await r.text()};
  } catch { return null; }
})`

// Fetch makes a request from the page, with the page's own sign-in.
func (p *Page) Fetch(ctx context.Context, req Request) (*Response, error) {
	if !allowed(req) {
		return nil, errForbidden
	}
	args, err := json.Marshal([]string{origin + req.Path, req.Body})
	if err != nil {
		return nil, fmt.Errorf("encode best buy request: %w", err)
	}
	var resp *Response
	if err := p.evaluate(ctx, fetchScript+"(..."+string(args)+")", &resp); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, errDisconnected) {
			return nil, err
		}
		return nil, errRequest
	}
	if resp == nil {
		return nil, errRequest
	}
	if req.Body != "" && GraphQLRefused(resp.Body) || resp.Status == 401 || strings.HasPrefix(resp.Path, "/identity/") {
		p.signedOut = true
	}
	return resp, nil
}

// GraphQLRefused reports whether a GraphQL response says that the sign-in is not
// accepted. Its HTTP status can still be 200.
func GraphQLRefused(body string) bool {
	var data struct {
		Errors []struct {
			Extensions struct {
				Code any `json:"code"` // a string or a number
			} `json:"extensions"`
		} `json:"errors"`
	}
	if json.Unmarshal([]byte(body), &data) != nil {
		return false
	}
	for _, e := range data.Errors {
		switch fmt.Sprint(e.Extensions.Code) {
		case "401", "UNAUTHORIZED", "UNAUTHENTICATED":
			return true
		}
	}
	return false
}

// allowed limits requests to the three that read purchases. The only POST is a
// GraphQL query, never a mutation.
func allowed(req Request) bool {
	u, err := url.Parse(req.Path)
	if err != nil || u.IsAbs() || u.Host != "" || strings.Contains(u.Path, "..") {
		return false
	}
	if req.Body != "" {
		var q struct {
			Query string `json:"query"`
		}
		return req.Path == "/gateway/graphql" && json.Unmarshal([]byte(req.Body), &q) == nil &&
			strings.HasPrefix(q.Query, "query ") && !strings.Contains(q.Query, "mutation")
	}
	order, isOrder := strings.CutPrefix(req.Path, "/profile/ss/api/v1/orders/")
	return u.Path == "/purchasehistory/purchase-details" ||
		isOrder && order != "" && !strings.ContainsAny(order, "/?#%")
}

// Close saves the sign-in, which Best Buy renews during use, and closes the
// browser.
func (p *Page) Close() error {
	defer p.shutdown()
	if p.signedOut {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	return p.save(ctx)
}

func (p *Page) save(ctx context.Context) error {
	var result struct {
		Cookies []cookie `json:"cookies"`
	}
	if err := p.conn.call(ctx, "", "Storage.getCookies", nil, &result); err != nil {
		return err
	}
	return saveCookies(p.opts.SessionFile(), result.Cookies)
}

func startPage(opts Options, url string, start launcher) (*Page, error) {
	if runtime.GOOS == "windows" {
		return nil, errPlatform
	}
	path, err := findBrowser(opts.BrowserPath, runtime.GOOS, exec.LookPath)
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{opts.Dir, opts.profileDir()} {
		// #nosec G302 -- a directory needs the execute bit; only the owner has access.
		if os.MkdirAll(dir, 0o700) != nil || os.Chmod(dir, 0o700) != nil {
			return nil, errProfile
		}
	}
	// The browser hands a second start on the same profile to the window that
	// is open, so a second run would fail without saying why.
	unlock, err := lockProfile(opts.Dir)
	if err != nil {
		return nil, err
	}
	proc, err := start(path, []string{
		"--user-data-dir=" + opts.profileDir(),
		"--remote-debugging-pipe", // no network port that other programs could use
		"--no-first-run",
		"--no-default-browser-check",
		url,
	})
	if err != nil {
		unlock()
		return nil, errStart
	}
	p := &Page{opts: opts, unlock: unlock, proc: proc, conn: newConn(proc.in, proc.out), exited: make(chan struct{}), poll: 500 * time.Millisecond}
	go func() {
		defer close(p.exited)
		proc.wait()
	}()
	return p, nil
}

// shutdown closes the browser and returns when its process has ended.
func (p *Page) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	_ = p.conn.call(ctx, "", "Browser.close", nil, nil)
	select {
	case <-p.exited:
	case <-ctx.Done():
		p.proc.kill()
		<-p.exited
	}
	p.conn.close()
	if p.unlock != nil {
		p.unlock()
	}
}

type tab struct {
	ID   string `json:"targetId"`
	Type string `json:"type"`
	URL  string `json:"url"`
}

func (p *Page) tabs(ctx context.Context) ([]tab, error) {
	var result struct {
		TargetInfos []tab `json:"targetInfos"`
	}
	if err := p.conn.call(ctx, "", "Target.getTargets", nil, &result); err != nil {
		return nil, err
	}
	var tabs []tab
	for _, t := range result.TargetInfos {
		// The browser's own interface also has targets, such as
		// chrome://omnibox-popup.top-chrome/.
		if t.Type == "page" && !strings.Contains(t.URL, ".top-chrome") {
			tabs = append(tabs, t)
		}
	}
	return tabs, nil
}

func (p *Page) attach(ctx context.Context) error {
	for {
		tabs, err := p.tabs(ctx)
		if err != nil {
			return err
		}
		if len(tabs) > 0 {
			return p.attachTo(ctx, tabs[0].ID)
		}
		if err := wait(ctx, p.poll); err != nil {
			return err
		}
	}
}

func (p *Page) attachTo(ctx context.Context, id string) error {
	var result struct {
		SessionID string `json:"sessionId"`
	}
	if err := p.conn.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": id, "flatten": true}, &result); err != nil {
		return err
	}
	p.session = result.SessionID
	return nil
}

func (p *Page) evaluate(ctx context.Context, expression string, result any) error {
	var reply struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		Exception json.RawMessage `json:"exceptionDetails"`
	}
	if err := p.conn.call(ctx, p.session, "Runtime.evaluate", map[string]any{
		"expression": expression, "awaitPromise": true, "returnByValue": true,
	}, &reply); err != nil {
		return err
	}
	if reply.Exception != nil || json.Unmarshal(reply.Result.Value, result) != nil {
		return errCall
	}
	return nil
}

func isPurchasesPage(raw string) bool { return onSite(raw, "/purchasehistory/") }

// isRenewalPage reports whether Best Buy is renewing an older sign-in, which
// needs no input.
func isRenewalPage(raw string) bool { return onSite(raw, "/identity/signin/refresh") }

func isSignInPage(raw string) bool { return onSite(raw, "/identity/") }

func onSite(raw, prefix string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host == "www.bestbuy.com" && strings.HasPrefix(u.Path, prefix)
}

func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
