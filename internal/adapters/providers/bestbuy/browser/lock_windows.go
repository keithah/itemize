//go:build windows

package browser

// lockProfile is never reached on Windows, where startPage returns errPlatform.
func lockProfile(string) (func(), error) { return nil, errPlatform }
