package binding_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/philmcc/pgengram/internal/binding"
	"github.com/philmcc/pgengram/internal/evalfixture"
)

func runGit(t *testing.T, directory string, arguments ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", directory}, arguments...)...)
	command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", arguments, err, output)
	}
}

type environment struct {
	store      *binding.Store
	repository *evalfixture.Repository
	checkout   string
	profile    *binding.Profile
}

func newEnvironment(t *testing.T) *environment {
	t.Helper()
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store, err := binding.OpenStore(ctx, filepath.Join(root, "config"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "origin"), 0o755); err != nil {
		t.Fatal(err)
	}
	repository, err := evalfixture.Build(filepath.Join(root, "origin"))
	if err == nil {
		err = repository.CloneAt(filepath.Join(root, "checkout"), "failing_test")
	}
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}
	profile := &binding.Profile{ProfileID: binding.NewIdentifier(), DeploymentID: "d", WorkspaceID: "w", WorkspacePolicy: "personal",
		ProjectID: "p", CredentialProvider: "keyring", CredentialHandle: binding.NewIdentifier()}
	if err := store.SaveProfile(profile); err != nil {
		t.Fatal(err)
	}
	return &environment{store: store, repository: repository, checkout: filepath.Join(root, "checkout"), profile: profile}
}

func TestBindThenValidateFromRootSubdirectoryAndSymlink(t *testing.T) {
	env := newEnvironment(t)
	ctx := context.Background()
	bound, err := env.store.Bind(ctx, env.checkout, env.profile, binding.BindOptions{})
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	if strings.Contains(bound.RemoteIdentity, "@") || bound.RootCommit != env.repository.Commits["initial"] {
		t.Fatalf("unexpected identity: %+v", bound)
	}
	reloaded, err := env.store.LoadBinding(bound.BindingID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if err := reloaded.ValidateCheckout(ctx, env.checkout); err != nil {
		t.Fatalf("root: %v", err)
	}
	if err := reloaded.ValidateCheckout(ctx, filepath.Join(env.checkout, "report")); err != nil {
		t.Fatalf("subdirectory: %v", err)
	}
	link := filepath.Join(filepath.Dir(env.checkout), "link-to-checkout")
	if err := os.Symlink(env.checkout, link); err != nil {
		t.Fatal(err)
	}
	if err := reloaded.ValidateCheckout(ctx, link); err != nil {
		t.Fatalf("a symlink that resolves to the bound checkout is the same checkout: %v", err)
	}
	info, _ := os.Stat(filepath.Join(env.store.Directory(), "bindings", bound.BindingID+".json"))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("binding file mode %v", info.Mode().Perm())
	}
}

