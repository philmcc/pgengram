// Package binding stores non-secret local bindings outside any repository
// and validates the actual checkout against them. A binding pins the
// canonical checkout path, its git identity, the expected deployment and
// project, and a credential handle. A remote URL, project name, branch,
// prompt or tool argument is never authority: an unknown, ambiguous or
// changed checkout fails before any credential is read.
package binding

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ConfigDirectoryEnvironmentVariable overrides the private configuration
// directory. It is read from the launching environment, never from a
// repository file.
const ConfigDirectoryEnvironmentVariable = "PGENGRAM_CONFIG_DIR"

// ErrCheckoutMismatch reports that the actual checkout is not the bound one.
// No memory call may follow it.
var ErrCheckoutMismatch = errors.New("checkout does not match the binding")

// ErrNotFound reports an unknown binding or profile.
var ErrNotFound = errors.New("not found in the local configuration")

// Profile is the non-secret record of one imported scoped credential.
type Profile struct {
	ProfileID          string    `json:"profile_id"`
	DeploymentID       string    `json:"deployment_id"`
	WorkspaceID        string    `json:"workspace_id"`
	WorkspacePolicy    string    `json:"workspace_policy"`
	ProjectID          string    `json:"project_id"`
	ProjectTitle       string    `json:"project_title"`
	PrincipalAlias     string    `json:"principal_alias"`
	CredentialProvider string    `json:"credential_provider"`
	CredentialHandle   string    `json:"credential_handle"`
	LocalOnly          bool      `json:"local_only"`
	ImportedAt         time.Time `json:"imported_at"`
}

// Binding ties one canonical checkout to one profile.
type Binding struct {
	BindingID          string `json:"binding_id"`
	ProfileID          string `json:"profile_id"`
	CanonicalPath      string `json:"canonical_path"`
	GitCommonDirectory string `json:"git_common_directory"`
	IsLinkedWorktree   bool   `json:"is_linked_worktree"`
	RemoteIdentity     string `json:"remote_identity"`
	RootCommit         string `json:"root_commit"`
	DeploymentID       string `json:"deployment_id"`
	WorkspaceID        string `json:"workspace_id"`
	WorkspacePolicy    string `json:"workspace_policy"`
	ProjectID          string `json:"project_id"`
	CredentialProvider string `json:"credential_provider"`
	CredentialHandle   string `json:"credential_handle"`
	LocalOnly          bool   `json:"local_only"`
	// StoredAt is the canonical path of this file. A copied configuration
	// no longer matches it.
	StoredAt  string    `json:"stored_at"`
	CreatedAt time.Time `json:"created_at"`
}

// Store is the private local configuration directory.
type Store struct {
	directory string
}

var identifierPattern = regexp.MustCompile(`^[a-z0-9]{8,64}$`)

// NewIdentifier returns a random lower-case identifier for profiles,
// bindings and credential handles.
func NewIdentifier() string {
	buffer := make([]byte, 10)
	if _, err := rand.Read(buffer); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buffer)
}

// DefaultDirectory returns the OS-specific private configuration directory,
// or the explicit override.
func DefaultDirectory() (string, error) {
	if override := os.Getenv(ConfigDirectoryEnvironmentVariable); override != "" {
		if !filepath.IsAbs(override) {
			return "", fmt.Errorf("%s must be an absolute path", ConfigDirectoryEnvironmentVariable)
		}
		return override, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("no user configuration directory: %w", err)
	}
	return filepath.Join(base, "pgengram"), nil
}

// OpenStore opens (creating if needed) the configuration directory. It must
// be private and must not live inside a git working tree.
func OpenStore(ctx context.Context, directory string) (*Store, error) {
	for _, sub := range []string{"", "profiles", "bindings"} {
		if err := os.MkdirAll(filepath.Join(directory, sub), 0o700); err != nil {
			return nil, fmt.Errorf("create configuration directory: %w", err)
		}
	}
	canonical, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return nil, fmt.Errorf("resolve configuration directory: %w", err)
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("the configuration directory must be private (mode 0700)")
	}
	if _, err := gitOutput(ctx, canonical, "rev-parse", "--show-toplevel"); err == nil {
		return nil, errors.New("the configuration directory is inside a git repository; bindings must live outside every checkout")
	}
	return &Store{directory: canonical}, nil
}

