package projectkey

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/philmcc/pgengram/internal/gitcheck"
)

// cacheFileFormatVersion changes when the meaning of an entry changes; a
// file with another version is treated as empty.
const cacheFileFormatVersion = 1

var fullCommitPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// Cache remembers the ExternalKey and Title of repositories in a small
// private JSON file so that a hook can resolve a working directory without
// spawning git. An entry is trusted only while the repository's git config
// file has the modification time and size recorded when it was stored.
type Cache struct {
	filePath string
}

// cacheFileContents is the JSON document of the cache file.
type cacheFileContents struct {
	FormatVersion int `json:"format_version"`
	// EntriesByRepositoryRoot is keyed by canonical repository root path.
	EntriesByRepositoryRoot map[string]cacheEntry `json:"entries_by_repository_root"`
}

// cacheEntry is what is remembered about one repository root.
type cacheEntry struct {
	ExternalKey                       string `json:"external_key"`
	Title                             string `json:"title"`
	DeviceID                          string `json:"device_id"`
	GitConfigModificationTimeUnixNano int64  `json:"git_config_modification_time_unix_nano"`
	GitConfigSizeBytes                int64  `json:"git_config_size_bytes"`
}

// gitLayout is where a checkout keeps its git metadata, found without git.
type gitLayout struct {
	repositoryRoot  string // directory that contains .git
	gitDirectory    string // per-checkout metadata (HEAD)
	commonDirectory string // shared metadata (config, refs)
}

// OpenCache returns a cache backed by filePath. The file is created on the
// first store; a missing or corrupt file is an empty cache.
func OpenCache(filePath string) *Cache {
	return &Cache{filePath: filePath}
}

// Resolve returns the same result as the package-level Resolve. On a cache
// hit it reads only a few small files: the key and title come from the
// cache, while SourceCommit, SourceBranch and Ignored are read fresh.
//
// Only "git:" and "gitlocal:" keys are stored. A "dir:" key of a repository
// (no commits yet, or a shallow clone) can change without the git config
// file changing, so it is recomputed every time.
func (c *Cache) Resolve(ctx context.Context, workingDirectory, deviceID string) (*Resolved, error) {
	canonicalWorkingDirectory, err := canonicaliseWorkingDirectory(workingDirectory, deviceID)
	if err != nil {
		return nil, err
	}
	layout, insideCheckout := findGitLayout(canonicalWorkingDirectory)
	if !insideCheckout {
		// No .git in any parent: not a work tree, and no git is needed.
		return resolveDirectory(canonicalWorkingDirectory, canonicalWorkingDirectory, deviceID), nil
	}
	if configInfo, err := os.Stat(filepath.Join(layout.commonDirectory, "config")); err == nil {
		entry, found := c.load().EntriesByRepositoryRoot[layout.repositoryRoot]
		if found && entry.DeviceID == deviceID &&
			entry.GitConfigModificationTimeUnixNano == configInfo.ModTime().UnixNano() &&
			entry.GitConfigSizeBytes == configInfo.Size() {
			resolved := &Resolved{ExternalKey: entry.ExternalKey, Title: entry.Title,
				RepositoryRoot: layout.repositoryRoot, Ignored: ignoreFileExists(layout.repositoryRoot)}
			resolved.SourceCommit, resolved.SourceBranch = readHead(ctx, layout)
			if contextError := ctx.Err(); contextError != nil {
				return nil, fmt.Errorf("resolve project key: read HEAD: %w", contextError)
			}
			return resolved, nil
		}
	}

	resolved, err := resolveCanonical(ctx, canonicalWorkingDirectory, deviceID)
	if err != nil {
		return nil, err
	}
	// A failed store only costs speed next time; the result is still right.
	_ = c.store(resolved, deviceID)
	return resolved, nil
}

// store records a resolved repository. It skips results that cannot be
// validated later by the git config file.
func (c *Cache) store(resolved *Resolved, deviceID string) error {
	if strings.HasPrefix(resolved.ExternalKey, KeyPrefixDirectory) {
		return nil
	}
	layout, found := gitLayoutAt(resolved.RepositoryRoot)
	if !found {
		return nil
	}
	configInfo, err := os.Stat(filepath.Join(layout.commonDirectory, "config"))
	if err != nil {
		return nil
	}
	contents := c.load()
	contents.EntriesByRepositoryRoot[resolved.RepositoryRoot] = cacheEntry{
		ExternalKey: resolved.ExternalKey, Title: resolved.Title, DeviceID: deviceID,
		GitConfigModificationTimeUnixNano: configInfo.ModTime().UnixNano(),
		GitConfigSizeBytes:                configInfo.Size(),
	}
	return c.writeAtomically(contents)
}

