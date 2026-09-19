package webapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"
)

// claudeOAuth is the parsed claudeAiOauth subobject of the credentials blob.
type claudeOAuth struct {
	AccessToken  string   `json:"accessToken"`
	RefreshToken string   `json:"refreshToken,omitempty"`
	ExpiresAt    int64    `json:"expiresAt,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
}

// expired reports whether the access token is at or past its expiry once
// `leeway` is applied. Returns false when ExpiresAt is unset; the caller falls
// back to the upstream response in that case.
func (c claudeOAuth) expired(now time.Time, leeway time.Duration) bool {
	if c.ExpiresAt == 0 {
		return false
	}
	exp := time.UnixMilli(c.ExpiresAt)
	return !now.Add(leeway).Before(exp)
}

// credentialStore reads the JSON blob containing claudeAiOauth.
type credentialStore interface {
	Read() ([]byte, error)
}

// adaptiveCredentialStore reads from the on-disk credentials file, falling
// back to the macOS keychain when the file is missing on darwin.
type adaptiveCredentialStore struct {
	path string
}

func (s *adaptiveCredentialStore) Read() ([]byte, error) {
	if s.path != "" {
		data, err := os.ReadFile(s.path)
		if err == nil {
			return data, nil
		}
		if !errors.Is(err, os.ErrNotExist) || runtime.GOOS != "darwin" {
			return nil, fmt.Errorf("read credentials: %w", err)
		}
	} else if runtime.GOOS != "darwin" {
		return nil, errors.New("usage: credentials path is empty")
	}
	data, err := keychainReader()
	if err != nil {
		return nil, fmt.Errorf("read credentials (keychain): %w", err)
	}
	return data, nil
}

// readOAuth parses the claudeAiOauth section out of the raw credentials blob.
func readOAuth(data []byte) (claudeOAuth, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return claudeOAuth{}, fmt.Errorf("parse credentials: %w", err)
	}
	raw, ok := top["claudeAiOauth"]
	if !ok || len(raw) == 0 {
		return claudeOAuth{}, errors.New("usage: claudeAiOauth missing")
	}
	var o claudeOAuth
	if err := json.Unmarshal(raw, &o); err != nil {
		return claudeOAuth{}, fmt.Errorf("parse claudeAiOauth: %w", err)
	}
	if o.AccessToken == "" {
		return claudeOAuth{}, errors.New("usage: claudeAiOauth.accessToken missing")
	}
	return o, nil
}
