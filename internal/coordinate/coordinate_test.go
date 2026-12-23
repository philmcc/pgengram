package coordinate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/agentstore"
	"github.com/philmcc/pgengram/internal/capture"
)

var testNow = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

func newTestBoard(t *testing.T) *Board {
	t.Helper()
	directory := filepath.Join(t.TempDir(), "configuration")
	store, err := agentstore.Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	board := Open(store, "git:test")
	board.Now = func() time.Time { return testNow }
	return board
}

func claudeSelf() Self {
	return Self{AgentKind: "claude-code", SessionID: "me", Branch: "main", DeviceAlias: "laptop", RepositoryRoot: "/work/app"}
}

func editEvent(agentKind, sessionID, branch, path string, at time.Time, otherPaths ...string) *capture.Event {
	detail := map[string]any{"file_path": path}
	if len(otherPaths) > 0 {
		detail["other_file_paths"] = otherPaths
	}
	return &capture.Event{AgentKind: agentKind, AgentSessionID: sessionID, EventKind: capture.KindToolSucceeded,
		ToolCategory: capture.CategoryEdit, OccurredAt: at, SourceBranch: branch, Detail: detail}
}

func mustRecordLocal(t *testing.T, board *Board, events ...*capture.Event) {
	t.Helper()
	for _, event := range events {
		if err := board.RecordLocal(event, "/work/app"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWarnBeforeEditStopsOnceThenLetsTheSameEditThrough(t *testing.T) {
	board := newTestBoard(t)
	mustRecordLocal(t, board, editEvent("codex", "other", "main", "login.go", testNow.Add(-3*time.Minute), "form.go"))
	warning := board.WarnBeforeEdit(claudeSelf(), []string{"login.go"})
	if !strings.Contains(warning, "login.go was edited 3 minutes ago by Codex") || !strings.Contains(warning, "Read the file again") {
		t.Fatalf("warning: %q", warning)
	}
	if again := board.WarnBeforeEdit(claudeSelf(), []string{"login.go"}); again != "" {
		t.Fatalf("the same edit was stopped twice: %q", again)
	}
	if other := board.WarnBeforeEdit(claudeSelf(), []string{"form.go"}); other == "" {
		t.Fatal("the second file of a patch must count too")
	}
	if none := board.WarnBeforeEdit(claudeSelf(), []string{"readme.md"}); none != "" {
		t.Fatalf("a file nobody edited: %q", none)
	}
	// A newer edit much later is worth a new warning.
	testLater := testNow.Add(15 * time.Minute)
	board.Now = func() time.Time { return testLater }
	mustRecordLocal(t, board, editEvent("codex", "other", "main", "login.go", testLater.Add(-time.Minute)))
	if board.WarnBeforeEdit(claudeSelf(), []string{"login.go"}) == "" {
		t.Fatal("a newer edit after ten minutes must warn again")
	}
}

func TestWarnBeforeEditIgnoresOwnOtherBranchEndedAndIdleSessions(t *testing.T) {
	board := newTestBoard(t)
	recent := testNow.Add(-2 * time.Minute)
	mustRecordLocal(t, board,
		editEvent("claude-code", "me", "main", "a.go", recent),
		editEvent("codex", "ended", "main", "a.go", recent),
		&capture.Event{AgentKind: "codex", AgentSessionID: "ended", EventKind: capture.KindSessionEnded, OccurredAt: recent.Add(time.Second)},
		editEvent("codex", "idle", "main", "a.go", testNow.Add(-40*time.Minute)))
	if warning := board.WarnBeforeEdit(claudeSelf(), []string{"a.go"}); warning != "" {
		t.Fatalf("nothing here is a clash: %q", warning)
	}
	if others := board.Others(claudeSelf()); len(others) != 0 {
		t.Fatalf("others: %+v", others)
	}
}

func TestSnapshotFromAnotherComputerIsMergedAndNamedAndWordedAsAMerge(t *testing.T) {
	board := newTestBoard(t)
	if err := board.SaveSnapshot(&pgengram.Activity{Sessions: []pgengram.ActiveSession{
		{AgentSessionID: "remote", AgentKind: "claude-code", PrincipalAlias: "desktop/claude-code", LastEventAt: testNow.Add(-time.Minute),
			SourceBranch: "main", LastRequest: "fix\nthe header", EditedFiles: []pgengram.EditedFile{{FilePath: "header.go", EditedAt: testNow.Add(-5 * time.Minute), SourceBranch: "main"}, {FilePath: "detached.go", EditedAt: testNow}}},
	}}); err != nil {
		t.Fatal(err)
	}
	note := board.Note(claudeSelf())
	if !strings.Contains(note, `another Claude Code session on desktop, asked: "fix the header"; edited detached.go, header.go`) {
		t.Fatalf("note: %q", note)
	}
	if again := board.Note(claudeSelf()); again != "" {
		t.Fatalf("an unchanged note was repeated: %q", again)
	}
	if warning := board.WarnBeforeEdit(claudeSelf(), []string{"header.go"}); !strings.Contains(warning, "on another computer") {
		t.Fatalf("warning: %q", warning)
	}
	mustRecordLocal(t, board, editEvent("codex", "local", "main", "x.go", testNow))
	if changed := board.Note(claudeSelf()); !strings.Contains(changed, "Codex; edited x.go") {
		t.Fatalf("a new session must be announced: %q", changed)
	}
}

func TestCorruptFilesSayNothingAndTheLogStaysBounded(t *testing.T) {
	board := newTestBoard(t)
	if err := os.MkdirAll(board.directory, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{board.snapshotPath(), board.localLogPath()} {
		if err := os.WriteFile(path, []byte("{not json\n\x00\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if board.Note(claudeSelf()) != "" || board.WarnBeforeEdit(claudeSelf(), []string{"a.go"}) != "" {
		t.Fatal("corrupt files must say nothing")
	}
	longPath := strings.Repeat("d/", 200) + "file.go"
	for range 1500 {
		mustRecordLocal(t, board, editEvent("codex", "other", "main", longPath, testNow))
	}
	info, err := os.Stat(board.localLogPath())
	if err != nil || info.Size() > maximumLocalLogBytes+1024 || info.Mode().Perm() != 0o600 {
		t.Fatalf("log: %v %v", info, err)
	}
	if len(board.Others(claudeSelf())) != 1 {
		t.Fatal("the log must stay readable after trimming")
	}
}

func TestAWarningThatCannotBeRememberedIsNotGiven(t *testing.T) {
	board := newTestBoard(t)
	mustRecordLocal(t, board, editEvent("codex", "other", "main", "a.go", testNow))
	if err := os.WriteFile(filepath.Join(board.directory, "told"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if warning := board.WarnBeforeEdit(claudeSelf(), []string{"a.go"}); warning != "" {
		t.Fatalf("this edit would be stopped forever: %q", warning)
	}
}

func TestEditsOfAnEndedSessionCountOnlyWhenNewerThanTheAskingSession(t *testing.T) {
	board := newTestBoard(t)
	end := func(sessionID string, at time.Time) *capture.Event {
		return &capture.Event{AgentKind: "codex", AgentSessionID: sessionID, EventKind: capture.KindSessionEnded, OccurredAt: at}
	}
	mustRecordLocal(t, board, editEvent("codex", "before", "main", "old.go", testNow.Add(-time.Minute)), end("before", testNow.Add(-30*time.Second)))
	if note := board.Note(claudeSelf()); note != "" { // this session begins now
		t.Fatalf("an ended session is not at work: %q", note)
	}
	later := testNow.Add(2 * time.Minute)
	board.Now = func() time.Time { return later }
	mustRecordLocal(t, board, editEvent("codex", "during", "main", "new.go", later.Add(-20*time.Second)), end("during", later.Add(-10*time.Second)))
	if warning := board.WarnBeforeEdit(claudeSelf(), []string{"old.go"}); warning != "" {
		t.Fatalf("edited before this session began: %q", warning)
	}
	if warning := board.WarnBeforeEdit(claudeSelf(), []string{"new.go"}); !strings.Contains(warning, "new.go was edited just now by Codex") {
		t.Fatalf("edited while this session was open: %q", warning)
	}
}

func TestOnlyTheSameWorkingCopyClashesWhateverTheBranch(t *testing.T) {
	board := newTestBoard(t)
	recent := testNow.Add(-time.Minute)
	// Two detached worktrees share the empty branch name but not the files.
	if err := board.RecordLocal(editEvent("codex", "worktree", "", "a.go", recent), "/work/app-2"); err != nil {
		t.Fatal(err)
	}
	self := claudeSelf()
	self.Branch = ""
	if warning := board.WarnBeforeEdit(self, []string{"a.go"}); warning != "" {
		t.Fatalf("another worktree: %q", warning)
	}
	if note := board.Note(self); !strings.Contains(note, "a.go") {
		t.Fatalf("it must still be mentioned: %q", note)
	}
	// The branch was switched in a shared folder: the file is still shared.
	mustRecordLocal(t, board, editEvent("codex", "shared", "main", "b.go", recent))
	self.Branch = "feature"
	if board.WarnBeforeEdit(self, []string{"b.go"}) == "" {
		t.Fatal("the same folder on a new branch must still clash")
	}
	// The database's copy of a local edit does not hide its checkout.
	if err := board.SaveSnapshot(&pgengram.Activity{Sessions: []pgengram.ActiveSession{{AgentSessionID: "third", AgentKind: "codex",
		PrincipalAlias: "laptop/codex", LastEventAt: recent, EditedFiles: []pgengram.EditedFile{{FilePath: "c.go", EditedAt: recent}}}}}); err != nil {
		t.Fatal(err)
	}
	mustRecordLocal(t, board, editEvent("codex", "third", "main", "c.go", recent))
	if board.WarnBeforeEdit(self, []string{"c.go"}) == "" {
		t.Fatal("an edit known from both sources must clash")
	}
}

func TestFilesOutsideTheRepositoryAreNeitherShownNorCompared(t *testing.T) {
	board := newTestBoard(t)
	mustRecordLocal(t, board, editEvent("codex", "other", "main", "~/…/README.md", testNow, "/tmp/x"))
	if warning := board.WarnBeforeEdit(claudeSelf(), []string{"~/…/README.md", "/tmp/x"}); warning != "" {
		t.Fatalf("shortened paths can be different files: %q", warning)
	}
	if note := board.Note(claudeSelf()); note == "" || strings.Contains(note, "/tmp/x") || strings.Contains(note, "README") {
		t.Fatalf("note: %q", note)
	}
}

func TestARefreshThatFailedIsNotTriedAgainAtOnce(t *testing.T) {
	board := newTestBoard(t)
	if !board.ShouldRefresh(time.Minute) || board.ShouldRefresh(time.Minute) {
		t.Fatal("want one attempt a minute")
	}
	board.Now = func() time.Time { return testNow.Add(2 * time.Minute) }
	if !board.ShouldRefresh(time.Minute) {
		t.Fatal("want another attempt later")
	}
}
