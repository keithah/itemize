package browser

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var (
	errSessionRead = errors.New("the saved best buy sign-in cannot be read; run `itemize bestbuy setup`")
	errSessionSave = errors.New("the best buy sign-in could not be saved in ~/.itemize/bestbuy")
)

// cookie has the browser's own field names, for reading and for setting.
type cookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Expires  float64 `json:"expires,omitempty"` // Unix seconds; 0 for a session cookie
	Secure   bool    `json:"secure"`
	HTTPOnly bool    `json:"httpOnly"`
	SameSite string  `json:"sameSite,omitempty"`
}

func loadCookies(path string, now time.Time) ([]cookie, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- itemize's own file
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotSetUp
	}
	var all []cookie
	if err != nil || json.Unmarshal(data, &all) != nil {
		return nil, errSessionRead
	}
	var current []cookie
	for _, c := range all {
		if c.Expires == 0 || c.Expires > float64(now.Unix()) {
			current = append(current, c)
		}
	}
	if len(current) == 0 {
		return nil, ErrSignedOut
	}
	return current, nil
}

// saveCookies replaces the file with the Best Buy cookies among all.
func saveCookies(path string, all []cookie) error {
	var kept []cookie
	for _, c := range all {
		domain := strings.TrimPrefix(strings.ToLower(c.Domain), ".")
		if domain != "bestbuy.com" && !strings.HasSuffix(domain, ".bestbuy.com") {
			continue
		}
		c.Expires = max(c.Expires, 0) // the browser reports -1 for a session cookie
		kept = append(kept, c)
	}
	if len(kept) == 0 {
		return errSessionSave
	}
	data, err := json.Marshal(kept)
	if err != nil {
		return errSessionSave
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".session-*") // mode 0600
	if err != nil {
		return errSessionSave
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, writeErr := tmp.Write(data)
	if closeErr := tmp.Close(); writeErr != nil || closeErr != nil {
		return errSessionSave
	}
	if os.Rename(tmp.Name(), path) != nil {
		return errSessionSave
	}
	return nil
}
