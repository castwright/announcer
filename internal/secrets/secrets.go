// Package secrets keeps webhook URLs, app passwords and tokens in the OS
// keyring: Keychain on macOS, Secret Service on Linux, Credential Manager on
// Windows. Nothing secret is ever written to config, history or a log.
//
// Everything lives under one keyring service, "announcer", one entry per
// target id. ANNOUNCER_KEYRING_SERVICE moves it to another service, which is
// how tests and the bench keep off real sign-ins. It is never "castwright":
// the engine's sign-ins live there.
package secrets

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/zalando/go-keyring"
)

// DefaultService is the keyring service secrets live under.
const DefaultService = "announcer"

// ErrNotFound is Get's answer when nothing is stored.
var ErrNotFound = errors.New("not in the keyring")

// Store reads and writes one secret per account (a target id, or "app:<name>"
// for a developer app's secret).
type Store interface {
	Get(account string) (string, error)
	Set(account, value string) error
	Delete(account string) error
}

// Service is the keyring service to use: $ANNOUNCER_KEYRING_SERVICE, or
// "announcer".
func Service() (string, error) {
	s := strings.TrimSpace(os.Getenv("ANNOUNCER_KEYRING_SERVICE"))
	if s == "" {
		return DefaultService, nil
	}
	if s == "castwright" || strings.HasPrefix(s, "castwright/") {
		return "", fmt.Errorf("ANNOUNCER_KEYRING_SERVICE=%s is the engine's keyring service; pick another", s)
	}
	return s, nil
}

// Keyring is the OS keyring.
type Keyring struct {
	service string
}

// NewKeyring returns the OS keyring under Service().
func NewKeyring() (*Keyring, error) {
	s, err := Service()
	if err != nil {
		return nil, err
	}
	return &Keyring{service: s}, nil
}

// ServiceName is the keyring service this store uses.
func (k *Keyring) ServiceName() string { return k.service }

// Get returns the stored secret, or ErrNotFound.
func (k *Keyring) Get(account string) (string, error) {
	v, err := keyring.Get(k.service, account)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", ErrNotFound
	}
	if err != nil {
		// The keyring's own error never holds the secret, but say which
		// entry so a locked keyring is easy to spot.
		return "", fmt.Errorf("keyring %s/%s: %w", k.service, account, err)
	}
	return v, nil
}

// Set stores a secret, replacing any before it.
func (k *Keyring) Set(account, value string) error {
	if err := keyring.Set(k.service, account, value); err != nil {
		return fmt.Errorf("keyring %s/%s: %w", k.service, account, err)
	}
	return nil
}

// Delete removes a secret. Removing one that isn't there is fine.
func (k *Keyring) Delete(account string) error {
	err := keyring.Delete(k.service, account)
	if err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return fmt.Errorf("keyring %s/%s: %w", k.service, account, err)
	}
	return nil
}

// Memory is a Store for tests.
type Memory struct {
	mu sync.Mutex
	m  map[string]string
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory { return &Memory{m: map[string]string{}} }

// Get returns the stored secret, or ErrNotFound.
func (s *Memory) Get(account string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[account]
	if !ok {
		return "", ErrNotFound
	}
	return v, nil
}

// Set stores a secret.
func (s *Memory) Set(account, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[account] = value
	return nil
}

// Delete removes a secret.
func (s *Memory) Delete(account string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, account)
	return nil
}
