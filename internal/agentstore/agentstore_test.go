package agentstore

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// openTestStore opens a store in a fresh private temporary directory.
func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "pgengram"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return store
}

func exampleProfile(agentKind string) *Profile {
	return &Profile{
		AgentKind:          agentKind,
		DeploymentID:       "11111111-1111-1111-1111-111111111111",
		WorkspaceID:        "22222222-2222-2222-2222-222222222222",
		WorkspacePolicy:    "private",
		DeviceID:           "33333333-3333-3333-3333-333333333333",
		DeviceAlias:        "test-laptop",
		PrincipalAlias:     "tester",
		CredentialProvider: "keychain",
		CredentialHandle:   "pgengram/" + agentKind,
		LocalOnly:          true,
		ExecutablePath:     "/usr/local/bin/pgengram",
		InstalledAt:        time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC),
	}
}

func requireFileMode(t *testing.T, path string, expectedMode os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if actualMode := info.Mode().Perm(); actualMode != expectedMode {
		t.Errorf("%s has mode %04o, want %04o", path, actualMode, expectedMode)
	}
}

func TestSaveProfileThenLoadProfileReturnsTheSameProfile(t *testing.T) {
	store := openTestStore(t)
	savedProfile := exampleProfile("claude-code")
	if err := store.SaveProfile(savedProfile); err != nil {
		t.Fatalf("SaveProfile: %v", err)
	}
	loadedProfile, err := store.LoadProfile("claude-code")
	if err != nil {
		t.Fatalf("LoadProfile: %v", err)
	}
	if !reflect.DeepEqual(savedProfile, loadedProfile) {
		t.Errorf("loaded profile differs:\n got %+v\nwant %+v", loadedProfile, savedProfile)
	}
}

func TestSaveProfileWritesFileMode0600InsideDirectoriesMode0700(t *testing.T) {
	store := openTestStore(t)
	if err := store.SaveProfile(exampleProfile("codex")); err != nil {
		t.Fatalf("SaveProfile: %v", err)
	}
	if err := store.SaveSettings(&Settings{Paused: true}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	requireFileMode(t, store.Directory(), 0o700)
	requireFileMode(t, filepath.Join(store.Directory(), "agents"), 0o700)
	requireFileMode(t, filepath.Join(store.Directory(), "capture"), 0o700)
	requireFileMode(t, filepath.Join(store.Directory(), "agents", "codex.json"), 0o600)
	requireFileMode(t, filepath.Join(store.Directory(), "capture", "settings.json"), 0o600)
}

func TestSaveProfileReplacingAnExistingProfileKeepsMode0600AndLeavesNoTemporaryFile(t *testing.T) {
	store := openTestStore(t)
	firstProfile := exampleProfile("codex")
	if err := store.SaveProfile(firstProfile); err != nil {
		t.Fatalf("SaveProfile: %v", err)
	}
	secondProfile := exampleProfile("codex")
	secondProfile.DeviceAlias = "replacement"
	if err := store.SaveProfile(secondProfile); err != nil {
		t.Fatalf("SaveProfile again: %v", err)
	}
	loadedProfile, err := store.LoadProfile("codex")
	if err != nil || loadedProfile.DeviceAlias != "replacement" {
		t.Fatalf("LoadProfile = %+v, %v; want the replacement", loadedProfile, err)
	}
	requireFileMode(t, filepath.Join(store.Directory(), "agents", "codex.json"), 0o600)
	entries, err := os.ReadDir(filepath.Join(store.Directory(), "agents"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("agents directory holds %d entries, want only codex.json", len(entries))
	}
}

func TestLoadProfileOfAnAgentThatWasNeverInstalledReturnsErrNotInstalled(t *testing.T) {
	store := openTestStore(t)
	profile, err := store.LoadProfile("claude-code")
	if !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("LoadProfile error = %v, want ErrNotInstalled", err)
	}
	if profile != nil {
		t.Errorf("LoadProfile returned a profile %+v with ErrNotInstalled", profile)
	}
}

func TestLoadProfileAfterDeleteProfileReturnsErrNotInstalledAndDeletingTwiceIsNotAnError(t *testing.T) {
	store := openTestStore(t)
	if err := store.SaveProfile(exampleProfile("codex")); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteProfile("codex"); err != nil {
		t.Fatalf("DeleteProfile: %v", err)
	}
	if err := store.DeleteProfile("codex"); err != nil {
		t.Fatalf("second DeleteProfile: %v", err)
	}
	if _, err := store.LoadProfile("codex"); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("LoadProfile after delete = %v, want ErrNotInstalled", err)
	}
}