// load reads the cache file. Any problem yields an empty cache.
func (c *Cache) load() *cacheFileContents {
	empty := &cacheFileContents{FormatVersion: cacheFileFormatVersion, EntriesByRepositoryRoot: map[string]cacheEntry{}}
	encoded, err := os.ReadFile(c.filePath)
	if err != nil {
		return empty
	}
	loaded := &cacheFileContents{}
	if err := json.Unmarshal(encoded, loaded); err != nil || loaded.FormatVersion != cacheFileFormatVersion || loaded.EntriesByRepositoryRoot == nil {
		return empty
	}
	return loaded
}

// writeAtomically replaces the cache file through a private temporary file
// in the same directory, so a reader never sees a partial file.
func (c *Cache) writeAtomically(contents *cacheFileContents) error {
	encoded, err := json.Marshal(contents)
	if err != nil {
		return fmt.Errorf("encode project key cache: %w", err)
	}
	directory := filepath.Dir(c.filePath)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("create project key cache directory: %w", err)
	}
	temporaryFile, err := os.CreateTemp(directory, filepath.Base(c.filePath)+".tmp*") // created with mode 0600
	if err != nil {
		return fmt.Errorf("create temporary project key cache: %w", err)
	}
	temporaryPath := temporaryFile.Name()
	_, writeError := temporaryFile.Write(append(encoded, '\n'))
	closeError := temporaryFile.Close()
	if writeError == nil {
		writeError = closeError
	}
	if writeError == nil {
		writeError = os.Chmod(temporaryPath, 0o600)
	}
	if writeError == nil {
		writeError = os.Rename(temporaryPath, c.filePath)
	}
	if writeError != nil {
		os.Remove(temporaryPath)
		return fmt.Errorf("write project key cache: %w", writeError)
	}
	return nil
}

// findGitLayout walks up from a canonical directory to the nearest parent
// that contains .git, without running git.
func findGitLayout(canonicalDirectory string) (gitLayout, bool) {
	for directory := canonicalDirectory; ; {
		if layout, found := gitLayoutAt(directory); found {
			return layout, true
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			return gitLayout{}, false
		}
		directory = parent
	}
}

// gitLayoutAt reads the .git entry of one directory. A .git directory is a
// main checkout; a .git file points at the metadata of a linked worktree or
// submodule.
func gitLayoutAt(directory string) (gitLayout, bool) {
	dotGitPath := filepath.Join(directory, ".git")
	info, err := os.Stat(dotGitPath)
	if err != nil {
		return gitLayout{}, false
	}
	if info.IsDir() {
		return gitLayout{repositoryRoot: directory, gitDirectory: dotGitPath, commonDirectory: dotGitPath}, true
	}
	pointer, err := os.ReadFile(dotGitPath)
	if err != nil {
		return gitLayout{}, false
	}
	gitDirectory, isPointer := strings.CutPrefix(strings.TrimSpace(string(pointer)), "gitdir:")
	if !isPointer {
		return gitLayout{}, false
	}
	gitDirectory = absoluteFrom(directory, strings.TrimSpace(gitDirectory))
	commonDirectory := gitDirectory
	if commonPointer, err := os.ReadFile(filepath.Join(gitDirectory, "commondir")); err == nil {
		commonDirectory = absoluteFrom(gitDirectory, strings.TrimSpace(string(commonPointer)))
	}
	return gitLayout{repositoryRoot: directory, gitDirectory: gitDirectory, commonDirectory: commonDirectory}, true
}

func absoluteFrom(base, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(base, path)
}

// readHead returns the HEAD commit and branch. It reads HEAD and the loose
// ref file directly and asks git only when that is not enough (packed refs,
// other ref storage, symbolic refs outside refs/heads). A repository
// without commits gives two empty strings.
func readHead(ctx context.Context, layout gitLayout) (commit string, branch string) {
	if commit, branch, ok := readHeadFromFiles(layout); ok {
		return commit, branch
	}
	commit, branch, err := gitcheck.Checkout{Directory: layout.repositoryRoot}.Head(ctx)
	if err != nil {
		return "", ""
	}
	return commit, branch
}

func readHeadFromFiles(layout gitLayout) (commit string, branch string, ok bool) {
	headContents, err := os.ReadFile(filepath.Join(layout.gitDirectory, "HEAD"))
	if err != nil {
		return "", "", false
	}
	head := strings.TrimSpace(string(headContents))
	if fullCommitPattern.MatchString(head) {
		return head, "", true // detached
	}
	referenceName, isSymbolic := strings.CutPrefix(head, "ref: ")
	branch, isBranch := strings.CutPrefix(strings.TrimSpace(referenceName), "refs/heads/")
	if !isSymbolic || !isBranch || branch == "" || strings.Contains(branch, "..") {
		return "", "", false
	}
	referenceContents, err := os.ReadFile(filepath.Join(layout.commonDirectory, "refs", "heads", filepath.FromSlash(branch)))
	if err != nil {
		return "", "", false
	}
	if commit = strings.TrimSpace(string(referenceContents)); !fullCommitPattern.MatchString(commit) {
		return "", "", false
	}
	return commit, branch, true
}
