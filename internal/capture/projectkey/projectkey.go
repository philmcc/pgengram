// Package projectkey turns the working directory of a coding agent into a
// stable, privacy-preserving project key. The same repository on two
// computers maps to the same key, and neither the path nor the remote
// address leaves the device: only a SHA-256 digest does.
//
// Every git call runs with the filtered environment of the binding package,
// so inherited variables such as GIT_DIR cannot redirect git to another
// repository.
package projectkey

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/philmcc/pgengram/internal/binding"
	"github.com/philmcc/pgengram/internal/capture"
	"github.com/philmcc/pgengram/internal/gitcheck"
)

// Prefixes of Resolved.ExternalKey. Each is followed by 64 lowercase hex
// characters.
const (
	// KeyPrefixGitRemote marks a repository identified by remote and first commit.
	KeyPrefixGitRemote = "git:"
	// KeyPrefixGitLocal marks a repository without a remote, identified per device.
	KeyPrefixGitLocal = "gitlocal:"
	// KeyPrefixDirectory marks a folder identified by device and canonical path.
	KeyPrefixDirectory = "dir:"
)

// maximumTitleCharacters is the longest title the database column accepts.
const maximumTitleCharacters = 300

// preferredRemoteName is the remote used when it exists.
const preferredRemoteName = "origin"

// Resolved is the project identity of one working directory.
type Resolved struct {
	// ExternalKey is "git:<64 hex>", "gitlocal:<64 hex>" or "dir:<64 hex>".
	ExternalKey string
	// Title is the repository or folder base name, at most 300 characters.
	Title string
	// RepositoryRoot is the canonical top-level directory for git checkouts
	// and the canonical folder otherwise.
	RepositoryRoot string
	// SourceCommit is the full HEAD commit when in a repository with
	// commits, else "".
	SourceCommit string
	// SourceBranch is the current branch name, "" when detached or not a
	// repository.
	SourceBranch string
	// Ignored reports that a file named capture.IgnoreFileName exists at
	// RepositoryRoot.
	Ignored bool
}

// Resolve computes the project identity of workingDirectory by asking git.
// workingDirectory must be an absolute path to an existing directory and
// deviceID must be non-empty.
//
// The key is "git:" + sha256(remote, first commit) for a repository with a
// remote, "gitlocal:" + sha256(deviceID, first commit) for one without, and
// "dir:" + sha256(deviceID, canonical path) for a folder that is not a
// repository, a repository without commits, or a shallow clone (whose real
// first commit is not visible).
func Resolve(ctx context.Context, workingDirectory, deviceID string) (*Resolved, error) {
	canonicalWorkingDirectory, err := canonicaliseWorkingDirectory(workingDirectory, deviceID)
	if err != nil {
		return nil, err
	}
	return resolveCanonical(ctx, canonicalWorkingDirectory, deviceID)
}

