package signin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	ebaygo "github.com/keithah/ebay-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	signedInBody  = `{"isSignin":true,"modules":{"RIVER":[{"moduleLocator":"ALL_TRANSACTIONS","data":{"items":[]}}]}}`
	signedOutBody = `{"error":"auth_required","reason_code":"invalid_session"}`
	fakeSecret    = "FAKE-COOKIE-VALUE"
	fakeCookies   = `[
		{"name":"fakesession","value":"FAKE-COOKIE-VALUE","domain":".ebay.com","path":"/","expires":-1,"session":true,"secure":true,"httpOnly":true},
		{"name":"other","value":"FAKE-OTHER","domain":".example.com","path":"/","expires":-1,"session":true}]`
)

// fakeBrowser is an in-memory browser: it answers CDP requests over io.Pipe.
type fakeBrowser struct {
	mu          sync.Mutex
	pages       func() []string // URLs of the open tabs
	ignoreClose bool            // does not react to Browser.close
	mute        bool            // never answers

	methods []string
	killed  bool

	exitOnce sync.Once
	exit     func() // ends the process
	start    time.Time
}

func (f *fakeBrowser) launch(string, []string) (*process, error) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	exited := make(chan struct{})
	f.start = time.Now()
	f.exit = func() {
		f.exitOnce.Do(func() {
			_ = inR.Close()
			_ = outW.Close()
			close(exited)
		})
	}
	go f.serve(inR, outW)
	return &process{
		in: inW, out: outR,
		wait: func() { <-exited },
		kill: func() {
			f.mu.Lock()
			f.killed = true
			f.mu.Unlock()
			f.exit()
		},
	}, nil
}

func (f *fakeBrowser) serve(r io.Reader, w io.Writer) {
	in := bufio.NewReader(r)
	for {
		msg, err := in.ReadBytes(0)
		if err != nil {
			return
		}
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(bytes.TrimSuffix(msg, []byte{0}), &req) != nil {
			return
		}
		f.mu.Lock()
		f.methods = append(f.methods, req.Method)
		f.mu.Unlock()
		if f.mute {
			continue
		}
		var result any = struct{}{}
		switch req.Method {
		case "Target.getTargets":
			infos := []map[string]string{{"type": "service_worker", "url": purchasesURL}}
			for _, u := range f.pages() {
				infos = append(infos, map[string]string{"type": "page", "url": u})
			}
			result = map[string]any{"targetInfos": infos}
		case "Storage.getCookies":
			result = map[string]any{"cookies": json.RawMessage(fakeCookies)}
		case "Browser.close":
			if f.ignoreClose {
				continue
			}
		}
		reply, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
		if _, err := w.Write(append(reply, 0)); err != nil {
			return
		}
		if req.Method == "Browser.close" {
			f.exit()
			return
		}
	}
}

func (f *fakeBrowser) called(method string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.methods {
		if m == method {
			return true
		}
	}
	return false
}

func tabs(urls ...string) func() []string { return func() []string { return urls } }

// ebayStub answers the client's requests without a network. Each response is
// used once; the last one repeats.
type ebayStub struct {
	responses []http.Response
	bodies    []string
	times     []time.Time
	cookies   []string
}

func (s *ebayStub) add(status int, header http.Header, body string) *ebayStub {
	if header == nil {
		header = http.Header{}
	}
	s.responses = append(s.responses, http.Response{StatusCode: status, Header: header})
	s.bodies = append(s.bodies, body)
	return s
}

func (s *ebayStub) RoundTrip(r *http.Request) (*http.Response, error) {
	i := min(len(s.times), len(s.responses)-1)
	s.times = append(s.times, time.Now())
	s.cookies = append(s.cookies, r.Header.Get("Cookie"))
	resp := s.responses[i]
	resp.Body = io.NopCloser(strings.NewReader(s.bodies[i]))
	resp.Request = r
	return &resp, nil
}

type fixture struct {
	flow
	root string
	out  *bytes.Buffer
}

