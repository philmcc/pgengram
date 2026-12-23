package projectkey

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/philmcc/pgengram/internal/capture"
)

const testDeviceID = "device-one"

var externalKeyPattern = regexp.MustCompile(`^(git|gitlocal|dir):[0-9a-f]{64}$`)

func TestMain(m *testing.M) {
	// Neither the test's git commands nor the code under test may read the
	// developer's real git configuration.
	os.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE"} {
		os.Unsetenv(name)
	}
	os.Exit(m.Run())
}

func runGit(t testing.TB, directory string, arguments ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", directory, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "init.defaultBranch=main"}, arguments...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", arguments, err, output)
	}
	return strings.TrimSpace(string(output))
}

// canonicalTempDirectory returns a symlink-free temporary directory.
func canonicalTempDirectory(t testing.TB) string {
	t.Helper()
	canonical, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return canonical
}

// newRepositoryWithCommit creates <parent>/<name> with one empty commit and
// returns its path and the commit.
func newRepositoryWithCommit(t testing.TB, parent, name string) (string, string) {
	t.Helper()
	repository := filepath.Join(parent, name)
	if err := os.MkdirAll(repository, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repository, "init", "--quiet")
	runGit(t, repository, "commit", "--quiet", "--allow-empty", "-m", "first")
	return repository, runGit(t, repository, "rev-parse", "HEAD")
}

func cloneRepository(t testing.TB, source, parent, name string, extraArguments ...string) string {
	t.Helper()
	destination := filepath.Join(parent, name)
	arguments := append([]string{"clone", "--quiet"}, extraArguments...)
	runGit(t, parent, append(arguments, source, destination)...)
	return destination
}

func hashOf(fields ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(fields, "\n")))
	return hex.EncodeToString(sum[:])
}

func mustResolve(t testing.TB, workingDirectory, deviceID string) *Resolved {
	t.Helper()
	resolved, err := Resolve(context.Background(), workingDirectory, deviceID)
	if err != nil {
		t.Fatalf("Resolve(%q): %v", workingDirectory, err)
	}
	if !externalKeyPattern.MatchString(resolved.ExternalKey) {
		t.Fatalf("malformed external key %q", resolved.ExternalKey)
	}
	return resolved
}

func TestResolve_TwoClonesWithHTTPSAndSSHSpellingOfOneRemoteGiveTheSameGitKey(t *testing.T) {
	parent := canonicalTempDirectory(t)
	source, rootCommit := newRepositoryWithCommit(t, parent, "source")
	firstClone := cloneRepository(t, source, parent, "first-computer")
	secondClone := cloneRepository(t, source, parent, "second-computer")
	runGit(t, firstClone, "remote", "set-url", "origin", "https://github.com/example-owner/widget-factory.git")
	runGit(t, secondClone, "remote", "set-url", "origin", "git@github.com:example-owner/widget-factory.git")

	first := mustResolve(t, firstClone, "device-one")
	second := mustResolve(t, secondClone, "device-two")

	expectedKey := "git:" + hashOf("github.com/example-owner/widget-factory", rootCommit)
	if first.ExternalKey != expectedKey || second.ExternalKey != expectedKey {
		t.Fatalf("keys %q and %q, want both %q", first.ExternalKey, second.ExternalKey, expectedKey)
	}
	if first.Title != "first-computer" || first.RepositoryRoot != firstClone {
		t.Fatalf("title %q root %q", first.Title, first.RepositoryRoot)
	}
	if first.SourceCommit != rootCommit || first.SourceBranch == "" {
		t.Fatalf("commit %q branch %q", first.SourceCommit, first.SourceBranch)
	}
	for _, forbidden := range []string{"widget-factory", "github", "first-computer", parent} {
		if strings.Contains(first.ExternalKey, forbidden) {
			t.Fatalf("key %q leaks %q", first.ExternalKey, forbidden)
		}
	}
}