func TestProfileOperationsRefuseAnInvalidAgentKindAndWriteNothingOutsideTheAgentsDirectory(t *testing.T) {
	invalidAgentKinds := []string{"../x", "Claude-Code", "CODEX", "", "a/b", "claude code", "x.json", "..",
		"abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwxyz"}
	for _, invalidAgentKind := range invalidAgentKinds {
		t.Run(invalidAgentKind, func(t *testing.T) {
			store := openTestStore(t)
			profile := exampleProfile(invalidAgentKind)
			if err := store.SaveProfile(profile); err == nil {
				t.Errorf("SaveProfile(%q) succeeded, want an error", invalidAgentKind)
			}
			if _, err := store.LoadProfile(invalidAgentKind); err == nil {
				t.Errorf("LoadProfile(%q) succeeded, want an error", invalidAgentKind)
			} else if errors.Is(err, ErrNotInstalled) {
				t.Errorf("LoadProfile(%q) = ErrNotInstalled, want a refusal of the name", invalidAgentKind)
			}
			if err := store.DeleteProfile(invalidAgentKind); err == nil {
				t.Errorf("DeleteProfile(%q) succeeded, want an error", invalidAgentKind)
			}
			// Nothing may have been written anywhere in the store.
			writtenFiles := 0
			_ = filepath.WalkDir(store.Directory(), func(_ string, entry os.DirEntry, _ error) error {
				if entry != nil && !entry.IsDir() {
					writtenFiles++
				}
				return nil
			})
			if writtenFiles != 0 {
				t.Errorf("%d files were written for invalid agent kind %q", writtenFiles, invalidAgentKind)
			}
			if _, err := os.Stat(filepath.Join(store.Directory(), "x.json")); err == nil {
				t.Errorf("a profile escaped the agents directory")
			}
		})
	}
}

func TestListProfilesReturnsProfilesSortedByAgentKindAndIgnoresJunkFiles(t *testing.T) {
	store := openTestStore(t)
	for _, agentKind := range []string{"opencode", "claude-code", "codex"} {
		if err := store.SaveProfile(exampleProfile(agentKind)); err != nil {
			t.Fatal(err)
		}
	}
	agentsDirectory := filepath.Join(store.Directory(), "agents")
	junkFiles := map[string]string{
		"notes.txt":         "not a profile",
		"broken.json":       "{this is not json",
		".tmp-123456":       `{"agent_kind":"antigravity"}`,
		"UPPER.json":        `{"agent_kind":"UPPER"}`,
		"renamed.json":      `{"agent_kind":"codex"}`, // names a different agent than its file
		"antigravity.json~": `{"agent_kind":"antigravity"}`,
		"empty.json":        "",
	}
	for name, contents := range junkFiles {
		if err := os.WriteFile(filepath.Join(agentsDirectory, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(agentsDirectory, "directory.json"), 0o700); err != nil {
		t.Fatal(err)
	}

	profiles, err := store.ListProfiles()
	if err != nil {
		t.Fatalf("ListProfiles: %v", err)
	}
	var listedAgentKinds []string
	for _, profile := range profiles {
		listedAgentKinds = append(listedAgentKinds, profile.AgentKind)
	}
	expectedAgentKinds := []string{"claude-code", "codex", "opencode"}
	if !reflect.DeepEqual(listedAgentKinds, expectedAgentKinds) {
		t.Errorf("ListProfiles = %v, want %v", listedAgentKinds, expectedAgentKinds)
	}
}

func TestListProfilesOfAnEmptyStoreReturnsNoProfilesAndNoError(t *testing.T) {
	profiles, err := openTestStore(t).ListProfiles()
	if err != nil || len(profiles) != 0 {
		t.Errorf("ListProfiles = %v, %v; want none", profiles, err)
	}
}

func TestOpenRefusesARelativeConfigurationDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, relativePath := range []string{"relative/pgengram", ".", ""} {
		if store, err := Open(relativePath); err == nil {
			t.Errorf("Open(%q) = %v, want an error", relativePath, store)
		}
	}
	if _, err := os.Stat("relative"); err == nil {
		t.Errorf("Open created the relative directory it refused")
	}
}

func TestOpenRefusesAGroupOrWorldReadableConfigurationDirectory(t *testing.T) {
	for _, mode := range []os.FileMode{0o755, 0o750, 0o705, 0o770, 0o701} {
		directory := filepath.Join(t.TempDir(), "shared")
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(directory, mode); err != nil {
			t.Fatal(err)
		}
		if store, err := Open(directory); err == nil {
			t.Errorf("Open of a directory with mode %04o = %v, want an error", mode, store)
		}
	}
}

func TestOpenCreatesAPrivateDirectoryAndCanBeReopened(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "nested", "pgengram")
	if _, err := Open(directory); err != nil {
		t.Fatalf("Open: %v", err)
	}
	store, err := Open(directory)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if store.Directory() != directory {
		t.Errorf("Directory() = %q, want %q", store.Directory(), directory)
	}
	requireFileMode(t, directory, 0o700)
	for _, path := range []string{store.SpoolDirectory(), store.ProjectKeyCachePath(), store.SenderStatePath(), store.ExtractionStatePath()} {
		if relative, err := filepath.Rel(filepath.Join(directory, "capture"), path); err != nil || relative == "." || relative[0] == '.' {
			t.Errorf("%q is not inside the private capture directory", path)
		}
	}
}