func newFixture(t *testing.T, browser *fakeBrowser, stub *ebayStub) *fixture {
	t.Helper()
	root := t.TempDir()
	out := &bytes.Buffer{}
	return &fixture{root: root, out: out, flow: flow{
		Options: Options{
			ProfileDir: filepath.Join(root, "itemize", "browser-profile"),
			CookieFile: filepath.Join(root, "api", "cookies.json"),
			Out:        out,
		},
		launch:     browser.launch,
		httpClient: &http.Client{Transport: stub},
	}}
}

const oldCookies = `[{"name":"old","value":"KEEP-ME","domain":".ebay.com","path":"/"}]`

func (f *fixture) writeOldCookies(t *testing.T) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(f.CookieFile), 0o700))
	require.NoError(t, os.WriteFile(f.CookieFile, []byte(oldCookies), 0o600))
}

// assertUntouched checks that a failed run kept the old cookie file and left
// no cookies elsewhere.
func (f *fixture) assertUntouched(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(f.CookieFile)
	require.NoError(t, err)
	assert.Equal(t, oldCookies, string(data))
	f.assertNoTemporaryFiles(t)
}

func (f *fixture) assertNoTemporaryFiles(t *testing.T) {
	t.Helper()
	for _, dir := range []string{filepath.Dir(f.ProfileDir), filepath.Dir(f.CookieFile)} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Len(t, entries, 1, "only the profile or the cookie file may remain in %s", dir)
	}
}

// Every flow test runs in a synctest bubble. Time is fake, and the test fails
// if a goroutine is left behind.

func TestRun_WaitsThroughSignInThenSaves(t *testing.T) {
	browser := &fakeBrowser{}
	// The purchases URL shows briefly before the redirect to the sign-in page.
	browser.pages = func() []string {
		switch elapsed := time.Since(browser.start); {
		case elapsed < 3*time.Second:
			return []string{purchasesURL}
		case elapsed < 60*time.Second:
			return []string{"https://signin.ebay.com/signin/?ru=https%3A%2F%2Fwww.ebay.com%2Fmye%2F"}
		case elapsed < 120*time.Second:
			return []string{"https://www.ebay.com/splashui/captcha?ru=/mye/"}
		default:
			return []string{purchasesURL}
		}
	}
	stub := (&ebayStub{}).
		add(200, nil, signedOutBody).
		add(200, http.Header{"Set-Cookie": {"fresh=FAKE-UPDATE; Domain=.ebay.com; Path=/"}}, signedInBody)
	f := newFixture(t, browser, stub)
	f.writeOldCookies(t)

	synctest.Test(t, func(t *testing.T) {
		require.NoError(t, f.run(t.Context()))
		require.Len(t, stub.times, 2)
		assert.GreaterOrEqual(t, stub.times[1].Sub(browser.start), 120*time.Second)
	})

	saved, err := ebaygo.LoadCookies(f.CookieFile)
	require.NoError(t, err)
	require.Len(t, saved, 2, "the old file is replaced, and the update from the check is kept")
	assert.Equal(t, ebaygo.Cookie{Name: "fakesession", Value: fakeSecret, Domain: ".ebay.com", Path: "/", Secure: true, HTTPOnly: true}, saved[0])
	assert.Equal(t, "FAKE-UPDATE", saved[1].Value)
	info, err := os.Stat(f.CookieFile)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	info, err = os.Stat(f.ProfileDir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	f.assertNoTemporaryFiles(t)

	assert.Equal(t, "fakesession="+fakeSecret, stub.cookies[0], "other sites' cookies are not sent")
	assert.True(t, browser.called("Browser.close"))
	assert.False(t, browser.killed)
	assert.Contains(t, f.out.String(), "Stay signed in")
	assert.Contains(t, f.out.String(), "never sees your password")
	assert.NotContains(t, f.out.String(), "FAKE")
	assert.NotContains(t, f.out.String(), "?ru=")
}

func TestRun_PausesBetweenChecks(t *testing.T) {
	browser := &fakeBrowser{pages: tabs(purchasesURL)}
	stub := (&ebayStub{}).add(200, nil, signedOutBody).add(200, nil, signedOutBody).add(200, nil, signedInBody)
	f := newFixture(t, browser, stub)
	synctest.Test(t, func(t *testing.T) {
		require.NoError(t, f.run(t.Context()))
		require.Len(t, stub.times, 3)
		for i := 1; i < len(stub.times); i++ {
			assert.GreaterOrEqual(t, stub.times[i].Sub(stub.times[i-1]), 10*time.Second)
		}
	})
}

func TestRun_StopsWhenEbayRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		status   int
		location string
		want     string
	}{
		"captcha":     {302, "https://www.ebay.com/splashui/captcha?x=1", "bot check"},
		"daily limit": {302, "https://pages.ebay.com/limitexceeded.html", "daily page limit"},
		"server":      {503, "", "status 503"},
	} {
		t.Run(name, func(t *testing.T) {
			browser := &fakeBrowser{pages: tabs(purchasesURL)}
			stub := (&ebayStub{}).add(tc.status, http.Header{"Location": {tc.location}}, "")
			f := newFixture(t, browser, stub)
			f.writeOldCookies(t)
			synctest.Test(t, func(t *testing.T) {
				require.ErrorContains(t, f.run(t.Context()), tc.want)
			})
			assert.Len(t, stub.times, 1)
			assert.True(t, browser.called("Browser.close"))
			f.assertUntouched(t)
		})
	}
}

