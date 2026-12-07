package browser

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

// process is a running browser and the ends of its debugging pipes.
type process struct {
	in   io.WriteCloser
	out  io.ReadCloser
	wait func() // blocks until the process has ended
	kill func()
}

type launcher func(path string, args []string) (*process, error)

// launch starts the browser. Its output is discarded because it can contain
// page addresses.
func launch(path string, args []string) (*process, error) {
	childIn, in, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer func() { _ = childIn.Close() }()
	out, childOut, err := os.Pipe()
	if err != nil {
		_ = in.Close()
		return nil, err
	}
	defer func() { _ = childOut.Close() }()

	// #nosec G204 -- the program is an installed browser or the user's choice.
	cmd := exec.Command(path, args...)
	// The browser reads requests from fd 3 and writes replies to fd 4.
	cmd.ExtraFiles = []*os.File{childIn, childOut}
	if err := cmd.Start(); err != nil {
		_ = in.Close()
		_ = out.Close()
		return nil, err
	}
	return &process{
		in: in, out: out,
		wait: func() { _ = cmd.Wait() },
		kill: func() { _ = cmd.Process.Kill() },
	}, nil
}

// findBrowser returns override if set, or else the first installed browser.
// lookPath is exec.LookPath.
func findBrowser(override, goos string, lookPath func(string) (string, error)) (string, error) {
	if override != "" {
		path, err := lookPath(override)
		if err != nil {
			return "", errBrowserPath
		}
		return path, nil
	}
	candidates := []string{
		"google-chrome", "google-chrome-stable", "/opt/google/chrome/chrome",
		"microsoft-edge", "microsoft-edge-stable", "chromium", "chromium-browser",
	}
	if goos == "darwin" {
		dirs := []string{"/Applications"}
		if home, err := os.UserHomeDir(); err == nil {
			dirs = append(dirs, filepath.Join(home, "Applications"))
		}
		candidates = nil
		for _, name := range []string{"Google Chrome", "Microsoft Edge", "Chromium"} {
			for _, dir := range dirs {
				candidates = append(candidates, filepath.Join(dir, name+".app", "Contents", "MacOS", name))
			}
		}
	}
	for _, candidate := range candidates {
		if path, err := lookPath(candidate); err == nil {
			return path, nil
		}
	}
	return "", errNoBrowser
}
