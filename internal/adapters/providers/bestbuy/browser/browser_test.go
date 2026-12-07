package browser

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	appsync "github.com/eshaffer321/itemize/internal/application/sync"
)

// fakeBrowser answers DevTools requests over in-memory pipes.
type fakeBrowser struct {
	mu       sync.Mutex
	url      string // of the only tab; empty means no tab
	redirect string // where navigation and reloads end
	renewed  int    // if set, the refresh page leads on after this many looks
	fetch    string // JSON value that the fetch script returns
	tabs     string // overrides the reply to Target.getTargets
	noReply  bool   // to Storage.getCookies, as if the browser failed
	sid      string // the browser's current sign-in cookie; empty means "new"
	set      []cookie
	calls    []string
	args     []string
	launched int
}

func (f *fakeBrowser) launch(_ string, args []string) (*process, error) {
	f.launched++
	f.args = args
	reqR, reqW := io.Pipe()
	repR, repW := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = repW.Close() }()
		r := bufio.NewReader(reqR)
		for {
			msg, err := r.ReadBytes(0)
			if err != nil {
				return
			}
			var req struct {
				ID     int
				Method string
				Params struct {
					URL, Expression string
					Cookies         []cookie
				}
			}
			if json.Unmarshal(bytes.TrimSuffix(msg, []byte{0}), &req) != nil {
				return
			}
			result := f.handle(req.Method, req.Params.URL, req.Params.Expression, req.Params.Cookies)
			_, _ = repW.Write([]byte(`{"method":"Some.event"}` + "\x00"))
			body, _ := json.Marshal(map[string]any{"id": req.ID, "result": json.RawMessage(result)})
			if _, err := repW.Write(append(body, 0)); err != nil || req.Method == "Browser.close" {
				return
			}
		}
	}()
	return &process{in: reqW, out: repR, wait: func() { <-done }, kill: func() { _ = reqR.Close() }}, nil
}

func (f *fakeBrowser) handle(method, url, expression string, cookies []cookie) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, method)
	switch method {
	case "Target.getTargets":
		if f.tabs != "" {
			return f.tabs
		}
		if f.url == "" {
			return `{"targetInfos":[]}`
		}
		return `{"targetInfos":[{"targetId":"ui","type":"page","url":"chrome://omnibox-popup.top-chrome/"},{"targetId":"t","type":"page","url":"` + f.url + `"}]}`
	case "Target.attachToTarget":
		return `{"sessionId":"s"}`
	case "Storage.setCookies":
		f.set = cookies
	case "Storage.getCookies":
		if f.noReply {
			return `[]`
		}
		sid := f.sid
		if sid == "" {
			sid = "new"
		}
		return `{"cookies":[{"name":"SID","value":"` + sid + `","domain":".bestbuy.com","path":"/","expires":-1,"session":true},
			{"name":"x","value":"y","domain":".notbestbuy.com","path":"/","expires":-1}]}`
	case "Page.navigate":
		f.url = url
		if f.redirect != "" {
			f.url = f.redirect
		}
	case "Runtime.evaluate":
		if strings.Contains(expression, "readyState") {
			if f.renewed > 0 {
				if f.renewed--; f.renewed == 0 {
					f.url = purchasesURL
				}
			}
			return `{"result":{"value":{"URL":"` + f.url + `","Ready":"complete"}}}`
		}
		return `{"result":{"value":` + f.fetch + `}}`
	}
	return `{}`
}

func testOptions(t *testing.T) Options {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("not supported on Windows")
	}
	program := filepath.Join(t.TempDir(), "browser")
	require.NoError(t, os.WriteFile(program, []byte("#!/bin/sh\n"), 0o700)) // #nosec G306 -- must be executable
	return Options{BrowserPath: program, Dir: filepath.Join(t.TempDir(), "bestbuy")}
}

func saveSession(t *testing.T, opts Options) {
	t.Helper()
	require.NoError(t, os.MkdirAll(opts.Dir, 0o700))
	require.NoError(t, saveCookies(opts.SessionFile(), []cookie{{Name: "SID", Value: "old", Domain: ".bestbuy.com", Path: "/", Expires: -1}}))
}

func accept(context.Context, *Page) error { return nil }