func TestLoadSettingsWithoutASavedFileReturnsTheDesignDefaults(t *testing.T) {
	settings, err := openTestStore(t).LoadSettings()
	if err != nil {
		t.Fatalf("LoadSettings: %v", err)
	}
	if settings.ExtractionSessionsPerDay != 10 {
		t.Errorf("ExtractionSessionsPerDay = %d, want 10", settings.ExtractionSessionsPerDay)
	}
	if settings.ExtractionInputLimit != 60000 {
		t.Errorf("ExtractionInputLimit = %d, want 60000", settings.ExtractionInputLimit)
	}
	if settings.Paused || settings.ExtractionDisabled || len(settings.ExcludedPathPrefixes) != 0 || len(settings.ExcludedRemoteHosts) != 0 {
		t.Errorf("default settings exclude or pause something: %+v", settings)
	}
}

func TestSaveSettingsThenLoadSettingsReturnsTheSameSettings(t *testing.T) {
	store := openTestStore(t)
	savedSettings := &Settings{
		Paused:                   true,
		ExcludedPathPrefixes:     []string{"/a/work", "/b/private"},
		ExcludedRemoteHosts:      []string{"git.example.invalid"},
		ExtractionDisabled:       true,
		ExtractionSessionsPerDay: 3,
		ExtractionInputLimit:     1234,
	}
	if err := store.SaveSettings(savedSettings); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	loadedSettings, err := store.LoadSettings()
	if err != nil {
		t.Fatalf("LoadSettings: %v", err)
	}
	if !reflect.DeepEqual(savedSettings, loadedSettings) {
		t.Errorf("loaded settings differ:\n got %+v\nwant %+v", loadedSettings, savedSettings)
	}
}

func TestLoadSettingsWithZeroLimitsSavedAppliesTheDefaultsButKeepsOtherChoices(t *testing.T) {
	store := openTestStore(t)
	if err := store.SaveSettings(&Settings{Paused: true}); err != nil {
		t.Fatal(err)
	}
	settings, err := store.LoadSettings()
	if err != nil {
		t.Fatal(err)
	}
	if !settings.Paused || settings.ExtractionSessionsPerDay != DefaultExtractionSessionsPerDay || settings.ExtractionInputLimit != DefaultExtractionInputLimit {
		t.Errorf("settings = %+v, want paused with default limits", settings)
	}
}

func TestLoadSettingsOfACorruptFileReturnsAnErrorInsteadOfSilentlyUnpausing(t *testing.T) {
	store := openTestStore(t)
	if err := os.WriteFile(filepath.Join(store.Directory(), "capture", "settings.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if settings, err := store.LoadSettings(); err == nil {
		t.Errorf("LoadSettings of a corrupt file = %+v, want an error", settings)
	}
}

func TestIsPathExcludedMatchesThePrefixItselfAndChildrenButNotASiblingSharingThePrefixString(t *testing.T) {
	separator := string(filepath.Separator)
	testCases := []struct {
		name             string
		excludedPrefixes []string
		directory        string
		expectedExcluded bool
	}{
		{"the prefix itself", []string{"/a/work"}, "/a/work", true},
		{"a direct child", []string{"/a/work"}, "/a/work/project", true},
		{"a deep descendant", []string{"/a/work"}, "/a/work/project/internal/x", true},
		{"a sibling sharing the prefix string", []string{"/a/work"}, "/a/workshop", false},
		{"a child of that sibling", []string{"/a/work"}, "/a/workshop/project", false},
		{"the parent of the prefix", []string{"/a/work"}, "/a", false},
		{"an unrelated directory", []string{"/a/work"}, "/b/work", false},
		{"the prefix itself when the prefix was saved with a trailing separator", []string{"/a/work" + separator}, "/a/work", true},
		{"a child when the prefix was saved with a trailing separator", []string{"/a/work" + separator}, "/a/work/project", true},
		{"a sibling when the prefix was saved with a trailing separator", []string{"/a/work" + separator}, "/a/workshop", false},
		{"the second of several prefixes", []string{"/x", "/a/work"}, "/a/work/project", true},
		{"an empty prefix excludes nothing", []string{""}, "/a/work", false},
		{"no prefixes", nil, "/a/work", false},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			settings := &Settings{ExcludedPathPrefixes: testCase.excludedPrefixes}
			if actualExcluded := settings.IsPathExcluded(testCase.directory); actualExcluded != testCase.expectedExcluded {
				t.Errorf("IsPathExcluded(%q) with prefixes %q = %v, want %v",
					testCase.directory, testCase.excludedPrefixes, actualExcluded, testCase.expectedExcluded)
			}
		})
	}
}