// InsideRepository reports whether the directory lies inside a git work tree.
// Files that hold credentials must not be written there. A directory that
// does not exist yet is judged by its nearest existing ancestor.
func InsideRepository(ctx context.Context, directory string) bool {
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return false
	}
	for {
		if info, statError := os.Stat(absolute); statError == nil && info.IsDir() {
			break
		}
		parent := filepath.Dir(absolute)
		if parent == absolute {
			return false
		}
		absolute = parent
	}
	_, err = gitOutput(ctx, absolute, "rev-parse", "--show-toplevel")
	return err == nil
}

// Directory returns the canonical configuration directory.
func (s *Store) Directory() string { return s.directory }

func (s *Store) path(kind, identifier string) (string, error) {
	if !identifierPattern.MatchString(identifier) {
		return "", fmt.Errorf("%w: malformed identifier", ErrNotFound)
	}
	return filepath.Join(s.directory, kind, identifier+".json"), nil
}

func writePrivateJSON(path string, value any) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(encoded, '\n'), 0o600)
}

func readJSON(path string, value any) error {
	contents, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	return decoder.Decode(value)
}

// SaveProfile writes a profile.
func (s *Store) SaveProfile(profile *Profile) error {
	path, err := s.path("profiles", profile.ProfileID)
	if err != nil {
		return err
	}
	return writePrivateJSON(path, profile)
}

// LoadProfile reads a profile.
func (s *Store) LoadProfile(profileID string) (*Profile, error) {
	path, err := s.path("profiles", profileID)
	if err != nil {
		return nil, err
	}
	profile := &Profile{}
	if err := readJSON(path, profile); err != nil {
		return nil, err
	}
	return profile, nil
}

// ListProfiles returns every profile.
func (s *Store) ListProfiles() ([]*Profile, error) {
	var profiles []*Profile
	for _, identifier := range s.list("profiles") {
		profile, err := s.LoadProfile(identifier)
		if err != nil {
			return nil, err
		}
		profiles = append(profiles, profile)
	}
	return profiles, nil
}

func (s *Store) list(kind string) []string {
	entries, _ := os.ReadDir(filepath.Join(s.directory, kind))
	var identifiers []string
	for _, entry := range entries {
		if name := entry.Name(); strings.HasSuffix(name, ".json") && identifierPattern.MatchString(strings.TrimSuffix(name, ".json")) {
			identifiers = append(identifiers, strings.TrimSuffix(name, ".json"))
		}
	}
	sort.Strings(identifiers)
	return identifiers
}

// LoadBinding reads a binding and rejects a copied or tampered file.
func (s *Store) LoadBinding(bindingID string) (*Binding, error) {
	path, err := s.path("bindings", bindingID)
	if err != nil {
		return nil, err
	}
	loaded := &Binding{}
	if err := readJSON(path, loaded); err != nil {
		return nil, err
	}
	if loaded.BindingID != bindingID || loaded.StoredAt != path {
		return nil, fmt.Errorf("%w: this binding file was copied from another location; create a new binding on this device", ErrCheckoutMismatch)
	}
	return loaded, nil
}

// ListBindings returns every valid binding.
func (s *Store) ListBindings() ([]*Binding, error) {
	var bindings []*Binding
	for _, identifier := range s.list("bindings") {
		loaded, err := s.LoadBinding(identifier)
		if err != nil {
			continue
		}
		bindings = append(bindings, loaded)
	}
	return bindings, nil
}

// DeleteBinding removes a binding file. The profile and credential remain.
func (s *Store) DeleteBinding(bindingID string) error {
	path, err := s.path("bindings", bindingID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); errors.Is(err, os.ErrNotExist) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	return nil
}

// CheckoutIdentity is what git reports about a working directory.
type CheckoutIdentity struct {
	CanonicalPath      string
	GitCommonDirectory string
	IsLinkedWorktree   bool
	RemoteIdentity     string
	RootCommit         string
}

func gitOutput(ctx context.Context, directory string, arguments ...string) (string, error) {
	command := exec.CommandContext(ctx, "git", append([]string{"-C", directory, "-c", "core.fsmonitor=false"}, arguments...)...)
	// Ignore inherited GIT_DIR / GIT_WORK_TREE: only the directory decides.
	command.Env = filteredGitEnvironment()
	var standardOutput bytes.Buffer
	command.Stdout = &standardOutput
	if err := command.Run(); err != nil {
		return "", err
	}
	return strings.TrimSpace(standardOutput.String()), nil
}