func TestRun_TimesOut(t *testing.T) {
	browser := &fakeBrowser{pages: tabs(purchasesURL)}
	f := newFixture(t, browser, (&ebayStub{}).add(200, nil, signedOutBody))
	f.writeOldCookies(t)
	synctest.Test(t, func(t *testing.T) {
		require.ErrorContains(t, f.run(t.Context()), "timed out after 10 minutes")
		assert.Equal(t, 10*time.Minute, time.Since(browser.start))
	})
	assert.True(t, browser.called("Browser.close"))
	f.assertUntouched(t)
}

func TestRun_Canceled(t *testing.T) {
	browser := &fakeBrowser{pages: tabs("https://signin.ebay.com/")}
	stub := (&ebayStub{}).add(200, nil, signedInBody)
	f := newFixture(t, browser, stub)
	f.writeOldCookies(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(5*time.Second, cancel)
		require.ErrorIs(t, f.run(ctx), errCanceled)
		assert.Equal(t, 5*time.Second, time.Since(browser.start))
	})
	assert.True(t, browser.called("Browser.close"), "the browser closes after a cancellation too")
	assert.Empty(t, stub.times)
	f.assertUntouched(t)
}

func TestRun_BrowserExits(t *testing.T) {
	browser := &fakeBrowser{pages: tabs("https://signin.ebay.com/")}
	f := newFixture(t, browser, &ebayStub{})
	f.writeOldCookies(t)
	synctest.Test(t, func(t *testing.T) {
		time.AfterFunc(5*time.Second, func() { browser.exit() })
		require.ErrorIs(t, f.run(t.Context()), errWindowClosed)
		assert.Equal(t, 5*time.Second, time.Since(browser.start))
	})
	assert.False(t, browser.killed)
	f.assertUntouched(t)
}

// On macOS the browser keeps running after its last window closes.
func TestRun_WindowClosedWhileBrowserRuns(t *testing.T) {
	browser := &fakeBrowser{}
	browser.pages = func() []string {
		urls := []string{"chrome://omnibox-popup.top-chrome/"}
		if elapsed := time.Since(browser.start); elapsed > 3*time.Second && elapsed < 20*time.Second {
			urls = append(urls, "https://signin.ebay.com/")
		}
		return urls
	}
	f := newFixture(t, browser, &ebayStub{})
	synctest.Test(t, func(t *testing.T) {
		require.ErrorIs(t, f.run(t.Context()), errWindowClosed)
		assert.Less(t, time.Since(browser.start), 30*time.Second)
	})
	assert.True(t, browser.called("Browser.close"))
}

