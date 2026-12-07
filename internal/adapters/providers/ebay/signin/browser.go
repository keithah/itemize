package signin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	ebaygo "github.com/keithah/ebay-go"
)

// closeTimeout is how long the browser may take to close before it is killed.
const closeTimeout = 10 * time.Second

// checkPlatform rejects Windows, where Go cannot pass the pipes to a child
// process (exec.Cmd.ExtraFiles).
func checkPlatform(goos string) error {
	if goos == "windows" {
		return errors.New("browser sign-in is not supported on Windows; create the cookie file by hand as described in docs/ebay-specifics.md")
	}
	return nil
}

// findBrowser returns the program to run: override if set, or else the first
// installed of Chrome, Edge, and Chromium. lookPath is exec.LookPath.
func findBrowser(override, goos string, lookPath func(string) (string, error)) (string, error) {
	if override != "" {
		path, err := lookPath(override)
		if err != nil {
			return "", fmt.Errorf("-browser %q is not a program that can run; on macOS, name the file inside the app, such as \"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome\"", override)
		}
		return path, nil
	}
	for _, candidate := range browserCandidates(goos) {
		if path, err := lookPath(candidate); err == nil {
			return path, nil
		}
	}
	return "", errors.New("found no Google Chrome, Microsoft Edge, or Chromium; install one, or name its program with -browser <path>")
}

func browserCandidates(goos string) []string {
	var candidates []string
	switch goos {
	case "darwin":
		dirs := []string{"/Applications"}
		if home, err := os.UserHomeDir(); err == nil {
			dirs = append(dirs, filepath.Join(home, "Applications"))
		}
		for _, name := range []string{"Google Chrome", "Microsoft Edge", "Chromium"} {
			for _, dir := range dirs {
				candidates = append(candidates, filepath.Join(dir, name+".app", "Contents", "MacOS", name))
			}
		}
	case "windows":
		for _, program := range []string{"Google/Chrome/Application/chrome.exe", "Microsoft/Edge/Application/msedge.exe", "Chromium/Application/chrome.exe"} {
			for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "LocalAppData"} {
				if dir := os.Getenv(env); dir != "" {
					candidates = append(candidates, filepath.Join(dir, filepath.FromSlash(program)))
				}
			}
		}
	default:
		candidates = []string{
			"google-chrome", "google-chrome-stable", "/opt/google/chrome/chrome",
			"microsoft-edge", "microsoft-edge-stable", "/opt/microsoft/msedge/msedge",
			"chromium", "chromium-browser", "/snap/bin/chromium",
		}
	}
	return candidates
}

var snapScript = regexp.MustCompile(`/snap/bin/([a-z0-9-]+)`)

// snapName returns the name of the Snap package that provides the program, or
// "" if it is not from a Snap. Ubuntu's chromium-browser is a script that
// starts the Snap.
func snapName(path string) string {
	if m := snapScript.FindStringSubmatch(path); m != nil {
		return m[1]
	}
	f, err := os.Open(path) // #nosec G304 -- the browser that is about to run
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	script, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil || !bytes.HasPrefix(script, []byte("#!")) {
		return ""
	}
	if m := snapScript.FindSubmatch(script); m != nil {
		return string(m[1])
	}
	return ""
}

// browserProfileDir returns the profile directory that the browser can use. A
// Snap cannot open hidden directories in the home directory, so it gets one in
// its own data directory.
func browserProfileDir(path, home, profileDir string) string {
	if name := snapName(path); name != "" {
		return filepath.Join(home, "snap", name, "common", "itemize-ebay-profile")
	}
	return profileDir
}

func browserArgs(profileDir string) []string {
	return []string{
		"--user-data-dir=" + profileDir,
		"--remote-debugging-pipe",
		"--no-first-run",
		"--no-default-browser-check",
		purchasesURL,
	}
}

// process is a running browser and the ends of its debugging pipes.
type process struct {
	in   io.WriteCloser
	out  io.ReadCloser
	wait func() // blocks until the process has ended
	kill func()
}

// launchBrowser starts the browser. Its output is discarded because it can
// contain page URLs.
func launchBrowser(path string, args []string) (*process, error) {
	childIn, in, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create browser pipe: %w", err)
	}
	defer func() { _ = childIn.Close() }()
	out, childOut, err := os.Pipe()
	if err != nil {
		_ = in.Close()
		return nil, fmt.Errorf("create browser pipe: %w", err)
	}
	defer func() { _ = childOut.Close() }()

	// #nosec G204 -- the program is an installed browser or the user's -browser.
	cmd := exec.Command(path, args...)
	// The browser reads requests from fd 3 and writes replies to fd 4.
	cmd.ExtraFiles = []*os.File{childIn, childOut}
	if err := cmd.Start(); err != nil {
		_ = in.Close()
		_ = out.Close()
		return nil, fmt.Errorf("start the browser: %w", err)
	}
	return &process{
		in: in, out: out,
		wait: func() { _ = cmd.Wait() },
		kill: func() { _ = cmd.Process.Kill() },
	}, nil
}

// browser is a process that itemize is connected to. shutdown must be called.
type browser struct {
	proc   *process
	conn   *cdpConn
	exited chan struct{}
}

func attach(proc *process) *browser {
	b := &browser{proc: proc, conn: newCDPConn(proc.in, proc.out), exited: make(chan struct{})}
	go func() {
		defer close(b.exited)
		proc.wait()
	}()
	return b
}

// shutdown closes the browser and returns when its process has ended.
func (b *browser) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	_ = b.conn.call(ctx, "Browser.close", nil)
	select {
	case <-b.exited:
	case <-ctx.Done():
		b.proc.kill()
		<-b.exited
	}
	b.conn.close()
}

// pageURLs returns the URLs of the open tabs.
func (b *browser) pageURLs(ctx context.Context) ([]string, error) {
	var result struct {
		TargetInfos []struct {
			Type string `json:"type"`
			URL  string `json:"url"`
		} `json:"targetInfos"`
	}
	if err := b.conn.call(ctx, "Target.getTargets", &result); err != nil {
		return nil, err
	}
	var urls []string
	for _, target := range result.TargetInfos {
		if target.Type == "page" && !isBrowserUI(target.URL) {
			urls = append(urls, target.URL)
		}
	}
	return urls, nil
}

// isBrowserUI reports whether a page is part of the browser's own interface,
// such as chrome://omnibox-popup.top-chrome/. Such a page is not a tab.
func isBrowserUI(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && strings.HasSuffix(u.Host, ".top-chrome")
}

// cdpCookie is a cookie as the browser reports it. The shared fields have the
// same JSON names in the cookie file.
type cdpCookie struct {
	ebaygo.Cookie
	Session bool `json:"session"`
}

// cookies returns the profile's eBay cookies.
func (b *browser) cookies(ctx context.Context) ([]ebaygo.Cookie, error) {
	var result struct {
		Cookies []cdpCookie `json:"cookies"`
	}
	if err := b.conn.call(ctx, "Storage.getCookies", &result); err != nil {
		return nil, err
	}
	return ebayCookies(result.Cookies), nil
}

// ebayCookies keeps the cookies of ebay.com and its subdomains, including
// session cookies, which hold most of the sign-in.
func ebayCookies(all []cdpCookie) []ebaygo.Cookie {
	var kept []ebaygo.Cookie
	for _, c := range all {
		domain := strings.ToLower(strings.TrimPrefix(c.Domain, "."))
		if domain != "ebay.com" && !strings.HasSuffix(domain, ".ebay.com") {
			continue
		}
		if c.Session {
			c.Expires = 0
		}
		kept = append(kept, c.Cookie)
	}
	return kept
}
