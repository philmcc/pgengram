// Package agentstore is the private local record of which coding agents
// pgengram is installed for on this computer, and of the owner's capture
// settings: pause, excluded folders and extraction limits. It holds no
// secret: credentials stay in the credential store and are referenced by
// handle. Opening it never runs git, so the hook command stays fast.
package agentstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ErrNotInstalled reports that pgengram is not installed for an agent kind.
var ErrNotInstalled = errors.New("pgengram is not installed for this agent")

var agentKindPattern = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

// Profile is the non-secret record of one installed agent credential.
type Profile struct {
	AgentKind          string    `json:"agent_kind"`
	DeploymentID       string    `json:"deployment_id"`
	WorkspaceID        string    `json:"workspace_id"`
	WorkspacePolicy    string    `json:"workspace_policy"`
	DeviceID           string    `json:"device_id"`
	DeviceAlias        string    `json:"device_alias"`
	PrincipalAlias     string    `json:"principal_alias"`
	CredentialProvider string    `json:"credential_provider"`
	CredentialHandle   string    `json:"credential_handle"`
	LocalOnly          bool      `json:"local_only"`
	ExecutablePath     string    `json:"executable_path"`
	InstalledAt        time.Time `json:"installed_at"`
}

// Settings are the owner's capture choices for this computer.
type Settings struct {
	Paused                   bool     `json:"paused"`
	ExcludedPathPrefixes     []string `json:"excluded_path_prefixes"`
	ExcludedRemoteHosts      []string `json:"excluded_remote_hosts"`
	ExtractionDisabled       bool     `json:"extraction_disabled"`
	ExtractionSessionsPerDay int      `json:"extraction_sessions_per_day"`
	ExtractionInputLimit     int      `json:"extraction_input_limit"`
	// ExtractionCommands overrides, per agent kind, the command (program
	// then arguments) that reads a prompt on standard input without tools.
	ExtractionCommands map[string][]string `json:"extraction_commands,omitempty"`
}

// Defaults from the design.
const (
	DefaultExtractionSessionsPerDay = 10
	DefaultExtractionInputLimit     = 60000
)

// Store is the private configuration directory.
type Store struct {
	directory string
}

// Open opens (creating if needed) the store under the pgengram configuration
// directory. The directory must be private.
func Open(configurationDirectory string) (*Store, error) {
	if !filepath.IsAbs(configurationDirectory) {
		return nil, errors.New("the configuration directory must be an absolute path")
	}
	for _, sub := range []string{"", "agents", "capture"} {
		if err := os.MkdirAll(filepath.Join(configurationDirectory, sub), 0o700); err != nil {
			return nil, fmt.Errorf("create configuration directory: %w", err)
		}
	}
	info, err := os.Stat(configurationDirectory)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("the configuration directory must be private (mode 0700)")
	}
	return &Store{directory: configurationDirectory}, nil
}

// Directory returns the configuration directory.
func (s *Store) Directory() string { return s.directory }

// SpoolDirectory is where queued events wait to be sent.
func (s *Store) SpoolDirectory() string { return filepath.Join(s.directory, "capture", "spool") }

// ProjectKeyCachePath is the cache of checkout keys.
func (s *Store) ProjectKeyCachePath() string {
	return filepath.Join(s.directory, "capture", "project-keys.json")
}

// SenderStatePath holds the sender's back-off and enrolment cache.
func (s *Store) SenderStatePath() string {
	return filepath.Join(s.directory, "capture", "sender-state.json")
}

// ExtractionStatePath holds the extraction daily counter.
func (s *Store) ExtractionStatePath() string {
	return filepath.Join(s.directory, "capture", "extraction-state.json")
}

func (s *Store) profilePath(agentKind string) (string, error) {
	if !agentKindPattern.MatchString(agentKind) {
		return "", fmt.Errorf("agent kind %q must be lower-case letters, digits and hyphens", agentKind)
	}
	return filepath.Join(s.directory, "agents", agentKind+".json"), nil
}

// WritePrivateJSON writes value to path atomically with mode 0600.
func WritePrivateJSON(path string, value any) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	temporaryName := temporary.Name()
	_, writeError := temporary.Write(append(encoded, '\n'))
	closeError := temporary.Close()
	if writeError != nil || closeError != nil {
		_ = os.Remove(temporaryName)
		return errors.Join(writeError, closeError)
	}
	if err := os.Chmod(temporaryName, 0o600); err != nil {
		_ = os.Remove(temporaryName)
		return err
	}
	if err := os.Rename(temporaryName, path); err != nil {
		_ = os.Remove(temporaryName)
		return err
	}
	return nil
}

// ReadJSON decodes path into value. A missing file is fs.ErrNotExist.
func ReadJSON(path string, value any) error {
	contents, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(contents, value)
}

// SaveProfile stores the profile for its agent kind, replacing any earlier one.
func (s *Store) SaveProfile(profile *Profile) error {
	path, err := s.profilePath(profile.AgentKind)
	if err != nil {
		return err
	}
	return WritePrivateJSON(path, profile)
}

// LoadProfile returns the profile of an installed agent, or ErrNotInstalled.
func (s *Store) LoadProfile(agentKind string) (*Profile, error) {
	path, err := s.profilePath(agentKind)
	if err != nil {
		return nil, err
	}
	profile := &Profile{}
	if err := ReadJSON(path, profile); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotInstalled, agentKind)
		}
		return nil, fmt.Errorf("read agent profile: %w", err)
	}
	if profile.AgentKind != agentKind {
		return nil, fmt.Errorf("agent profile %s names a different agent", agentKind)
	}
	return profile, nil
}