func TestRun_KillsBrowserThatIgnoresClose(t *testing.T) {
	browser := &fakeBrowser{pages: tabs(purchasesURL), ignoreClose: true}
	f := newFixture(t, browser, (&ebayStub{}).add(200, nil, signedInBody))
	synctest.Test(t, func(t *testing.T) {
		require.NoError(t, f.run(t.Context()))
	})
	assert.True(t, browser.killed)
	assert.FileExists(t, f.CookieFile)
}

func TestRun_UnresponsiveBrowser(t *testing.T) {
	browser := &fakeBrowser{mute: true}
	f := newFixture(t, browser, &ebayStub{})
	synctest.Test(t, func(t *testing.T) {
		require.ErrorIs(t, f.run(t.Context()), errUnresponsive)
	})
	assert.True(t, browser.killed)
}

func TestRun_RejectsDirectoryAsCookieFile(t *testing.T) {
	f := newFixture(t, &fakeBrowser{}, &ebayStub{})
	f.CookieFile = t.TempDir()
	f.launch = func(string, []string) (*process, error) {
		t.Error("the browser must not open")
		return nil, errWindowClosed
	}
	require.ErrorContains(t, f.run(t.Context()), "is a directory")
}

func TestIsPurchasesPage(t *testing.T) {
	for raw, want := range map[string]bool{
		purchasesURL:                                     true,
		purchasesURL + "?page=1#top":                     true,
		"https://www.ebay.com/mye/":                      true,
		"http://www.ebay.com/mye/myebay/purchase":        false,
		"https://signin.ebay.com/mye/":                   false,
		"https://signin.ebay.com/?ru=" + purchasesURL:    false,
		"https://www.ebay.com.example.com/mye/":          false,
		"https://www.ebay.com@example.com/mye/":          false,
		"https://example.com/www.ebay.com/mye/":          false,
		"https://www.ebay.com:8443/mye/":                 false,
		"https://www.ebay.com/myebay/":                   false,
		"https://www.ebay.com/splashui/captcha?ru=/mye/": false,
		"about:blank":                                    false,
		"https://www.ebay.com/%zz":                       false,
		"":                                               false,
	} {
		assert.Equal(t, want, isPurchasesPage(raw), raw)
	}
}

func TestConvertCookies(t *testing.T) {
	in := []cdpCookie{
		{Cookie: ebaygo.Cookie{Name: "a", Value: "1", Domain: ".ebay.com", Path: "/", Expires: 1900000000.5, Secure: true}},
		{Cookie: ebaygo.Cookie{Name: "b", Value: "2", Domain: "www.ebay.com", Path: "/mye", Expires: -1, HTTPOnly: true}, Session: true},
		{Cookie: ebaygo.Cookie{Name: "c", Value: "3", Domain: "ebay.com", Path: "/"}, Session: true},
		{Cookie: ebaygo.Cookie{Name: "d", Value: "4", Domain: ".notebay.com"}},
		{Cookie: ebaygo.Cookie{Name: "e", Value: "5", Domain: "ebay.com.example.com"}},
		{Cookie: ebaygo.Cookie{Name: "f", Value: "6", Domain: ".ebay.de"}},
		{Cookie: ebaygo.Cookie{Name: "g", Value: "7"}},
	}
	assert.Equal(t, []ebaygo.Cookie{
		{Name: "a", Value: "1", Domain: ".ebay.com", Path: "/", Expires: 1900000000.5, Secure: true},
		{Name: "b", Value: "2", Domain: "www.ebay.com", Path: "/mye", HTTPOnly: true},
		{Name: "c", Value: "3", Domain: "ebay.com", Path: "/"},
	}, ebayCookies(in))
}
