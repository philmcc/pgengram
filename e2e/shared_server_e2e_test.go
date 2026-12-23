package e2e_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestOneServerForAnAppReachesOnlyTheFoldersItsAgentWorksIn covers agents
// that start one server for the whole app, in a folder of their own.
func TestOneServerForAnAppReachesOnlyTheFoldersItsAgentWorksIn(t *testing.T) {
	w, owner := newWorld(t)
	w.admin(owner, "init")
	workspaceID := w.admin(owner, "workspace", "create", "--name", "personal", "--policy", "personal")["workspace_id"].(string)
	deviceID := w.admin(owner, "device", "register", "--workspace", workspaceID, "--alias", "laptop")["device_id"].(string)
	laptop := w.newMachine("laptop")
	w.installAgents(owner, laptop, workspaceID, deviceID, "claude-code,grok")
	laptop.newCheckout("https://git.example.invalid/acme/reports.git")
	gitIn(t, laptop.checkout, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "first")
	other := filepath.Join(w.root, "laptop", "work", "website")
	subfolder := filepath.Join(laptop.checkout, "internal")
	for _, directory := range []string{other, subfolder} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, other, "init", "-q", "-b", "main")

	// The app starts the server before any project is open.
	appFolder := filepath.Join(w.root, "laptop", "home", ".grok")
	server, err := laptop.tryStartAgentWith("grok", appFolder, "mcp", "--stdio", "--auto", "--agent", "grok")
	if err != nil {
		t.Fatal(err)
	}
	refused := func(why, folder string) {
		t.Helper()
		result, isError := server.call("get_briefing", map[string]any{"project_folder": folder})
		if encoded, _ := json.Marshal(result); !isError || !strings.Contains(string(encoded), "folder_not_open") {
			t.Fatalf("%s: %v %s", why, isError, encoded)
		}
	}
	refused("no session yet", laptop.checkout)
	// Claude Code works in the other project; that does not open it to Grok.
	laptop.hook(other, claudePayload("c1", other, "UserPromptSubmit", map[string]any{"prompt": "Secret plan of the website"}), "record", "--agent", "claude-code")
	laptop.hook(appFolder, map[string]any{"conversation_id": "g1", "cursor_version": "3.35.19", "workspace_roots": []string{laptop.checkout},
		"hook_event_name": "beforeSubmitPrompt", "prompt": "Fix the report"}, "record", "--agent", "grok")
	refused("only another agent works there", other)
	refused("the app's own folder", appFolder)
	refused("a relative path", "reports")

	briefing := server.must("get_briefing", map[string]any{"project_folder": laptop.checkout})
	if briefing["project_title"] != "reports" {
		t.Fatalf("briefing: %v", briefing)
	}
	server.must("leave_handover", map[string]any{"project_folder": subfolder, "title": "Report totals", "observed": "The totals are off by one",
		"next_step": "Fix the loop in totals.go"})

	// The handover is in the project, for the next agent there.
	claude, err := laptop.tryStartAutomaticAgent("claude-code")
	if err != nil {
		t.Fatal(err)
	}
	if resumed, _ := json.Marshal(claude.must("resume_work", map[string]any{"query": "Report totals"})); !strings.Contains(string(resumed), "Report totals") {
		t.Fatalf("resume_work: %s", resumed)
	}
	// Starting the server made no project of the app's folder.
	w.admin(owner, "workspace", "cross-project", "--workspace", workspaceID, "--on")
	if listed, _ := json.Marshal(claude.must("list_projects", map[string]any{})); strings.Contains(string(listed), ".grok") || !strings.Contains(string(listed), "reports") {
		t.Fatalf("projects: %s", listed)
	}
}