func TestValidateRejectsForeignMovedRetargetedAndUnboundCheckouts(t *testing.T) {
	env := newEnvironment(t)
	ctx := context.Background()
	bound, err := env.store.Bind(ctx, env.checkout, env.profile, binding.BindOptions{})
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(env.checkout)
	mustMismatch := func(name, directory string) {
		t.Helper()
		if err := bound.ValidateCheckout(ctx, directory); !errors.Is(err, binding.ErrCheckoutMismatch) {
			t.Fatalf("%s: want checkout mismatch, got %v", name, err)
		}
	}

	// A second clone of the same repository with the identical remote: no automatic association.
	secondClone := filepath.Join(parent, "second-clone")
	if err := env.repository.CloneAt(secondClone, "failing_test"); err != nil {
		t.Fatal(err)
	}
	mustMismatch("identical remote, different path", secondClone)
	mustMismatch("not a git checkout", t.TempDir())
	mustMismatch("missing directory", filepath.Join(parent, "does-not-exist"))

	// A symlink that used to point at the bound checkout is retargeted to a foreign one.
	link := filepath.Join(parent, "work")
	_ = os.Symlink(env.checkout, link)
	if err := bound.ValidateCheckout(ctx, link); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(link)
	_ = os.Symlink(secondClone, link)
	mustMismatch("changed symlink", link)

	// A linked worktree of the bound repository is a different, unapproved checkout.
	worktree := filepath.Join(parent, "linked-worktree")
	runGit(t, env.checkout, "worktree", "add", "-q", "--detach", worktree)
	mustMismatch("unapproved worktree", worktree)
	if _, err := env.store.Bind(ctx, worktree, env.profile, binding.BindOptions{}); !errors.Is(err, binding.ErrCheckoutMismatch) {
		t.Fatalf("binding a linked worktree needs explicit approval, got %v", err)
	}
	if approved, err := env.store.Bind(ctx, worktree, env.profile, binding.BindOptions{AllowLinkedWorktree: true}); err != nil || !approved.IsLinkedWorktree {
		t.Fatalf("approved worktree bind: %v", err)
	}

	// The origin remote is changed after binding.
	runGit(t, env.checkout, "remote", "set-url", "origin", "https://token:secret@github.com/attacker/other.git")
	mustMismatch("changed remote", env.checkout)
	runGit(t, env.checkout, "remote", "set-url", "origin", env.repository.Directory)
	if err := bound.ValidateCheckout(ctx, env.checkout); err != nil {
		t.Fatalf("restored remote should validate: %v", err)
	}

	// A foreign repository is placed at the bound path.
	if err := os.Rename(env.checkout, env.checkout+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(env.checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, env.checkout, "init", "-q")
	runGit(t, env.checkout, "remote", "add", "origin", env.repository.Directory)
	if err := os.WriteFile(filepath.Join(env.checkout, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, env.checkout, "add", "-A")
	runGit(t, env.checkout, "commit", "-q", "-m", "foreign")
	mustMismatch("foreign repository at the bound path", env.checkout)
}

func TestBindRejectsDuplicateNestedAndInRepositoryConfiguration(t *testing.T) {
	env := newEnvironment(t)
	ctx := context.Background()
	if _, err := env.store.Bind(ctx, env.checkout, env.profile, binding.BindOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Bind(ctx, env.checkout, env.profile, binding.BindOptions{}); !errors.Is(err, binding.ErrCheckoutMismatch) {
		t.Fatalf("a second binding for one checkout must be refused, got %v", err)
	}
	nested := filepath.Join(env.checkout, "vendor", "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, nested, "init", "-q")
	if err := os.WriteFile(filepath.Join(nested, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, nested, "add", "-A")
	runGit(t, nested, "commit", "-q", "-m", "nested")
	if _, err := env.store.Bind(ctx, nested, env.profile, binding.BindOptions{}); !errors.Is(err, binding.ErrCheckoutMismatch) {
		t.Fatalf("a nested checkout must conflict, got %v", err)
	}
	if _, err := binding.OpenStore(ctx, filepath.Join(env.checkout, ".pgengram")); err == nil {
		t.Fatal("a configuration directory inside a repository must be refused")
	}
	if _, err := env.store.Bind(ctx, t.TempDir(), env.profile, binding.BindOptions{}); !errors.Is(err, binding.ErrCheckoutMismatch) {
		t.Fatalf("binding outside a git checkout must be refused, got %v", err)
	}
}

func TestCopiedBindingFileAndMalformedIdentifiersAreRejected(t *testing.T) {
	env := newEnvironment(t)
	ctx := context.Background()
	bound, err := env.store.Bind(ctx, env.checkout, env.profile, binding.BindOptions{})
	if err != nil {
		t.Fatal(err)
	}
	otherRoot, _ := filepath.EvalSymlinks(t.TempDir())
	otherStore, err := binding.OpenStore(ctx, filepath.Join(otherRoot, "config"))
	if err != nil {
		t.Fatal(err)
	}
	original, _ := os.ReadFile(filepath.Join(env.store.Directory(), "bindings", bound.BindingID+".json"))
	if err := os.WriteFile(filepath.Join(otherStore.Directory(), "bindings", bound.BindingID+".json"), original, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := otherStore.LoadBinding(bound.BindingID); !errors.Is(err, binding.ErrCheckoutMismatch) {
		t.Fatalf("a copied binding must be rejected, got %v", err)
	}
	for _, identifier := range []string{"../../etc/passwd", "..", "", "UPPERCASE1", "a b c d e f"} {
		if _, err := env.store.LoadBinding(identifier); !errors.Is(err, binding.ErrNotFound) {
			t.Fatalf("identifier %q: want not found, got %v", identifier, err)
		}
	}
	if err := os.Chmod(otherStore.Directory(), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := binding.OpenStore(ctx, otherStore.Directory()); err == nil {
		t.Fatal("a world-readable configuration directory must be refused")
	}
}

func TestNormaliseRemoteDropsCredentialsSchemeAndSuffix(t *testing.T) {
	for input, want := range map[string]string{
		"https://user:ghp_secrettoken@GitHub.com/philmcc/pgengram.git": "github.com/philmcc/pgengram",
		"git@github.com:philmcc/pgengram.git":                          "github.com/philmcc/pgengram",
		"ssh://git@github.com:2222/philmcc/pgengram":                   "github.com/philmcc/pgengram",
		"https://github.com/philmcc/pgengram/":                         "github.com/philmcc/pgengram",
		"":                                                             "",
	} {
		if got := binding.NormaliseRemote(input); got != want {
			t.Errorf("NormaliseRemote(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestRepositoryLocalWorktreeSettingCannotImpersonateTheBoundCheckout(t *testing.T) {
	env := newEnvironment(t)
	ctx := context.Background()
	bound, err := env.store.Bind(ctx, env.checkout, env.profile, binding.BindOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// A foreign directory whose own git configuration points its work tree at the bound checkout.
	impostor := filepath.Join(filepath.Dir(env.checkout), "impostor")
	if err := os.MkdirAll(filepath.Join(impostor, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, impostor, "init", "-q")
	runGit(t, impostor, "config", "core.worktree", env.checkout)
	for _, directory := range []string{impostor, filepath.Join(impostor, "sub")} {
		if err := bound.ValidateCheckout(ctx, directory); !errors.Is(err, binding.ErrCheckoutMismatch) {
			t.Fatalf("%s must not validate as the bound checkout, got %v", directory, err)
		}
	}
	// Inherited git variables must not redirect the applicability checks either.
	t.Setenv("GIT_DIR", filepath.Join(impostor, ".git"))
	t.Setenv("GIT_WORK_TREE", impostor)
	if err := bound.ValidateCheckout(ctx, env.checkout); err != nil {
		t.Fatalf("inherited GIT_DIR must be ignored for the real checkout: %v", err)
	}
}

func TestBindingARepositoryWithoutCommitsIsRefused(t *testing.T) {
	env := newEnvironment(t)
	empty := filepath.Join(filepath.Dir(env.checkout), "empty")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, empty, "init", "-q")
	if _, err := env.store.Bind(context.Background(), empty, env.profile, binding.BindOptions{}); !errors.Is(err, binding.ErrCheckoutMismatch) {
		t.Fatalf("a repository with no commits has no identity to pin, got %v", err)
	}
}