// writeRepositoryWithConfiguration builds the on-disk layout of a git
// repository by hand (no git is run) with the given config text.
func writeRepositoryWithConfiguration(t *testing.T, gitConfiguration string) string {
	t.Helper()
	repositoryRoot := filepath.Join(t.TempDir(), "repository")
	if err := os.MkdirAll(filepath.Join(repositoryRoot, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repositoryRoot, ".git", "config"), []byte(gitConfiguration), 0o600); err != nil {
		t.Fatal(err)
	}
	return repositoryRoot
}

func gitConfigurationWithRemote(remoteURL string) string {
	return "[core]\n\trepositoryformatversion = 0\n\tbare = false\n" +
		"[remote \"origin\"]\n\turl = " + remoteURL + "\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n" +
		"[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n"
}

func TestIsRepositoryExcludedMatchesTheHostOfHTTPSAndSSHAndScpStyleRemotes(t *testing.T) {
	testCases := []struct {
		name             string
		remoteURL        string
		excludedHosts    []string
		expectedExcluded bool
	}{
		{"https remote", "https://git.example.invalid/org/repo.git", []string{"git.example.invalid"}, true},
		{"https remote with a user and port", "https://someone@git.example.invalid:8443/org/repo.git", []string{"git.example.invalid"}, true},
		{"ssh scheme remote", "ssh://git@git.example.invalid/org/repo.git", []string{"git.example.invalid"}, true},
		{"ssh scheme remote with a port", "ssh://git@git.example.invalid:2222/org/repo.git", []string{"git.example.invalid"}, true},
		{"scp-style remote", "git@git.example.invalid:org/repo.git", []string{"git.example.invalid"}, true},
		{"scp-style remote without a user", "git.example.invalid:org/repo.git", []string{"git.example.invalid"}, true},
		{"subdomain of an excluded host over https", "https://code.corp.example.invalid/org/repo.git", []string{"example.invalid"}, true},
		{"subdomain of an excluded host scp-style", "git@code.corp.example.invalid:org/repo.git", []string{"corp.example.invalid"}, true},
		{"host differing only in letter case", "https://Git.Example.Invalid/org/repo.git", []string{"GIT.example.invalid"}, true},
		{"excluded host listed second with surrounding spaces", "https://git.example.invalid/org/repo.git", []string{"other.invalid", " git.example.invalid "}, true},
		{"a different host over https", "https://github.invalid/org/repo.git", []string{"git.example.invalid"}, false},
		{"a different host scp-style", "git@github.invalid:org/repo.git", []string{"git.example.invalid"}, false},
		{"a host that only ends with the excluded text", "https://notexample.invalid/org/repo.git", []string{"example.invalid"}, false},
		{"the excluded host is a subdomain of the remote host", "https://example.invalid/org/repo.git", []string{"git.example.invalid"}, false},
		{"the excluded host appears only in the path", "https://github.invalid/git.example.invalid/repo.git", []string{"git.example.invalid"}, false},
		{"a local path remote", "/srv/git/git.example.invalid/repo.git", []string{"git.example.invalid"}, false},
		{"no hosts are excluded", "https://git.example.invalid/org/repo.git", nil, false},
		{"only an empty host is excluded", "https://git.example.invalid/org/repo.git", []string{""}, false},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			repositoryRoot := writeRepositoryWithConfiguration(t, gitConfigurationWithRemote(testCase.remoteURL))
			settings := &Settings{ExcludedRemoteHosts: testCase.excludedHosts}
			if actualExcluded := settings.IsRepositoryExcluded(repositoryRoot); actualExcluded != testCase.expectedExcluded {
				t.Errorf("IsRepositoryExcluded with remote %q and excluded hosts %q = %v, want %v",
					testCase.remoteURL, testCase.excludedHosts, actualExcluded, testCase.expectedExcluded)
			}
		})
	}
}

