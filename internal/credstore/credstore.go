// Package credstore keeps scoped database credentials out of files that an
// agent or a repository can read. The default is the operating system
// credential manager. There is no automatic plaintext fallback: if the
// credential manager is unavailable the caller must choose a provider
// explicitly.
package credstore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/zalando/go-keyring"
)

// ProviderEnvironmentVariable selects the provider explicitly:
//
//	keyring           operating system credential manager (default)
//	file:/abs/dir     protected files; LOCAL-ONLY credentials for development
//	                  and tests. Never chosen automatically.
const ProviderEnvironmentVariable = "PGENGRAM_CREDENTIAL_PROVIDER"

const keyringService = "pgengram"

// ErrNotFound reports a missing credential.
var ErrNotFound = errors.New("credential not found")

// ErrUnavailable reports that the provider cannot be used.
var ErrUnavailable = errors.New("credential store unavailable")

// Store holds secrets by opaque handle.
type Store interface {
	// Name is the provider specification recorded in a binding.
	Name() string
	// LocalOnly reports that secrets from this store may only be used for
	// loopback databases.
	LocalOnly() bool
	Put(handle, secret string) error
	Get(handle string) (string, error)
	Delete(handle string) error
}

var handlePattern = regexp.MustCompile(`^[a-z0-9]{8,64}$`)

// Open returns the store for a provider specification ("" means keyring).
func Open(specification string) (Store, error) {
	switch {
	case specification == "" || specification == "keyring":
		return keyringStore{}, nil
	case strings.HasPrefix(specification, "file:"):
		directory := strings.TrimPrefix(specification, "file:")
		if !filepath.IsAbs(directory) {
			return nil, fmt.Errorf("%w: the file provider needs an absolute directory", ErrUnavailable)
		}
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return nil, fmt.Errorf("%w: cannot create the credential directory", ErrUnavailable)
		}
		info, err := os.Stat(directory)
		if err != nil || info.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("%w: the credential directory must be private (mode 0700)", ErrUnavailable)
		}
		return fileStore{directory: directory}, nil
	default:
		return nil, fmt.Errorf("%w: unknown provider; use keyring or file:/absolute/dir", ErrUnavailable)
	}
}

type keyringStore struct{}

func (keyringStore) Name() string    { return "keyring" }
func (keyringStore) LocalOnly() bool { return false }

func (keyringStore) Put(handle, secret string) error {
	if !handlePattern.MatchString(handle) {
		return errors.New("invalid credential handle")
	}
	if err := keyring.Set(keyringService, handle, secret); err != nil {
		return fmt.Errorf("%w: the operating system credential manager refused the secret; set %s to an explicit provider or use a protected prompt",
			ErrUnavailable, ProviderEnvironmentVariable)
	}
	return nil
}

func (keyringStore) Get(handle string) (string, error) {
	if !handlePattern.MatchString(handle) {
		return "", errors.New("invalid credential handle")
	}
	secret, err := keyring.Get(keyringService, handle)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("%w: the operating system credential manager is not reachable", ErrUnavailable)
	}
	return secret, nil
}

func (keyringStore) Delete(handle string) error {
	if !handlePattern.MatchString(handle) {
		return errors.New("invalid credential handle")
	}
	if err := keyring.Delete(keyringService, handle); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return fmt.Errorf("%w: could not delete the credential", ErrUnavailable)
	}
	return nil
}

type fileStore struct{ directory string }

func (s fileStore) Name() string  { return "file:" + s.directory }
func (fileStore) LocalOnly() bool { return true }

func (s fileStore) path(handle string) (string, error) {
	if !handlePattern.MatchString(handle) {
		return "", errors.New("invalid credential handle")
	}
	return filepath.Join(s.directory, handle+".secret"), nil
}

func (s fileStore) Put(handle, secret string) error {
	path, err := s.path(handle)
	if err != nil {
		return err
	}
	return os.WriteFile(path, []byte(secret), 0o600)
}

func (s fileStore) Get(handle string) (string, error) {
	path, err := s.path(handle)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("%w: cannot read the credential", ErrUnavailable)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%w: the credential file is readable by others", ErrUnavailable)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%w: cannot read the credential", ErrUnavailable)
	}
	return string(contents), nil
}

func (s fileStore) Delete(handle string) error {
	path, err := s.path(handle)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