// FilteredGitEnvironment returns the environment without the variables that
// would let a launcher redirect git to another repository.
func FilteredGitEnvironment() []string { return filteredGitEnvironment() }

func filteredGitEnvironment() []string {
	var environment []string
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "GIT_DIR=") || strings.HasPrefix(entry, "GIT_WORK_TREE=") ||
			strings.HasPrefix(entry, "GIT_COMMON_DIR=") || strings.HasPrefix(entry, "GIT_CEILING_DIRECTORIES=") {
			continue
		}
		environment = append(environment, entry)
	}
	return environment
}

// InspectCheckout resolves symlinks and reads the git identity of the
// checkout that contains the working directory.
func InspectCheckout(ctx context.Context, workingDirectory string) (*CheckoutIdentity, error) {
	resolvedWorkingDirectory, err := filepath.EvalSymlinks(workingDirectory)
	if err != nil {
		return nil, fmt.Errorf("%w: the working directory cannot be resolved", ErrCheckoutMismatch)
	}
	topLevel, err := gitOutput(ctx, resolvedWorkingDirectory, "rev-parse", "--show-toplevel")
	if err != nil || topLevel == "" {
		return nil, fmt.Errorf("%w: the working directory is not inside a git checkout", ErrCheckoutMismatch)
	}
	canonicalPath, err := filepath.EvalSymlinks(topLevel)
	if err != nil {
		return nil, fmt.Errorf("%w: the checkout path cannot be resolved", ErrCheckoutMismatch)
	}
	// The directory must really be inside the work tree git reports. A
	// repository-local core.worktree setting can point anywhere.
	if resolvedWorkingDirectory != canonicalPath && !isWithin(resolvedWorkingDirectory, canonicalPath) {
		return nil, fmt.Errorf("%w: this directory's git configuration points at a different work tree", ErrCheckoutMismatch)
	}
	resolveGitPath := func(flag string) (string, error) {
		raw, err := gitOutput(ctx, canonicalPath, "rev-parse", flag)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(raw) {
			raw = filepath.Join(canonicalPath, raw)
		}
		return filepath.EvalSymlinks(raw)
	}
	commonDirectory, err := resolveGitPath("--git-common-dir")
	if err != nil {
		return nil, fmt.Errorf("%w: git metadata cannot be read", ErrCheckoutMismatch)
	}
	gitDirectory, err := resolveGitPath("--git-dir")
	if err != nil {
		return nil, fmt.Errorf("%w: git metadata cannot be read", ErrCheckoutMismatch)
	}
	identity := &CheckoutIdentity{CanonicalPath: canonicalPath, GitCommonDirectory: commonDirectory,
		IsLinkedWorktree: gitDirectory != commonDirectory}
	if remoteURL, err := gitOutput(ctx, canonicalPath, "config", "--get", "remote.origin.url"); err == nil {
		identity.RemoteIdentity = NormaliseRemote(remoteURL)
	}
	if roots, err := gitOutput(ctx, canonicalPath, "rev-list", "--max-parents=0", "HEAD"); err == nil && roots != "" {
		rootCommits := strings.Fields(roots)
		sort.Strings(rootCommits)
		identity.RootCommit = rootCommits[0]
	}
	return identity, nil
}

// NormaliseRemote reduces a remote URL to host/path without scheme,
// credentials, port or a trailing .git, so tokens embedded in a URL are
// never stored.
func NormaliseRemote(remoteURL string) string {
	remoteURL = strings.TrimSpace(remoteURL)
	if remoteURL == "" {
		return ""
	}
	if parsed, err := url.Parse(remoteURL); err == nil && parsed.Scheme != "" && parsed.Host != "" {
		return strings.ToLower(parsed.Hostname()) + "/" + strings.TrimSuffix(strings.Trim(parsed.Path, "/"), ".git")
	}
	// scp-like syntax: user@host:path
	if at := strings.LastIndex(remoteURL, "@"); at >= 0 && strings.Contains(remoteURL[at:], ":") {
		remoteURL = remoteURL[at+1:]
	}
	if colon := strings.Index(remoteURL, ":"); colon > 0 && !strings.HasPrefix(remoteURL, "/") {
		return strings.ToLower(remoteURL[:colon]) + "/" + strings.TrimSuffix(strings.Trim(remoteURL[colon+1:], "/"), ".git")
	}
	// A local path remote.
	return "local/" + strings.TrimSuffix(strings.Trim(filepath.ToSlash(remoteURL), "/"), ".git")
}