// ListProfiles returns every installed agent profile, sorted by agent kind.
func (s *Store) ListProfiles() ([]*Profile, error) {
	entries, err := os.ReadDir(filepath.Join(s.directory, "agents"))
	if err != nil {
		return nil, err
	}
	var profiles []*Profile
	for _, entry := range entries {
		agentKind, isProfile := strings.CutSuffix(entry.Name(), ".json")
		if !isProfile || !agentKindPattern.MatchString(agentKind) {
			continue
		}
		profile, err := s.LoadProfile(agentKind)
		if err != nil {
			continue
		}
		profiles = append(profiles, profile)
	}
	sort.Slice(profiles, func(i, j int) bool { return profiles[i].AgentKind < profiles[j].AgentKind })
	return profiles, nil
}

// DeleteProfile removes an installed agent's profile.
func (s *Store) DeleteProfile(agentKind string) error {
	path, err := s.profilePath(agentKind)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *Store) settingsPath() string { return filepath.Join(s.directory, "capture", "settings.json") }

// LoadSettings returns the capture settings, with defaults when none are saved.
func (s *Store) LoadSettings() (*Settings, error) {
	settings := &Settings{}
	if err := ReadJSON(s.settingsPath(), settings); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read capture settings: %w", err)
	}
	if settings.ExtractionSessionsPerDay <= 0 {
		settings.ExtractionSessionsPerDay = DefaultExtractionSessionsPerDay
	}
	if settings.ExtractionInputLimit <= 0 {
		settings.ExtractionInputLimit = DefaultExtractionInputLimit
	}
	return settings, nil
}

// SaveSettings stores the capture settings.
func (s *Store) SaveSettings(settings *Settings) error {
	return WritePrivateJSON(s.settingsPath(), settings)
}

// IsPathExcluded reports whether a canonical directory lies under an
// excluded path prefix.
func (settings *Settings) IsPathExcluded(canonicalDirectory string) bool {
	for _, prefix := range settings.ExcludedPathPrefixes {
		if prefix == "" {
			continue
		}
		// A prefix saved with a trailing separator still names the folder itself.
		prefixWithoutTrailingSeparator := strings.TrimSuffix(prefix, string(filepath.Separator))
		if canonicalDirectory == prefix || canonicalDirectory == prefixWithoutTrailingSeparator ||
			strings.HasPrefix(canonicalDirectory, prefixWithoutTrailingSeparator+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// IsRepositoryExcluded reports whether the repository at repositoryRoot has a
// remote on an excluded host. It reads the git configuration file directly
// and never runs git.
func (settings *Settings) IsRepositoryExcluded(repositoryRoot string) bool {
	if len(settings.ExcludedRemoteHosts) == 0 || repositoryRoot == "" {
		return false
	}
	configuration := readGitConfiguration(repositoryRoot)
	if configuration == "" {
		return false
	}
	for _, line := range strings.Split(configuration, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "url") {
			continue
		}
		_, remoteURL, found := strings.Cut(trimmed, "=")
		if !found {
			continue
		}
		remoteHost := hostOfRemote(strings.TrimSpace(remoteURL))
		for _, excludedHost := range settings.ExcludedRemoteHosts {
			excludedHost = strings.ToLower(strings.TrimSpace(excludedHost))
			if excludedHost != "" && (remoteHost == excludedHost || strings.HasSuffix(remoteHost, "."+excludedHost)) {
				return true
			}
		}
	}
	return false
}

// hostOfRemote extracts the lower-case host of an https, ssh or scp-style
// git remote address.
func hostOfRemote(remoteURL string) string {
	remainder := remoteURL
	if _, afterScheme, hasScheme := strings.Cut(remainder, "://"); hasScheme {
		remainder = afterScheme
		if slash := strings.IndexByte(remainder, '/'); slash >= 0 {
			remainder = remainder[:slash]
		}
	} else if colon := strings.IndexByte(remainder, ':'); colon >= 0 {
		remainder = remainder[:colon]
	} else {
		return ""
	}
	if at := strings.LastIndexByte(remainder, '@'); at >= 0 {
		remainder = remainder[at+1:]
	}
	if colon := strings.IndexByte(remainder, ':'); colon >= 0 {
		remainder = remainder[:colon]
	}
	return strings.ToLower(remainder)
}

// readGitConfiguration returns the text of the repository's git config,
// following a linked worktree's pointer to the common directory.
func readGitConfiguration(repositoryRoot string) string {
	gitPath := filepath.Join(repositoryRoot, ".git")
	info, err := os.Lstat(gitPath)
	if err != nil {
		return ""
	}
	gitDirectory := gitPath
	if !info.IsDir() {
		pointer, err := os.ReadFile(gitPath)
		if err != nil {
			return ""
		}
		target, found := strings.CutPrefix(strings.TrimSpace(string(pointer)), "gitdir:")
		if !found {
			return ""
		}
		gitDirectory = strings.TrimSpace(target)
		if !filepath.IsAbs(gitDirectory) {
			gitDirectory = filepath.Join(repositoryRoot, gitDirectory)
		}
		if common, err := os.ReadFile(filepath.Join(gitDirectory, "commondir")); err == nil {
			commonDirectory := strings.TrimSpace(string(common))
			if !filepath.IsAbs(commonDirectory) {
				commonDirectory = filepath.Join(gitDirectory, commonDirectory)
			}
			gitDirectory = commonDirectory
		}
	}
	contents, err := os.ReadFile(filepath.Join(gitDirectory, "config"))
	if err != nil || len(contents) > 1<<20 {
		return ""
	}
	return string(contents)
}
