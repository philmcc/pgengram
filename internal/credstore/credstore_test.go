package credstore_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zalando/go-keyring"

	"github.com/philmcc/pgengram/internal/credstore"
)

func TestKeyringStoreRoundTripWithMockedOperatingSystemKeyring(t *testing.T) {
	keyring.MockInit() // never touches the real credential manager
	store, err := credstore.Open("")
	if err != nil {
		t.Fatal(err)
	}
	if store.Name() != "keyring" || store.LocalOnly() {
		t.Fatalf("default provider must be the keyring and not local-only: %s", store.Name())
	}
	if _, err := store.Get("abcdefgh1234"); !errors.Is(err, credstore.ErrNotFound) {
		t.Fatalf("want not found, got %v", err)
	}
	if err := store.Put("abcdefgh1234", "secret-value"); err != nil {
		t.Fatal(err)
	}
	if secret, err := store.Get("abcdefgh1234"); err != nil || secret != "secret-value" {
		t.Fatalf("round trip failed: %q %v", secret, err)
	}
	if err := store.Delete("abcdefgh1234"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get("abcdefgh1234"); !errors.Is(err, credstore.ErrNotFound) {
		t.Fatalf("want not found after delete, got %v", err)
	}
}

func TestUnavailableKeyringFailsClearlyWithoutPlaintextFallback(t *testing.T) {
	keyring.MockInitWithError(errors.New("no credential manager on this host"))
	store, _ := credstore.Open("keyring")
	if err := store.Put("abcdefgh1234", "secret"); !errors.Is(err, credstore.ErrUnavailable) {
		t.Fatalf("want unavailable, got %v", err)
	}
	if _, err := store.Get("abcdefgh1234"); !errors.Is(err, credstore.ErrUnavailable) {
		t.Fatalf("want unavailable, got %v", err)
	}
}

func TestFileStoreIsExplicitPrivateAndLocalOnly(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "credentials")
	store, err := credstore.Open("file:" + directory)
	if err != nil {
		t.Fatal(err)
	}
	if !store.LocalOnly() {
		t.Fatal("file provider must be local-only")
	}
	if err := store.Put("abcdefgh1234", "secret"); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(filepath.Join(directory, "abcdefgh1234.secret"))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("secret file mode is %v", info.Mode().Perm())
	}
	if err := os.Chmod(filepath.Join(directory, "abcdefgh1234.secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get("abcdefgh1234"); !errors.Is(err, credstore.ErrUnavailable) {
		t.Fatalf("a world-readable secret must be refused, got %v", err)
	}
	for _, handle := range []string{"../escape", "UPPER", "short", "a/b/c/d/e/f"} {
		if err := store.Put(handle, "x"); err == nil {
			t.Fatalf("handle %q must be rejected", handle)
		}
	}
	if _, err := credstore.Open("file:relative/dir"); !errors.Is(err, credstore.ErrUnavailable) {
		t.Fatalf("relative directory must be refused, got %v", err)
	}
	if _, err := credstore.Open("plaintext"); !errors.Is(err, credstore.ErrUnavailable) {
		t.Fatalf("unknown provider must be refused, got %v", err)
	}
}
