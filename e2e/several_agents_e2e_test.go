package e2e_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func codexPayload(sessionID, checkout, eventName string, extra map[string]any) map[string]any {
	return claudePayload(sessionID, checkout, eventName, extra)
}

func TestTwoAgentsInOneProjectAreToldAboutEachOtherAndStoppedOnce(t *testing.T) {
	w, owner := newWorld(t)
	w.admin(owner, "init")
	workspaceID := w.admin(owner, "workspace", "create", "--name", "personal", "--policy", "personal")["workspace_id"].(string)
	deviceID := w.admin(owner, "device", "register", "--workspace", workspaceID, "--alias", "laptop")["device_id"].(string)
	laptop := w.newMachine("laptop")
	w.installAgents(owner, laptop, workspaceID, deviceID, "claude-code,codex")
	laptop.newCheckout("https://git.example.invalid/acme/reports.git")
	gitIn(t, laptop.checkout, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "first")

	claudeEdit := map[string]any{"tool_name": "Edit", "tool_input": map[string]any{"file_path": filepath.Join(laptop.checkout, "login.go"), "old_string": "a", "new_string": "b"}}
	notice := func(eventName string, extra map[string]any) string {
		output, exitCode := laptop.hook(laptop.checkout, claudePayload("claude-1", laptop.checkout, eventName, extra), "notice", "--agent", "claude-code", "--managed-by", "pgengram")
		if exitCode != 0 {
			t.Fatalf("notice exited %d", exitCode)
		}
		return output
	}
	recordCodex := func(eventName string, extra map[string]any) {
		if output, exitCode := laptop.hook(laptop.checkout, codexPayload("codex-1", laptop.checkout, eventName, extra), "record", "--agent", "codex"); exitCode != 0 || output != "" {
			t.Fatalf("record: %d %q", exitCode, output)
		}
	}
	if alone := notice("UserPromptSubmit", map[string]any{"prompt": "hello"}); alone != "" {
		t.Fatalf("nobody else is here: %q", alone)
	}
	recordCodex("UserPromptSubmit", map[string]any{"prompt": "Build the login page"})
	recordCodex("PostToolUse", map[string]any{"tool_name": "apply_patch", "tool_use_id": "p1",
		"tool_input":    map[string]any{"command": "*** Begin Patch\n*** Add File: form.go\n+x\n*** Update File: login.go\n@@\n-a\n+b\n*** End Patch"},
		"tool_response": "Exit code: 0\nSuccess"})

	// Known at once, before anything is sent to the database.
	note := notice("UserPromptSubmit", map[string]any{"prompt": "continue"})
	for _, want := range []string{"Codex", "Build the login page", "login.go", "form.go"} {
		if !strings.Contains(note, want) {
			t.Errorf("note lacks %q: %s", want, note)
		}
	}
	started := time.Now()
	stopped := notice("PreToolUse", claudeEdit)
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Errorf("the check before an edit took %s", elapsed)
	}
	var decision struct {
		HookSpecificOutput struct{ HookEventName, PermissionDecision, PermissionDecisionReason string }
	}
	if err := json.Unmarshal([]byte(stopped), &decision); err != nil || decision.HookSpecificOutput.PermissionDecision != "deny" ||
		!strings.Contains(decision.HookSpecificOutput.PermissionDecisionReason, "login.go was edited just now by Codex") {
		t.Fatalf("stop: %v %s", err, stopped)
	}
	if again := notice("PreToolUse", claudeEdit); again != "" {
		t.Fatalf("the same edit was stopped twice: %s", again)
	}

	// Another computer hears of it through the database, and at session start.
	laptop.mustRun(w.root, "flush")
	desktopDevice := w.admin(owner, "device", "register", "--workspace", workspaceID, "--alias", "desktop")["device_id"].(string)
	desktop := w.newMachine("desktop")
	w.installAgents(owner, desktop, workspaceID, desktopDevice, "claude-code")
	desktop.newCheckout("https://git.example.invalid/acme/reports.git")
	gitIn(t, desktop.checkout, "pull", "-q", laptop.checkout, "main")
	briefed, _ := desktop.hook(desktop.checkout, claudePayload("desktop-1", desktop.checkout, "SessionStart", nil), "brief", "--agent", "claude-code")
	if !strings.Contains(briefed, "Codex on laptop") || !strings.Contains(briefed, "login.go") {
		captureLog, _ := os.ReadFile(filepath.Join(desktop.configDir, "capture", "capture.log"))
		t.Fatalf("the other computer's briefing: %q\ncapture log: %s", briefed, captureLog)
	}

	// Cross-project tools: refused until the owner allows them.
	other := filepath.Join(w.root, "laptop", "work", "website")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, other, "init", "-q", "-b", "main")
	laptop.checkout = other
	fromWebsite, err := laptop.tryStartAutomaticAgent("claude-code")
	if err != nil {
		t.Fatal(err)
	}
	if refused, isError := fromWebsite.call("list_projects", map[string]any{}); !isError {
		t.Fatalf("off by default: %v", refused)
	}
	if allowed := w.admin(owner, "workspace", "cross-project", "--workspace", workspaceID, "--on"); allowed["cross_project_reads"] != true {
		t.Fatalf("switch: %v", allowed)
	}
	listed, _ := json.Marshal(fromWebsite.must("list_projects", map[string]any{}))
	if !strings.Contains(string(listed), "Build the login page") || !strings.Contains(string(listed), "laptop/codex") {
		t.Fatalf("list_projects: %s", listed)
	}
	fromWebsite.must("record_claim", map[string]any{"request_id": newRequestID(), "kind": "decision", "subject": map[string]any{"kind": "repo", "key": "website"},
		"predicate": "colour scheme", "summary": "The website uses the teal palette", "status": "proposed"})
	found, _ := json.Marshal(fromWebsite.must("search_projects", map[string]any{"query": "teal palette"}))
	if !strings.Contains(string(found), "The website uses the teal palette") || !strings.Contains(string(found), `"project_title"`) {
		t.Fatalf("search_projects: %s", found)
	}

	// A paused computer says nothing.
	laptop.mustRun(w.root, "pause")
	if paused, _ := laptop.hook(laptop.checkout, claudePayload("claude-2", other, "UserPromptSubmit", nil), "notice", "--agent", "claude-code"); paused != "" {
		t.Fatalf("paused: %q", paused)
	}
}
