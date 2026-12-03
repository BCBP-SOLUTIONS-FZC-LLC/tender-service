package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// SecretFile is the path of a secret mounted from the platform secret store
// (§17.8 rule 1). Read returns the file's current content on every call, so a
// rotated secret takes effect at its next use without a restart (rule 2).
type SecretFile string

// ErrSecretUnset is returned by Read when no path was configured.
var ErrSecretUnset = errors.New("secret file not configured")

// Set reports whether a path is configured.
func (s SecretFile) Set() bool { return s != "" }

// Read returns the secret's content with surrounding whitespace removed. The
// error names the path only, never the content.
func (s SecretFile) Read() (string, error) {
	if s == "" {
		return "", ErrSecretUnset
	}
	b, err := os.ReadFile(string(s))
	if err != nil {
		return "", fmt.Errorf("read secret file %s: %w", string(s), err)
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return "", fmt.Errorf("secret file %s is empty", string(s))
	}
	return v, nil
}
