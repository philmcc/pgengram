package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStableExecutablePathPrefersALinkToTheSameFileOnly(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "")
	installed := filepath.Join(home, "versions", "1.2", "pgengram")
	other := filepath.Join(home, "other", "pgengram")
	link := filepath.Join(home, ".local", "bin", "pgengram")
	for _, path := range []string{installed, other, link} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{installed, other} {
		if err := os.WriteFile(path, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(installed, link); err != nil {
		t.Fatal(err)
	}
	if got := stableExecutablePath(installed, home); got != link {
		t.Errorf("got %s, want the link", got)
	}
	if got := stableExecutablePath(other, home); got != other {
		t.Errorf("a link to another file must not be used: %s", got)
	}
}