func TestOpen_RestoresAndRenewsSignIn(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	f := &fakeBrowser{url: "about:blank", fetch: `{"status":200,"path":"/gateway/graphql","body":"{}"}`}
	p, err := open(context.Background(), opts, accept, f.launch)
	require.NoError(t, err)
	require.Len(t, f.set, 1)
	assert.Equal(t, "old", f.set[0].Value)
	assert.Zero(t, f.set[0].Expires, "restored as a session cookie")
	assert.Contains(t, f.args, "--remote-debugging-pipe")

	resp, err := p.Fetch(context.Background(), Request{Path: "/gateway/graphql", Body: `{"query":"query A { a }"}`})
	require.NoError(t, err)
	assert.Equal(t, 200, resp.Status)
	require.NoError(t, p.Close())

	saved, err := loadCookies(opts.SessionFile(), time.Now())
	require.NoError(t, err)
	require.Len(t, saved, 1, "only Best Buy cookies")
	assert.Equal(t, "new", saved[0].Value)
	info, err := os.Stat(opts.SessionFile())
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestOpen_NotSetUpDoesNotStartBrowser(t *testing.T) {
	f := &fakeBrowser{}
	_, err := open(context.Background(), testOptions(t), accept, f.launch)
	require.ErrorIs(t, err, ErrNotSetUp)
	assert.Zero(t, f.launched)
}

func TestOpen_SignedOut(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	f := &fakeBrowser{url: "about:blank", redirect: origin + "/identity/signin?token=x"}
	_, err := open(context.Background(), opts, accept, f.launch)
	require.ErrorIs(t, err, ErrSignedOut)
	assert.Contains(t, f.calls, "Browser.close")
}

// After a while Best Buy renews the sign-in by itself on a page that leads on to
// the purchases.
func TestOpen_WaitsForRenewal(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	f := &fakeBrowser{url: "about:blank", redirect: origin + "/identity/signin/refresh?token=x", renewed: 3}
	p, err := open(context.Background(), opts, accept, f.launch)
	require.NoError(t, err)
	require.NoError(t, p.Close())
}

// With a stale sign-in the purchases page loads first. Its requests are refused,
// and only then does it move to the renewal page.
func TestOpen_WaitsForRenewalAfterPurchasesPageLoads(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	f := &fakeBrowser{url: "about:blank"}
	tries := 0
	p, err := open(context.Background(), opts, func(context.Context, *Page) error {
		if tries++; tries > 1 {
			return nil
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.url, f.renewed = origin+"/identity/signin/refresh", 2
		return ErrSignedOut
	}, f.launch)
	require.NoError(t, err)
	assert.Equal(t, 2, tries)
	require.NoError(t, p.Close())
}

// The refusal before a renewal must not keep the renewed sign-in from being saved.
func TestClose_SavesSignInRenewedAfterRefusal(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	f := &fakeBrowser{url: "about:blank", fetch: `{"status":401,"path":"/gateway/graphql","body":""}`}
	p, err := open(context.Background(), opts, func(ctx context.Context, p *Page) error {
		resp, err := p.Fetch(ctx, Request{Path: "/gateway/graphql", Body: `{"query":"query A { a }"}`})
		if err != nil || resp.Status == 200 {
			return err
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.fetch = `{"status":200,"path":"/gateway/graphql","body":"{}"}`
		return ErrSignedOut
	}, f.launch)
	require.NoError(t, err)
	f.mu.Lock()
	f.sid = "newer"
	f.mu.Unlock()
	require.NoError(t, p.Close())
	saved, err := loadCookies(opts.SessionFile(), time.Now())
	require.NoError(t, err)
	assert.Equal(t, "newer", saved[0].Value)
}

func TestOpen_RefusedRequestsKeepTheSessionFile(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	opts.timeout = time.Second
	f := &fakeBrowser{url: "about:blank"}
	_, err := open(context.Background(), opts, func(context.Context, *Page) error { return ErrSignedOut }, f.launch)
	require.ErrorIs(t, err, ErrSignedOut)
	saved, err := loadCookies(opts.SessionFile(), time.Now())
	require.NoError(t, err)
	assert.Equal(t, "old", saved[0].Value)
}

// Best Buy sometimes drops every request of a browser for a while. Repeating
// them does not help.
func TestOpen_DroppedRequestsStopEarly(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tries := 0
	_, err := open(ctx, opts, func(context.Context, *Page) error { tries++; return errRequest }, (&fakeBrowser{url: "about:blank"}).launch)
	require.ErrorIs(t, err, errRequest)
	assert.Equal(t, maxDropped, tries)
	require.NoError(t, ctx.Err(), "must not use up the whole timeout")
}

// An interrupted run never reaches Close, and may have renewed the sign-in.
func TestOpen_SavesTheAcceptedSignIn(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	p, err := open(context.Background(), opts, accept, (&fakeBrowser{url: "about:blank"}).launch)
	require.NoError(t, err)
	defer p.shutdown()
	saved, err := loadCookies(opts.SessionFile(), time.Now())
	require.NoError(t, err)
	assert.Equal(t, "new", saved[0].Value)
}

func TestOpen_OtherVerifyFailureStops(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	want := errors.New("site changed")
	_, err := open(context.Background(), opts, func(context.Context, *Page) error { return want }, (&fakeBrowser{url: "about:blank"}).launch)
	require.ErrorIs(t, err, want)
}

func TestOpen_RenewalThatNeverEndsIsSignedOut(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	f := &fakeBrowser{url: "about:blank", redirect: origin + "/identity/signin/refresh"}
	opts.timeout = time.Second
	_, err := open(context.Background(), opts, accept, f.launch)
	require.ErrorIs(t, err, ErrSignedOut)
}

func TestClose_KeepsSessionFileAfterSignOut(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	f := &fakeBrowser{url: "about:blank", fetch: `{"status":200,"path":"/identity/signin","body":""}`}
	p, err := open(context.Background(), opts, accept, f.launch)
	require.NoError(t, err)
	f.mu.Lock()
	f.sid = "signed-out"
	f.mu.Unlock()
	_, err = p.Fetch(context.Background(), Request{Path: "/profile/ss/api/v1/orders/BBY01-1"})
	require.NoError(t, err)
	require.NoError(t, p.Close())
	saved, err := loadCookies(opts.SessionFile(), time.Now())
	require.NoError(t, err)
	assert.Equal(t, "new", saved[0].Value, "as it was when Best Buy last accepted it")
}

func TestFetch_Failures(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	f := &fakeBrowser{url: "about:blank", fetch: `null`}
	p, err := open(context.Background(), opts, accept, f.launch)
	require.NoError(t, err)
	_, err = p.Fetch(context.Background(), Request{Path: "/profile/ss/api/v1/orders/BBY01-1"})
	require.ErrorIs(t, err, errRequest)
	_, err = p.Fetch(context.Background(), Request{Path: "/cart"})
	require.ErrorIs(t, err, errForbidden)
	require.NoError(t, p.Close())
	_, err = p.Fetch(context.Background(), Request{Path: "/profile/ss/api/v1/orders/BBY01-1"})
	require.ErrorIs(t, err, errDisconnected)
}

func TestAllowed(t *testing.T) {
	for _, req := range []Request{
		{Path: "/gateway/graphql", Body: `{"query":"query A { a }"}`},
		{Path: "/profile/ss/api/v1/orders/BBY01-1"},
		{Path: "/purchasehistory/purchase-details?purchaseKey=1+2+3+010126"},
	} {
		assert.True(t, allowed(req), req)
	}
	for _, req := range []Request{
		{Path: "/gateway/graphql", Body: `{"query":"mutation A { a }"}`},
		{Path: "/gateway/graphql", Body: `{"query":"query A { a } mutation B { b }"}`},
		{Path: "/gateway/graphql"},
		{Path: "/profile/ss/api/v1/orders/BBY01-1", Body: "{}"},
		{Path: "/profile/ss/api/v1/orders/BBY01-1/cancel"},
		{Path: "/profile/ss/api/v1/orders/"},
		{Path: "/profile/ss/api/v1/orders/%2e%2e"},
		{Path: ".evil.example/purchasehistory/purchase-details"},
		{Path: "@evil.example/purchasehistory/purchase-details"},
		{Path: "//evil.example/purchasehistory/purchase-details"},
	} {
		assert.False(t, allowed(req), req)
	}
}

func TestSignIn_WaitsForAcceptedRequest(t *testing.T) {
	opts := testOptions(t)
	f := &fakeBrowser{url: purchasesURL}
	tries := 0
	err := signIn(context.Background(), opts, io.Discard, func(context.Context, *Page) error {
		if tries++; tries == 1 {
			return ErrSignedOut // the address shows before the redirect
		}
		return nil
	}, f.launch)
	require.NoError(t, err)
	assert.Equal(t, 2, tries)
	_, err = loadCookies(opts.SessionFile(), time.Now())
	require.NoError(t, err)
}

func TestSignIn_DoesNotTouchTheSignInPage(t *testing.T) {
	opts := testOptions(t)
	f := &fakeBrowser{url: origin + "/identity/signin"}
	opts.timeout = time.Second
	err := signIn(context.Background(), opts, io.Discard, func(context.Context, *Page) error { return errors.New("called") }, f.launch)
	require.ErrorIs(t, err, errTimeout)
	assert.Contains(t, f.calls, "Target.getTargets")
	assert.NotContains(t, f.calls, "Target.attachToTarget")
	_, err = os.Stat(opts.SessionFile())
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestSignIn_VerifyFailureStops(t *testing.T) {
	want := errors.New("site changed")
	err := signIn(context.Background(), testOptions(t), io.Discard, func(context.Context, *Page) error { return want }, (&fakeBrowser{url: purchasesURL}).launch)
	require.ErrorIs(t, err, want)
}

func TestSignIn_DroppedRequestsStopEarly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tries := 0
	err := signIn(ctx, testOptions(t), io.Discard, func(context.Context, *Page) error { tries++; return errRequest }, (&fakeBrowser{url: purchasesURL}).launch)
	require.ErrorIs(t, err, errRequest)
	assert.Equal(t, maxDropped, tries)
}

// The sync tells failed sign-ins from other failures by their text.
func TestErrors_OnlySignInFailuresReadAsSuch(t *testing.T) {
	assert.True(t, appsync.IsProviderAuthFailure(ErrSignedOut))
	for _, err := range []error{errNoBrowser, errBrowserPath, errPlatform, errStart, errLoad, errRequest, errForbidden, errDisconnected, errCall} {
		assert.False(t, appsync.IsProviderAuthFailure(err), err.Error())
	}
}

func TestLoadCookies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"SECRET`), 0o600))
	_, err := loadCookies(path, time.Now())
	require.ErrorIs(t, err, errSessionRead)
	assert.NotContains(t, err.Error(), "SECRET")

	require.NoError(t, os.WriteFile(path, []byte(`[{"name":"a","expires":100}]`), 0o600))
	_, err = loadCookies(path, time.Unix(200, 0))
	require.ErrorIs(t, err, ErrSignedOut)
}

func TestFindBrowser(t *testing.T) {
	missing := func(string) (string, error) { return "", os.ErrNotExist }
	_, err := findBrowser("", "linux", missing)
	require.ErrorIs(t, err, errNoBrowser)
	_, err = findBrowser("/private/name", "darwin", missing)
	require.ErrorIs(t, err, errBrowserPath)
	assert.NotContains(t, err.Error(), "/private/name")
	path, err := findBrowser("", "darwin", func(p string) (string, error) {
		if strings.Contains(p, "Microsoft Edge") {
			return p, nil
		}
		return "", os.ErrNotExist
	})
	require.NoError(t, err)
	assert.Contains(t, path, "Microsoft Edge.app")
}

func TestSignIn_ChecksEveryPurchasesTab(t *testing.T) {
	f := &fakeBrowser{tabs: `{"targetInfos":[{"targetId":"a","type":"page","url":"` + purchasesURL + `"},{"targetId":"b","type":"page","url":"` + purchasesURL + `"}]}`}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tries := 0
	err := signIn(ctx, testOptions(t), io.Discard, func(context.Context, *Page) error {
		if tries++; tries%2 == 1 {
			return ErrSignedOut // the first tab, every time
		}
		return nil
	}, f.launch)
	require.NoError(t, err)
	polls := 0
	for _, call := range f.calls {
		if call == "Target.getTargets" {
			polls++
		}
	}
	assert.Equal(t, 1, polls)
}

// GraphQL reports a refused sign-in in the body of a successful response.
func TestClose_KeepsSessionFileAfterGraphQLRefusal(t *testing.T) {
	for _, code := range []string{`"UNAUTHENTICATED"`, `"UNAUTHORIZED"`, `"401"`, `401`} {
		opts := testOptions(t)
		saveSession(t, opts)
		resp, err := json.Marshal(Response{Status: 200, Path: "/gateway/graphql", Body: `{"errors":[{"extensions":{"code":` + code + `}}]}`})
		require.NoError(t, err)
		f := &fakeBrowser{url: "about:blank", fetch: string(resp)}
		p, err := open(context.Background(), opts, accept, f.launch)
		require.NoError(t, err)
		f.mu.Lock()
		f.sid = "signed-out"
		f.mu.Unlock()
		_, err = p.Fetch(context.Background(), Request{Path: "/gateway/graphql", Body: `{"query":"query A { a }"}`})
		require.NoError(t, err)
		require.NoError(t, p.Close())
		saved, err := loadCookies(opts.SessionFile(), time.Now())
		require.NoError(t, err)
		assert.Equal(t, "new", saved[0].Value, code)
	}
}

// Best Buy can fail just after it renewed the sign-in.
func TestOpen_FailureAfterRenewalSavesSignIn(t *testing.T) {
	for want, renewed := range map[error]int{errors.New("server error"): 2, ErrSignedOut: 2, errors.New("no renewal"): 0} {
		opts := testOptions(t)
		saveSession(t, opts)
		f := &fakeBrowser{url: "about:blank", renewed: renewed}
		if renewed > 0 {
			f.redirect = origin + "/identity/signin/refresh"
		}
		opts.timeout = 3 * time.Second
		_, err := open(context.Background(), opts, func(context.Context, *Page) error { return want }, f.launch)
		require.ErrorIs(t, err, want)
		saved, err := loadCookies(opts.SessionFile(), time.Now())
		require.NoError(t, err)
		if renewed > 0 && !errors.Is(want, ErrSignedOut) {
			assert.Equal(t, "new", saved[0].Value, want.Error())
		} else {
			assert.Equal(t, "old", saved[0].Value, want.Error())
		}
	}
}

// A browser that hangs stops reading its pipe, so a write can block.
func TestConn_CancelEndsBlockedWrite(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer func() { _, _ = inR.Close(), outW.Close() }()
	c := newConn(inW, outR)
	defer c.close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.call(ctx, "", "A", nil, nil) }()
	_, err := inR.Read(make([]byte, 1)) // the rest of the message stays unread
	require.NoError(t, err)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		_ = inR.Close()
		<-done
		t.Fatal("the call ignored its cancellation")
	}
	require.ErrorIs(t, c.call(context.Background(), "", "B", nil, nil), errDisconnected, "a half-written message ends the connection")
}

