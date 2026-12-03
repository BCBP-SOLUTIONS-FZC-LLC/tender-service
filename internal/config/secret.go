package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

type SecretFile string

var ErrSecretUnset = errors.New("secret file not configured")

func (s SecretFile) Set() bool { return s != "" }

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
