package secrets

import (
	"errors"
	"testing"

	"github.com/zalando/go-keyring"
)

func TestService(t *testing.T) {
	t.Setenv("ANNOUNCER_KEYRING_SERVICE", "")
	if s, _ := Service(); s != "announcer" {
		t.Errorf("default = %q", s)
	}
	t.Setenv("ANNOUNCER_KEYRING_SERVICE", "announcer-test")
	if s, _ := Service(); s != "announcer-test" {
		t.Errorf("override = %q", s)
	}
	for _, bad := range []string{"castwright", "castwright/x"} {
		t.Setenv("ANNOUNCER_KEYRING_SERVICE", bad)
		if _, err := Service(); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

// The keyring wrapper, against go-keyring's in-memory mock: never the real
// keyring in tests.
func TestKeyring(t *testing.T) {
	keyring.MockInit()
	t.Setenv("ANNOUNCER_KEYRING_SERVICE", "announcer-test")
	k, err := NewKeyring()
	if err != nil {
		t.Fatal(err)
	}
	testStore(t, k)
}

func TestMemory(t *testing.T) {
	testStore(t, NewMemory())
}

func testStore(t *testing.T, s Store) {
	t.Helper()
	if _, err := s.Get("discord-tns"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty Get: %v", err)
	}
	if err := s.Set("discord-tns", "v1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Set("discord-tns", "v2"); err != nil {
		t.Fatal(err)
	}
	if v, err := s.Get("discord-tns"); err != nil || v != "v2" {
		t.Fatalf("Get = %q, %v", v, err)
	}
	if err := s.Delete("discord-tns"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("discord-tns"); err != nil {
		t.Fatalf("second Delete: %v", err)
	}
	if _, err := s.Get("discord-tns"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Delete: %v", err)
	}
}