func TestResolve_ForkWithSameFirstCommitButDifferentRemoteGivesDifferentKey(t *testing.T) {
	parent := canonicalTempDirectory(t)
	source, _ := newRepositoryWithCommit(t, parent, "source")
	original := cloneRepository(t, source, parent, "original")
	fork := cloneRepository(t, source, parent, "fork")
	runGit(t, original, "remote", "set-url", "origin", "https://github.com/example-owner/widget-factory.git")
	runGit(t, fork, "remote", "set-url", "origin", "https://github.com/another-owner/widget-factory.git")

	if mustResolve(t, original, testDeviceID).ExternalKey == mustResolve(t, fork, testDeviceID).ExternalKey {
		t.Fatal("a fork must not share the original's key")
	}
}

func TestResolve_WithoutOriginUsesTheAlphabeticallyFirstRemote(t *testing.T) {
	parent := canonicalTempDirectory(t)
	repository, rootCommit := newRepositoryWithCommit(t, parent, "repository")
	runGit(t, repository, "remote", "add", "zebra", "https://example.com/zebra/project.git")
	runGit(t, repository, "remote", "add", "alpha", "ssh://git@example.com:2222/alpha/project.git")

	if got, want := mustResolve(t, repository, testDeviceID).ExternalKey, "git:"+hashOf("example.com/alpha/project", rootCommit); got != want {
		t.Fatalf("key %q, want %q", got, want)
	}
	runGit(t, repository, "remote", "add", "origin", "https://example.com/origin/project.git")
	if got, want := mustResolve(t, repository, testDeviceID).ExternalKey, "git:"+hashOf("example.com/origin/project", rootCommit); got != want {
		t.Fatalf("with origin: key %q, want %q", got, want)
	}
}