// canonicaliseWorkingDirectory validates the arguments of Resolve and returns
// the working directory with symlinks resolved.
func canonicaliseWorkingDirectory(workingDirectory, deviceID string) (string, error) {
	if deviceID == "" {
		return "", errors.New("resolve project key: the device id is empty")
	}
	if !filepath.IsAbs(workingDirectory) {
		return "", fmt.Errorf("resolve project key: the working directory %q is not an absolute path", workingDirectory)
	}
	canonicalWorkingDirectory, err := filepath.EvalSymlinks(workingDirectory)
	if err != nil {
		return "", fmt.Errorf("resolve project key: resolve the working directory: %w", err)
	}
	info, err := os.Stat(canonicalWorkingDirectory)
	if err != nil {
		return "", fmt.Errorf("resolve project key: inspect the working directory: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("resolve project key: the working directory %q is not a directory", workingDirectory)
	}
	return canonicalWorkingDirectory, nil
}

// resolveCanonical is Resolve for an already validated, symlink-free path.
func resolveCanonical(ctx context.Context, canonicalWorkingDirectory, deviceID string) (*Resolved, error) {
	identity, err := binding.InspectCheckout(ctx, canonicalWorkingDirectory)
	if contextError := ctx.Err(); contextError != nil {
		// A cancelled git call looks like "not a repository". Refuse to
		// derive a key from it: the key would differ on the next run.
		return nil, fmt.Errorf("resolve project key: inspect the checkout: %w", contextError)
	}
	if err != nil {
		return resolveDirectory(canonicalWorkingDirectory, canonicalWorkingDirectory, deviceID), nil
	}
	repositoryRoot := identity.CanonicalPath
	title := mainRepositoryTitle(identity)

	resolved := &Resolved{Title: title, RepositoryRoot: repositoryRoot}
	externalKey, err := repositoryExternalKey(ctx, identity, deviceID)
	if err != nil {
		return nil, err
	}
	resolved.ExternalKey = externalKey

	commit, branch, err := gitcheck.Checkout{Directory: repositoryRoot}.Head(ctx)
	if contextError := ctx.Err(); contextError != nil {
		return nil, fmt.Errorf("resolve project key: read HEAD: %w", contextError)
	}
	if err == nil {
		resolved.SourceCommit, resolved.SourceBranch = commit, branch
	}
	resolved.Ignored = ignoreFileExists(repositoryRoot)
	return resolved, nil
}

// repositoryExternalKey applies the key rules to a git checkout.
func repositoryExternalKey(ctx context.Context, identity *binding.CheckoutIdentity, deviceID string) (string, error) {
	repositoryRoot := identity.CanonicalPath
	if identity.RootCommit == "" {
		return directoryExternalKey(deviceID, repositoryRoot), nil
	}
	isShallow, err := gitOutput(ctx, repositoryRoot, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return "", fmt.Errorf("resolve project key: detect a shallow clone: %w", err)
	}
	if isShallow != "false" {
		// The visible first commit is a graft point that moves when the
		// clone is deepened.
		return directoryExternalKey(deviceID, repositoryRoot), nil
	}
	normalisedRemote, err := normalisedRemoteIdentity(ctx, identity)
	if err != nil {
		return "", err
	}
	if normalisedRemote == "" {
		return KeyPrefixGitLocal + digest(deviceID, identity.RootCommit), nil
	}
	return KeyPrefixGitRemote + digest(normalisedRemote, identity.RootCommit), nil
}

// normalisedRemoteIdentity returns the normalised origin remote, or the
// alphabetically first other remote, or "" when there is none.
func normalisedRemoteIdentity(ctx context.Context, identity *binding.CheckoutIdentity) (string, error) {
	if identity.RemoteIdentity != "" {
		return identity.RemoteIdentity, nil
	}
	remoteListing, err := gitOutput(ctx, identity.CanonicalPath, "remote")
	if err != nil {
		return "", fmt.Errorf("resolve project key: list remotes: %w", err)
	}
	remoteNames := strings.Fields(remoteListing)
	sort.Strings(remoteNames)
	for _, remoteName := range remoteNames {
		if remoteName == preferredRemoteName {
			continue // InspectCheckout already found it has no address.
		}
		remoteAddress, err := gitOutput(ctx, identity.CanonicalPath, "config", "--get", "remote."+remoteName+".url")
		if contextError := ctx.Err(); contextError != nil {
			return "", fmt.Errorf("resolve project key: read remote address: %w", contextError)
		}
		if err != nil {
			continue
		}
		if normalised := binding.NormaliseRemote(remoteAddress); normalised != "" {
			return normalised, nil
		}
	}
	return "", nil
}

// mainRepositoryTitle names a checkout after the main repository's folder,
// so a linked worktree has the same title as the main checkout.
func mainRepositoryTitle(identity *binding.CheckoutIdentity) string {
	if !identity.IsLinkedWorktree {
		return truncateTitle(filepath.Base(identity.CanonicalPath))
	}
	if filepath.Base(identity.GitCommonDirectory) == ".git" {
		return truncateTitle(filepath.Base(filepath.Dir(identity.GitCommonDirectory)))
	}
	// A worktree of a bare repository such as project.git.
	bareName := strings.TrimSuffix(filepath.Base(identity.GitCommonDirectory), ".git")
	if bareName == "" {
		bareName = filepath.Base(identity.CanonicalPath)
	}
	return truncateTitle(bareName)
}

// resolveDirectory applies the "dir:" rule to a folder outside any repository.
func resolveDirectory(canonicalFolder, titleSource, deviceID string) *Resolved {
	return &Resolved{
		ExternalKey:    directoryExternalKey(deviceID, canonicalFolder),
		Title:          truncateTitle(filepath.Base(titleSource)),
		RepositoryRoot: canonicalFolder,
		Ignored:        ignoreFileExists(canonicalFolder),
	}
}

func directoryExternalKey(deviceID, canonicalPath string) string {
	return KeyPrefixDirectory + digest(deviceID, canonicalPath)
}

// digest is the lowercase hex SHA-256 of the fields joined by one newline.
func digest(fields ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(fields, "\n")))
	return hex.EncodeToString(sum[:])
}

// truncateTitle cuts a title to maximumTitleCharacters characters without
// splitting one.
func truncateTitle(title string) string {
	if utf8.RuneCountInString(title) <= maximumTitleCharacters {
		return title
	}
	return string([]rune(title)[:maximumTitleCharacters])
}

// ignoreFileExists reports whether the capture ignore file is present.
func ignoreFileExists(repositoryRoot string) bool {
	_, err := os.Lstat(filepath.Join(repositoryRoot, capture.IgnoreFileName))
	return err == nil
}

// gitOutput runs one read-only git command in directory with the filtered
// environment and returns its trimmed standard output.
func gitOutput(ctx context.Context, directory string, arguments ...string) (string, error) {
	fullArguments := append([]string{"-C", directory, "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}, arguments...)
	command := exec.CommandContext(ctx, "git", fullArguments...)
	command.Env = binding.FilteredGitEnvironment()
	var standardOutput bytes.Buffer
	command.Stdout = &standardOutput
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w", arguments[0], err)
	}
	return strings.TrimSpace(standardOutput.String()), nil
}
