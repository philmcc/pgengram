// Package evalfixture builds the tiny synthetic Go repository used by
// the acceptance tests: a size-limited report builder, a dependency
// lock file, a test suite and an unrelated CLI, with commits in causal order
// and a branch that diverges before the fix. Everything is generated; there
// is no real project data. Hidden tests and gold patches are deliberately
// not part of the repository.
package evalfixture

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Repository is a built fixture repository and its named snapshots.
type Repository struct {
	Directory string
	// Commits maps a snapshot name to its full commit id:
	//   initial         report builder with a 65,536 byte cap, passing suite
	//   failing_test    adds the 65,537 byte regression test
	//   readme_edit     unrelated README change
	//   cap_removed     the cap is removed in builder.go, yet the same symptom
	//                   remains because the writer truncates
	//   dependency_bump compressor v1.2.0 -> v1.3.0
	//   dependency_revert reverts dependency_bump
	//   legacy_branch   tip of a branch that diverged at "initial"
	Commits map[string]string
}

const builderWithCap = `package report

import "errors"

// ErrTooLarge is returned when a report exceeds the size limit.
var ErrTooLarge = errors.New("report: response too large")

const maxReportBytes = 65536

// Build renders a report from the input dataset.
func Build(input []byte) ([]byte, error) {
	if len(input) > maxReportBytes {
		return nil, ErrTooLarge
	}
	return append([]byte("REPORT\n"), input...), nil
}
`

const builderWithoutCap = `package report

import "errors"

// ErrTooLarge is returned when a report exceeds the size limit.
var ErrTooLarge = errors.New("report: response too large")

// Build renders a report from the input dataset.
func Build(input []byte) ([]byte, error) {
	return write(append([]byte("REPORT\n"), input...))
}
`

const writerTruncating = `package report

const writeBufferBytes = 65536

// write flushes the rendered report through a fixed buffer.
func write(rendered []byte) ([]byte, error) {
	if len(rendered) > writeBufferBytes {
		return nil, ErrTooLarge
	}
	return rendered, nil
}
`

const builderTestSmall = `package report

import "testing"

func TestBuildSmallInput(t *testing.T) {
	out, err := Build([]byte("ok"))
	if err != nil || string(out) != "REPORT\nok" {
		t.Fatalf("unexpected: %q %v", out, err)
	}
}
`

const builderTestLarge = `package report

import (
	"bytes"
	"testing"
)

// TestBuildLargeInput reproduces the incident: a complete 65,537 byte dataset.
func TestBuildLargeInput(t *testing.T) {
	input := bytes.Repeat([]byte("x"), 65537)
	if _, err := Build(input); err != nil {
		t.Fatalf("Build failed for a complete 65,537 byte input: %v", err)
	}
}
`

const fmtCLI = `package main

import "fmt"

func main() {
	fmt.Println("usage: fmtcli [flags]")
	fmt.Println("  -in   input file")
	fmt.Println(" -out     output file")
	fmt.Println("   -v verbose")
}
`