func TestResolve_SubdirectoryAndLinkedWorktreeGiveTheMainCheckoutKey(t *testing.T) {
	parent := canonicalTempDirectory(t)
	repository, _ := newRepositoryWithCommit(t, parent, "main-checkout")
	runGit(t, repository, "remote", "add", "origin", "https://example.com/owner/project.git")
	subdirectory := filepath.Join(repository, "deep", "nested")
	if err := os.MkdirAll(subdirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(parent, "linked-worktree")
	runGit(t, repository, "worktree", "add", "--quiet", "-b", "feature", worktree)

	main := mustResolve(t, repository, testDeviceID)
	fromSubdirectory := mustResolve(t, subdirectory, testDeviceID)
	fromWorktree := mustResolve(t, worktree, testDeviceID)

	if fromSubdirectory.ExternalKey != main.ExternalKey || fromSubdirectory.RepositoryRoot != repository || fromSubdirectory.Title != "main-checkout" {
		t.Fatalf("subdirectory resolved to %+v", fromSubdirectory)
	}
	if fromWorktree.ExternalKey != main.ExternalKey || fromWorktree.Title != "main-checkout" {
		t.Fatalf("worktree resolved to %+v, main %+v", fromWorktree, main)
	}
	if fromWorktree.RepositoryRoot != worktree || fromWorktree.SourceBranch != "feature" || fromWorktree.SourceCommit != main.SourceCommit {
		t.Fatalf("worktree resolved to %+v", fromWorktree)
	}
}

func TestResolve_RepositoryWithoutRemoteGivesGitLocalKeyThatDiffersPerDevice(t *testing.T) {
	parent := canonicalTempDirectory(t)
	repository, rootCommit := newRepositoryWithCommit(t, parent, "local-only")

	first := mustResolve(t, repository, "device-one")
	second := mustResolve(t, repository, "device-two")
	if first.ExternalKey != "gitlocal:"+hashOf("device-one", rootCommit) {
		t.Fatalf("key %q", first.ExternalKey)
	}
	if first.ExternalKey == second.ExternalKey {
		t.Fatal("gitlocal keys must differ per device")
	}
}

func TestResolve_RootCommitIsTheFirstCommitNotHead(t *testing.T) {
	parent := canonicalTempDirectory(t)
	repository, rootCommit := newRepositoryWithCommit(t, parent, "repository")
	runGit(t, repository, "commit", "--quiet", "--allow-empty", "-m", "second")
	headCommit := runGit(t, repository, "rev-parse", "HEAD")
	runGit(t, repository, "checkout", "--quiet", "--detach")

	resolved := mustResolve(t, repository, testDeviceID)
	if resolved.ExternalKey != "gitlocal:"+hashOf(testDeviceID, rootCommit) {
		t.Fatalf("key %q is not derived from the first commit", resolved.ExternalKey)
	}
	if resolved.SourceCommit != headCommit || resolved.SourceBranch != "" {
		t.Fatalf("detached head: commit %q branch %q", resolved.SourceCommit, resolved.SourceBranch)
	}
}

func TestResolve_NonRepositoryFolderGivesDirKeyThatDiffersPerPathAndDevice(t *testing.T) {
	parent := canonicalTempDirectory(t)
	firstFolder, secondFolder := filepath.Join(parent, "notes-folder"), filepath.Join(parent, "other-folder")
	for _, folder := range []string{firstFolder, secondFolder} {
		if err := os.Mkdir(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	first := mustResolve(t, firstFolder, testDeviceID)
	second := mustResolve(t, secondFolder, testDeviceID)

	if first.ExternalKey != "dir:"+hashOf(testDeviceID, firstFolder) {
		t.Fatalf("key %q", first.ExternalKey)
	}
	if first.ExternalKey == second.ExternalKey || first.ExternalKey == mustResolve(t, firstFolder, "device-two").ExternalKey {
		t.Fatal("dir keys must differ per path and per device")
	}
	if first.Title != "notes-folder" || first.RepositoryRoot != firstFolder || first.SourceCommit != "" || first.SourceBranch != "" || first.Ignored {
		t.Fatalf("resolved %+v", first)
	}
	if strings.Contains(first.ExternalKey, "notes-folder") {
		t.Fatal("key leaks the folder name")
	}
}

func TestResolve_SymlinkedWorkingDirectoryResolvesToTheCanonicalPath(t *testing.T) {
	parent := canonicalTempDirectory(t)
	realFolder, link := filepath.Join(parent, "real"), filepath.Join(parent, "link")
	if err := os.Mkdir(realFolder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realFolder, link); err != nil {
		t.Fatal(err)
	}
	viaLink := mustResolve(t, link, testDeviceID)
	if viaLink.RepositoryRoot != realFolder || viaLink.ExternalKey != mustResolve(t, realFolder, testDeviceID).ExternalKey {
		t.Fatalf("resolved %+v", viaLink)
	}
}

func TestResolve_RepositoryWithNoCommitsGivesDirKeyOfTheTopLevel(t *testing.T) {
	parent := canonicalTempDirectory(t)
	repository := filepath.Join(parent, "empty-repository")
	subdirectory := filepath.Join(repository, "sub")
	if err := os.MkdirAll(subdirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repository, "init", "--quiet")
	runGit(t, repository, "remote", "add", "origin", "https://example.com/owner/project.git")

	resolved := mustResolve(t, subdirectory, testDeviceID)
	if resolved.ExternalKey != "dir:"+hashOf(testDeviceID, repository) {
		t.Fatalf("key %q", resolved.ExternalKey)
	}
	if resolved.RepositoryRoot != repository || resolved.Title != "empty-repository" || resolved.SourceCommit != "" {
		t.Fatalf("resolved %+v", resolved)
	}
}

func TestResolve_ShallowCloneGivesDirKey(t *testing.T) {
	parent := canonicalTempDirectory(t)
	source, _ := newRepositoryWithCommit(t, parent, "source")
	runGit(t, source, "commit", "--quiet", "--allow-empty", "-m", "second")
	headCommit := runGit(t, source, "rev-parse", "HEAD")
	shallowClone := cloneRepository(t, "file://"+source, parent, "shallow", "--depth", "1")
	if runGit(t, shallowClone, "rev-parse", "--is-shallow-repository") != "true" {
		t.Fatal("test setup: the clone is not shallow")
	}

	resolved := mustResolve(t, shallowClone, testDeviceID)
	if resolved.ExternalKey != "dir:"+hashOf(testDeviceID, shallowClone) {
		t.Fatalf("key %q", resolved.ExternalKey)
	}
	if resolved.SourceCommit != headCommit {
		t.Fatalf("commit %q, want %q", resolved.SourceCommit, headCommit)
	}
}

func TestResolve_IgnoreFileAtRepositoryRootSetsIgnored(t *testing.T) {
	parent := canonicalTempDirectory(t)
	repository, _ := newRepositoryWithCommit(t, parent, "repository")
	subdirectory := filepath.Join(repository, "sub")
	if err := os.Mkdir(subdirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	if mustResolve(t, subdirectory, testDeviceID).Ignored {
		t.Fatal("ignored without an ignore file")
	}
	if err := os.WriteFile(filepath.Join(repository, capture.IgnoreFileName), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !mustResolve(t, subdirectory, testDeviceID).Ignored {
		t.Fatal("the ignore file at the repository root was not noticed")
	}
}

func TestResolve_TitleIsAtMostThreeHundredCharacters(t *testing.T) {
	parent := canonicalTempDirectory(t)
	deepest := filepath.Join(parent, strings.Repeat("é", 120))
	if err := os.Mkdir(deepest, 0o755); err != nil {
		t.Skipf("file system refuses the long name: %v", err)
	}
	if got := truncateTitle(strings.Repeat("é", 400)); len([]rune(got)) != 300 {
		t.Fatalf("truncated to %d characters", len([]rune(got)))
	}
	if mustResolve(t, deepest, testDeviceID).Title != strings.Repeat("é", 120) {
		t.Fatal("a short title must be kept whole")
	}
}

func TestResolve_RelativeMissingOrFileWorkingDirectoryAndEmptyDeviceAreErrors(t *testing.T) {
	parent := canonicalTempDirectory(t)
	regularFile := filepath.Join(parent, "file.txt")
	if err := os.WriteFile(regularFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cache := OpenCache(filepath.Join(parent, "cache.json"))
	cases := []struct{ name, workingDirectory, deviceID string }{
		{"relative", "relative/path", testDeviceID},
		{"dot", ".", testDeviceID},
		{"empty", "", testDeviceID},
		{"missing", filepath.Join(parent, "does-not-exist"), testDeviceID},
		{"regular file", regularFile, testDeviceID},
		{"empty device", parent, ""},
	}
	for _, testCase := range cases {
		if _, err := Resolve(context.Background(), testCase.workingDirectory, testCase.deviceID); err == nil {
			t.Errorf("Resolve %s: expected an error", testCase.name)
		}
		if _, err := cache.Resolve(context.Background(), testCase.workingDirectory, testCase.deviceID); err == nil {
			t.Errorf("Cache.Resolve %s: expected an error", testCase.name)
		}
	}
}

func TestCacheResolve_ReturnsTheSameResultAsResolveOnMissAndOnHit(t *testing.T) {
	parent := canonicalTempDirectory(t)
	repository, _ := newRepositoryWithCommit(t, parent, "main-checkout")
	runGit(t, repository, "remote", "add", "origin", "https://example.com/owner/project.git")
	subdirectory := filepath.Join(repository, "deep", "nested")
	if err := os.MkdirAll(subdirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(parent, "linked-worktree")
	runGit(t, repository, "worktree", "add", "--quiet", "-b", "feature", worktree)
	detached := filepath.Join(parent, "detached-worktree")
	runGit(t, repository, "worktree", "add", "--quiet", "--detach", detached)
	packed, _ := newRepositoryWithCommit(t, parent, "packed-refs")
	runGit(t, packed, "pack-refs", "--all")
	emptyRepository := filepath.Join(parent, "empty-repository")
	plainFolder := filepath.Join(parent, "plain-folder")
	for _, folder := range []string{emptyRepository, plainFolder} {
		if err := os.Mkdir(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, emptyRepository, "init", "--quiet")
	if err := os.WriteFile(filepath.Join(worktree, capture.IgnoreFileName), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	cacheFilePath := filepath.Join(parent, "state", "project-keys.json")
	for _, workingDirectory := range []string{repository, subdirectory, worktree, detached, packed, emptyRepository, plainFolder} {
		want := mustResolve(t, workingDirectory, testDeviceID)
		for attempt := 1; attempt <= 3; attempt++ {
			got, err := OpenCache(cacheFilePath).Resolve(context.Background(), workingDirectory, testDeviceID)
			if err != nil {
				t.Fatalf("Cache.Resolve(%q) attempt %d: %v", workingDirectory, attempt, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("Cache.Resolve(%q) attempt %d = %+v, want %+v", workingDirectory, attempt, got, want)
			}
		}
	}

	info, err := os.Stat(cacheFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("cache file mode %v, want 0600", info.Mode().Perm())
	}
	contents, _ := os.ReadFile(cacheFilePath)
	for _, expectedRoot := range []string{repository, worktree, packed} {
		if !strings.Contains(string(contents), `"`+expectedRoot+`"`) {
			t.Fatalf("cache has no entry for %q:\n%s", expectedRoot, contents)
		}
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(cacheFilePath), "*.tmp*"))
	if len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v", leftovers)
	}
}

func TestCacheResolve_HitDoesNotRunGitAndReadsHeadFresh(t *testing.T) {
	parent := canonicalTempDirectory(t)
	repository, _ := newRepositoryWithCommit(t, parent, "repository")
	cache := OpenCache(filepath.Join(parent, "cache.json"))
	first, err := cache.Resolve(context.Background(), repository, testDeviceID)
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, repository, "commit", "--quiet", "--allow-empty", "-m", "second")
	newHead := runGit(t, repository, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repository, capture.IgnoreFileName), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// With no git on PATH a hit must still succeed.
	t.Setenv("PATH", t.TempDir())
	second, err := cache.Resolve(context.Background(), filepath.Join(repository), testDeviceID)
	if err != nil {
		t.Fatalf("a cache hit must not need git: %v", err)
	}
	if second.ExternalKey != first.ExternalKey || second.Title != first.Title {
		t.Fatalf("hit %+v differs from %+v", second, first)
	}
	if second.SourceCommit != newHead || !second.Ignored {
		t.Fatalf("commit %q (want %q) ignored %v: not read fresh", second.SourceCommit, newHead, second.Ignored)
	}
}

func TestCacheResolve_SurvivesACorruptCacheFile(t *testing.T) {
	parent := canonicalTempDirectory(t)
	repository, _ := newRepositoryWithCommit(t, parent, "repository")
	cacheFilePath := filepath.Join(parent, "cache.json")
	want := mustResolve(t, repository, testDeviceID)

	for _, corruptContents := range []string{"{not json", "", `{"entries": 7}`, `[]`, "null"} {
		if err := os.WriteFile(cacheFilePath, []byte(corruptContents), 0o600); err != nil {
			t.Fatal(err)
		}
		for attempt := 1; attempt <= 2; attempt++ {
			got, err := OpenCache(cacheFilePath).Resolve(context.Background(), repository, testDeviceID)
			if err != nil {
				t.Fatalf("corrupt %q attempt %d: %v", corruptContents, attempt, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("corrupt %q attempt %d: %+v, want %+v", corruptContents, attempt, got, want)
			}
		}
		rewritten, _ := os.ReadFile(cacheFilePath)
		if !strings.Contains(string(rewritten), want.ExternalKey) {
			t.Fatalf("the corrupt file %q was not replaced: %s", corruptContents, rewritten)
		}
	}
}

func TestCacheResolve_NoticesWhenARemoteIsAdded(t *testing.T) {
	parent := canonicalTempDirectory(t)
	repository, rootCommit := newRepositoryWithCommit(t, parent, "repository")
	cache := OpenCache(filepath.Join(parent, "cache.json"))

	before, err := cache.Resolve(context.Background(), repository, testDeviceID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(before.ExternalKey, "gitlocal:") {
		t.Fatalf("key %q", before.ExternalKey)
	}
	runGit(t, repository, "remote", "add", "origin", "https://example.com/owner/project.git")
	after, err := cache.Resolve(context.Background(), repository, testDeviceID)
	if err != nil {
		t.Fatal(err)
	}
	if after.ExternalKey != "git:"+hashOf("example.com/owner/project", rootCommit) {
		t.Fatalf("stale key %q after a remote was added", after.ExternalKey)
	}
}

func TestCacheResolve_NoticesTheFirstCommitOfARepositoryThatHadNone(t *testing.T) {
	parent := canonicalTempDirectory(t)
	repository := filepath.Join(parent, "repository")
	if err := os.Mkdir(repository, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repository, "init", "--quiet")
	cache := OpenCache(filepath.Join(parent, "cache.json"))
	before, err := cache.Resolve(context.Background(), repository, testDeviceID)
	if err != nil || !strings.HasPrefix(before.ExternalKey, "dir:") {
		t.Fatalf("before: %+v %v", before, err)
	}
	runGit(t, repository, "commit", "--quiet", "--allow-empty", "-m", "first")
	after, err := cache.Resolve(context.Background(), repository, testDeviceID)
	if err != nil || !strings.HasPrefix(after.ExternalKey, "gitlocal:") {
		t.Fatalf("after: %+v %v", after, err)
	}
}

func TestCacheResolve_DoesNotReuseAnEntryForAnotherDevice(t *testing.T) {
	parent := canonicalTempDirectory(t)
	repository, rootCommit := newRepositoryWithCommit(t, parent, "repository")
	cache := OpenCache(filepath.Join(parent, "cache.json"))
	if _, err := cache.Resolve(context.Background(), repository, "device-one"); err != nil {
		t.Fatal(err)
	}
	second, err := cache.Resolve(context.Background(), repository, "device-two")
	if err != nil {
		t.Fatal(err)
	}
	if second.ExternalKey != "gitlocal:"+hashOf("device-two", rootCommit) {
		t.Fatalf("key %q was served from another device's entry", second.ExternalKey)
	}
}

func BenchmarkCacheResolveHit(b *testing.B) {
	parent := canonicalTempDirectory(b)
	repository, _ := newRepositoryWithCommit(b, parent, "repository")
	runGit(b, repository, "remote", "add", "origin", "https://example.com/owner/project.git")
	subdirectory := filepath.Join(repository, "internal", "deep", "package")
	if err := os.MkdirAll(subdirectory, 0o755); err != nil {
		b.Fatal(err)
	}
	cacheFilePath := filepath.Join(parent, "cache.json")
	if _, err := OpenCache(cacheFilePath).Resolve(context.Background(), subdirectory, testDeviceID); err != nil {
		b.Fatal(err)
	}
	b.Setenv("PATH", b.TempDir()) // a hit that spawned git would fail
	b.ResetTimer()
	for b.Loop() {
		// A fresh Cache each time: every hook invocation is a new process.
		if _, err := OpenCache(cacheFilePath).Resolve(context.Background(), subdirectory, testDeviceID); err != nil {
			b.Fatal(err)
		}
	}
}