// Such as doctor -timeout: the sign-in may be fine, so setup is the wrong advice.
func TestOpen_CallerDeadlineIsNotSignedOut(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := open(ctx, opts, accept, (&fakeBrowser{url: "about:blank", redirect: origin + "/identity/signin/refresh"}).launch)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestSignIn_CallerDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := signIn(ctx, testOptions(t), io.Discard, accept, (&fakeBrowser{url: origin + "/identity/signin"}).launch)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestOpen_InitialSave(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	_, err := open(context.Background(), opts, accept, (&fakeBrowser{url: "about:blank", noReply: true}).launch)
	require.ErrorIs(t, err, errLoad, "the browser may no longer take requests")
}

// Two runs at once would share one browser profile, and the browser hands a
// second start to the window that is already open. The second run must say why.
func TestOpen_SecondRunWhileOneIsOpenIsBusy(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	first := &fakeBrowser{url: "about:blank", fetch: `{"status":200,"path":"/gateway/graphql","body":"{}"}`}
	p, err := open(context.Background(), opts, accept, first.launch)
	require.NoError(t, err)

	second := &fakeBrowser{url: "about:blank"}
	_, err = open(context.Background(), opts, accept, second.launch)
	require.ErrorIs(t, err, ErrBusy)
	assert.Zero(t, second.launched, "no second browser")
	err = signIn(context.Background(), opts, io.Discard, accept, second.launch)
	require.ErrorIs(t, err, ErrBusy)
	assert.Zero(t, second.launched, "no second browser")

	require.NoError(t, p.Close())
	third := &fakeBrowser{url: "about:blank", fetch: `{"status":200,"path":"/gateway/graphql","body":"{}"}`}
	p, err = open(context.Background(), opts, accept, third.launch)
	require.NoError(t, err, "the lock is released on close")
	require.NoError(t, p.Close())
}

func TestOpen_FailedStartReleasesTheLock(t *testing.T) {
	opts := testOptions(t)
	saveSession(t, opts)
	failing := func(string, []string) (*process, error) { return nil, errors.New("no display") }
	_, err := open(context.Background(), opts, accept, failing)
	require.ErrorIs(t, err, errStart)
	f := &fakeBrowser{url: "about:blank", fetch: `{"status":200,"path":"/gateway/graphql","body":"{}"}`}
	p, err := open(context.Background(), opts, accept, f.launch)
	require.NoError(t, err)
	require.NoError(t, p.Close())
}
