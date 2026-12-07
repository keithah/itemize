package signin

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeBrowserEnv turns the test binary into a stand-in browser, so the tests
// cover the real process and pipe handling without opening a browser.
const fakeBrowserEnv = "ITEMIZE_TEST_FAKE_BROWSER"

func TestMain(m *testing.M) {
	mode := os.Getenv(fakeBrowserEnv)
	if mode == "" {
		os.Exit(m.Run())
	}
	if mode == "exit" {
		os.Exit(0)
	}
	// Bound the lifetime in case the test dies.
	time.AfterFunc(time.Minute, func() { os.Exit(1) })
	args, _ := json.Marshal(os.Args[1:])
	if os.WriteFile(mode, args, 0o600) != nil {
		os.Exit(1)
	}
	b := &fakeBrowser{pages: tabs("about:blank"), exit: func() { os.Exit(0) }}
	b.serve(os.NewFile(3, "in"), os.NewFile(4, "out"))
}

func skipOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("browser sign-in is unsupported on Windows")
	}
}

func testBinary(t *testing.T) string {
	t.Helper()
	path, err := os.Executable()
	require.NoError(t, err)
	return path
}

func TestLaunchBrowser_TalksOverPipesAndCloses(t *testing.T) {
	skipOnWindows(t)
	argsFile := filepath.Join(t.TempDir(), "args.json")
	t.Setenv(fakeBrowserEnv, argsFile)

	proc, err := launchBrowser(testBinary(t), browserArgs("/tmp/fake-profile"))
	require.NoError(t, err)
	b := attach(proc)
	urls, err := b.pageURLs(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, []string{"about:blank"}, urls)
	b.shutdown()

	data, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	var args []string
	require.NoError(t, json.Unmarshal(data, &args))
	assert.Equal(t, []string{
		"--user-data-dir=/tmp/fake-profile",
		"--remote-debugging-pipe",
		"--no-first-run",
		"--no-default-browser-check",
		"https://www.ebay.com/mye/myebay/purchase",
	}, args)
}

// A browser whose profile is already open passes the URL on and exits.
func TestRun_ProfileInUse(t *testing.T) {
	skipOnWindows(t)
	t.Setenv(fakeBrowserEnv, "exit")
	root := t.TempDir()
	err := Run(t.Context(), Options{
		BrowserPath: testBinary(t),
		ProfileDir:  filepath.Join(root, "profile"),
		CookieFile:  filepath.Join(root, "cookies.json"),
		Out:         io.Discard,
	})
	require.ErrorContains(t, err, "exited before sign-in could start")
	assert.ErrorContains(t, err, filepath.Join(root, "profile"))
	assert.NoFileExists(t, filepath.Join(root, "cookies.json"))
}

func TestLaunchBrowser_StartFailure(t *testing.T) {
	_, err := launchBrowser(filepath.Join(t.TempDir(), "missing"), nil)
	require.Error(t, err)
}

func TestFindBrowser(t *testing.T) {
	installed := func(paths ...string) func(string) (string, error) {
		return func(p string) (string, error) {
			for _, want := range paths {
				if p == want {
					return "/resolved/" + filepath.Base(p), nil
				}
			}
			return "", exec.ErrNotFound
		}
	}
	const macChrome = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	const macEdge = "/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge"

	got, err := findBrowser("", "darwin", installed(macEdge, macChrome))
	require.NoError(t, err)
	assert.Equal(t, "/resolved/Google Chrome", got, "Chrome is preferred")

	got, err = findBrowser("", "darwin", installed(macEdge))
	require.NoError(t, err)
	assert.Equal(t, "/resolved/Microsoft Edge", got)

	got, err = findBrowser("", "linux", installed("chromium", "microsoft-edge-stable"))
	require.NoError(t, err)
	assert.Equal(t, "/resolved/microsoft-edge-stable", got)

	t.Setenv("ProgramFiles", "/pf")
	chrome := filepath.Join("/pf", "Google", "Chrome", "Application", "chrome.exe")
	got, err = findBrowser("", "windows", installed(chrome))
	require.NoError(t, err)
	assert.Equal(t, "/resolved/chrome.exe", got)

	got, err = findBrowser("/opt/mine", "darwin", installed("/opt/mine", macChrome))
	require.NoError(t, err)
	assert.Equal(t, "/resolved/mine", got, "-browser overrides")

	_, err = findBrowser("/opt/missing", "darwin", installed(macChrome))
	require.ErrorContains(t, err, "-browser")

	_, err = findBrowser("", "linux", func(string) (string, error) { return "", errors.New("no") })
	require.ErrorContains(t, err, "-browser <path>")
}

func TestCheckPlatform(t *testing.T) {
	require.NoError(t, checkPlatform("darwin"))
	require.NoError(t, checkPlatform("linux"))
	require.ErrorContains(t, checkPlatform("windows"), "docs/ebay-specifics.md")
}

func TestBrowserProfileDir(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}
	const usual = "/home/me/.itemize/ebay/browser-profile"
	const snap = "/home/me/snap/chromium/common/itemize-ebay-profile"
	for path, want := range map[string]string{
		"/snap/bin/chromium": snap,
		write("chromium-browser", "#!/bin/sh\nexec /snap/bin/chromium \"$@\"\n"): snap,
		write("google-chrome", "#!/bin/bash\nexec /opt/google/chrome/chrome\n"):  usual,
		write("binary", "\x7fELF /snap/bin/chromium"):                            usual,
		filepath.Join(dir, "missing"):                                            usual,
	} {
		assert.Equal(t, want, browserProfileDir(path, "/home/me", usual), path)
	}
}