func TestIsRepositoryExcludedChecksEveryRemoteNotOnlyTheFirst(t *testing.T) {
	gitConfiguration := gitConfigurationWithRemote("https://github.invalid/org/repo.git") +
		"[remote \"internal\"]\n\turl = git@git.example.invalid:org/repo.git\n"
	repositoryRoot := writeRepositoryWithConfiguration(t, gitConfiguration)
	settings := &Settings{ExcludedRemoteHosts: []string{"git.example.invalid"}}
	if !settings.IsRepositoryExcluded(repositoryRoot) {
		t.Errorf("a repository with a second remote on an excluded host was not excluded")
	}
}

func TestIsRepositoryExcludedFollowsALinkedWorktreeToTheCommonDirectoryConfiguration(t *testing.T) {
	// The layout `git worktree add` creates: the main checkout holds the
	// config; the worktree's .git is a file pointing at
	// <main>/.git/worktrees/<name>, whose commondir file says "../..".
	mainRepositoryRoot := writeRepositoryWithConfiguration(t, gitConfigurationWithRemote("git@git.example.invalid:org/repo.git"))
	worktreeAdministrativeDirectory := filepath.Join(mainRepositoryRoot, ".git", "worktrees", "feature")
	if err := os.MkdirAll(worktreeAdministrativeDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreeAdministrativeDirectory, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	worktreeRoot := filepath.Join(t.TempDir(), "feature-worktree")
	if err := os.Mkdir(worktreeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreeRoot, ".git"), []byte("gitdir: "+worktreeAdministrativeDirectory+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if !(&Settings{ExcludedRemoteHosts: []string{"git.example.invalid"}}).IsRepositoryExcluded(worktreeRoot) {
		t.Errorf("a linked worktree of a repository on an excluded host was not excluded")
	}
	if (&Settings{ExcludedRemoteHosts: []string{"github.invalid"}}).IsRepositoryExcluded(worktreeRoot) {
		t.Errorf("a linked worktree was excluded for a host it has no remote on")
	}
}

func TestIsRepositoryExcludedFollowsARelativeGitdirPointer(t *testing.T) {
	// A submodule-style checkout: .git is a file with a relative gitdir and
	// there is no commondir.
	parentDirectory := t.TempDir()
	realGitDirectory := filepath.Join(parentDirectory, "modules", "library")
	if err := os.MkdirAll(realGitDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realGitDirectory, "config"), []byte(gitConfigurationWithRemote("https://git.example.invalid/org/library.git")), 0o600); err != nil {
		t.Fatal(err)
	}
	checkoutRoot := filepath.Join(parentDirectory, "checkout")
	if err := os.Mkdir(checkoutRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkoutRoot, ".git"), []byte("gitdir: ../modules/library\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !(&Settings{ExcludedRemoteHosts: []string{"git.example.invalid"}}).IsRepositoryExcluded(checkoutRoot) {
		t.Errorf("a checkout with a relative gitdir pointer on an excluded host was not excluded")
	}
}

func TestIsRepositoryExcludedIsFalseForARepositoryWithNoRemote(t *testing.T) {
	repositoryRoot := writeRepositoryWithConfiguration(t, "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")
	if (&Settings{ExcludedRemoteHosts: []string{"git.example.invalid"}}).IsRepositoryExcluded(repositoryRoot) {
		t.Errorf("a repository with no remote was excluded")
	}
}

func TestIsRepositoryExcludedIsFalseForAFolderThatIsNotARepository(t *testing.T) {
	settings := &Settings{ExcludedRemoteHosts: []string{"git.example.invalid"}}
	plainFolder := t.TempDir()
	if settings.IsRepositoryExcluded(plainFolder) {
		t.Errorf("a folder that is not a repository was excluded")
	}
	if settings.IsRepositoryExcluded("") {
		t.Errorf("an empty repository root was excluded")
	}
	if settings.IsRepositoryExcluded(filepath.Join(plainFolder, "does-not-exist")) {
		t.Errorf("a missing folder was excluded")
	}
	// A .git file that is not a gitdir pointer.
	if err := os.WriteFile(filepath.Join(plainFolder, ".git"), []byte("url = https://git.example.invalid/org/repo.git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if settings.IsRepositoryExcluded(plainFolder) {
		t.Errorf("a folder whose .git file is not a gitdir pointer was excluded")
	}
}