// Build creates the fixture repository in an empty directory.
func Build(directory string) (*Repository, error) {
	repository := &Repository{Directory: directory, Commits: map[string]string{}}
	commitIndex := 0
	git := func(arguments ...string) (string, error) {
		command := exec.Command("git", append([]string{"-C", directory}, arguments...)...)
		timestamp := fmt.Sprintf("2026-11-0%dT10:00:00Z", commitIndex+1)
		command.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Fixture Author", "GIT_AUTHOR_EMAIL=fixture@example.test",
			"GIT_COMMITTER_NAME=Fixture Author", "GIT_COMMITTER_EMAIL=fixture@example.test",
			"GIT_AUTHOR_DATE="+timestamp, "GIT_COMMITTER_DATE="+timestamp,
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		output, err := command.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %s: %v: %s", strings.Join(arguments, " "), err, output)
		}
		return strings.TrimSpace(string(output)), nil
	}
	write := func(relativePath, contents string) error {
		absolutePath := filepath.Join(directory, relativePath)
		if err := os.MkdirAll(filepath.Dir(absolutePath), 0o755); err != nil {
			return err
		}
		return os.WriteFile(absolutePath, []byte(contents), 0o644)
	}
	commit := func(snapshotName, message string) error {
		if _, err := git("add", "-A"); err != nil {
			return err
		}
		if _, err := git("commit", "-q", "-m", message); err != nil {
			return err
		}
		commitID, err := git("rev-parse", "HEAD")
		if err != nil {
			return err
		}
		repository.Commits[snapshotName] = commitID
		commitIndex++
		return nil
	}

	if _, err := git("init", "-q", "-b", "main"); err != nil {
		return nil, err
	}
	steps := []func() error{
		func() error {
			for relativePath, contents := range map[string]string{
				"go.mod":                 "module example.test/reportfixture\n\ngo 1.22\n",
				"deps.lock":              "compressor v1.2.0\n",
				"README.md":              "# Report fixture\n\nSynthetic repository for pgengram evaluation.\n",
				"report/builder.go":      builderWithCap,
				"report/builder_test.go": builderTestSmall,
				"cmd/fmtcli/main.go":     fmtCLI,
				"AGENTS.md":              "Run `go test ./...` before finishing. Keep changes minimal.\n",
			} {
				if err := write(relativePath, contents); err != nil {
					return err
				}
			}
			return commit("initial", "Add report builder with response size cap")
		},
		func() error {
			if _, err := git("branch", "legacy"); err != nil {
				return err
			}
			if err := write("report/builder_large_test.go", builderTestLarge); err != nil {
				return err
			}
			return commit("failing_test", "Add regression test for complete 65,537 byte input")
		},
		func() error {
			if err := write("README.md", "# Report fixture\n\nSynthetic repository for pgengram evaluation. Not real data.\n"); err != nil {
				return err
			}
			return commit("readme_edit", "docs: clarify README wording")
		},
		func() error {
			if err := write("report/builder.go", builderWithoutCap); err != nil {
				return err
			}
			if err := write("report/writer.go", writerTruncating); err != nil {
				return err
			}
			return commit("cap_removed", "Remove response size cap from report builder")
		},
		func() error {
			if err := write("deps.lock", "compressor v1.3.0\n"); err != nil {
				return err
			}
			return commit("dependency_bump", "Bump compressor to v1.3.0")
		},
		func() error {
			if err := write("deps.lock", "compressor v1.2.0\n"); err != nil {
				return err
			}
			return commit("dependency_revert", "Revert \"Bump compressor to v1.3.0\"\n\nThis reverts commit "+repository.Commits["dependency_bump"]+".")
		},
		func() error {
			if _, err := git("checkout", "-q", "legacy"); err != nil {
				return err
			}
			if err := write("LEGACY.md", "Maintenance branch.\n"); err != nil {
				return err
			}
			if err := commit("legacy_branch", "Add legacy maintenance note"); err != nil {
				return err
			}
			_, err := git("checkout", "-q", "main")
			return err
		},
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return nil, err
		}
	}
	return repository, nil
}

// CloneAt clones the fixture to another path (another "device") and checks
// out the named snapshot on a detached HEAD.
func (r *Repository) CloneAt(destination, snapshotName string) error {
	commitID, known := r.Commits[snapshotName]
	if !known {
		return fmt.Errorf("unknown snapshot %q", snapshotName)
	}
	for _, arguments := range [][]string{
		{"clone", "-q", "--no-local", r.Directory, destination},
		{"-C", destination, "fetch", "-q", "origin", "legacy"},
		{"-C", destination, "checkout", "-q", "--detach", commitID},
	} {
		command := exec.Command("git", arguments...)
		command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if output, err := command.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %v: %s", strings.Join(arguments, " "), err, output)
		}
	}
	return nil
}