// BindOptions controls explicit approvals at bind time.
type BindOptions struct {
	// AllowLinkedWorktree approves binding a linked git worktree.
	AllowLinkedWorktree bool
}

// Bind creates a binding between the checkout containing path and a profile.
// It never binds automatically from a remote URL or a name.
func (s *Store) Bind(ctx context.Context, path string, profile *Profile, options BindOptions) (*Binding, error) {
	identity, err := InspectCheckout(ctx, path)
	if err != nil {
		return nil, err
	}
	if identity.RootCommit == "" {
		return nil, fmt.Errorf("%w: this repository has no commits yet, so it has no identity to pin; commit first", ErrCheckoutMismatch)
	}
	if identity.IsLinkedWorktree && !options.AllowLinkedWorktree {
		return nil, fmt.Errorf("%w: this is a linked git worktree; approve it explicitly to bind it", ErrCheckoutMismatch)
	}
	if isWithin(s.directory, identity.CanonicalPath) {
		return nil, errors.New("the configuration directory must not be inside the checkout")
	}
	existing, err := s.ListBindings()
	if err != nil {
		return nil, err
	}
	for _, other := range existing {
		switch {
		case other.CanonicalPath == identity.CanonicalPath:
			return nil, fmt.Errorf("%w: this checkout is already bound (binding %s); remove that binding first to switch project", ErrCheckoutMismatch, other.BindingID)
		case isWithin(other.CanonicalPath, identity.CanonicalPath) || isWithin(identity.CanonicalPath, other.CanonicalPath):
			return nil, fmt.Errorf("%w: conflicts with a binding of a nested or enclosing checkout (binding %s)", ErrCheckoutMismatch, other.BindingID)
		}
	}
	created := &Binding{
		BindingID: NewIdentifier(), ProfileID: profile.ProfileID,
		CanonicalPath: identity.CanonicalPath, GitCommonDirectory: identity.GitCommonDirectory,
		IsLinkedWorktree: identity.IsLinkedWorktree, RemoteIdentity: identity.RemoteIdentity, RootCommit: identity.RootCommit,
		DeploymentID: profile.DeploymentID, WorkspaceID: profile.WorkspaceID, WorkspacePolicy: profile.WorkspacePolicy,
		ProjectID: profile.ProjectID, CredentialProvider: profile.CredentialProvider, CredentialHandle: profile.CredentialHandle,
		LocalOnly: profile.LocalOnly, CreatedAt: time.Now().UTC(),
	}
	storedAt, err := s.path("bindings", created.BindingID)
	if err != nil {
		return nil, err
	}
	created.StoredAt = storedAt
	if err := writePrivateJSON(storedAt, created); err != nil {
		return nil, err
	}
	return created, nil
}

// isWithin reports whether child is strictly inside parent.
func isWithin(child, parent string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && relative != "." && !strings.HasPrefix(relative, "..") && !filepath.IsAbs(relative)
}

// ValidateCheckout checks that the working directory is inside exactly the
// bound checkout and that its git identity is unchanged. It runs before the
// server starts and again before every tool call.
func (b *Binding) ValidateCheckout(ctx context.Context, workingDirectory string) error {
	identity, err := InspectCheckout(ctx, workingDirectory)
	if err != nil {
		return err
	}
	switch {
	case identity.CanonicalPath != b.CanonicalPath:
		return fmt.Errorf("%w: this directory belongs to a different checkout than the one that was bound", ErrCheckoutMismatch)
	case identity.GitCommonDirectory != b.GitCommonDirectory || identity.IsLinkedWorktree != b.IsLinkedWorktree:
		return fmt.Errorf("%w: the git metadata of this checkout changed since it was bound", ErrCheckoutMismatch)
	case identity.RemoteIdentity != b.RemoteIdentity:
		return fmt.Errorf("%w: the origin remote changed since this checkout was bound", ErrCheckoutMismatch)
	case identity.RootCommit != b.RootCommit:
		return fmt.Errorf("%w: this is a different repository than the one that was bound", ErrCheckoutMismatch)
	}
	return nil
}

// DeleteProfile removes a profile file.
func (s *Store) DeleteProfile(profileID string) error {
	path, err := s.path("profiles", profileID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); errors.Is(err, os.ErrNotExist) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	return nil
}
