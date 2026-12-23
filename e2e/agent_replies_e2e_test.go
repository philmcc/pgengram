package e2e_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// TestAntigravityAndGrokAreBriefedAndStoppedInTheirOwnFormat runs the hooks
// of the agents that read JSON, against a real database.
func TestAntigravityAndGrokAreBriefedAndStoppedInTheirOwnFormat(t *testing.T) {
	w, owner := newWorld(t)
	w.admin(owner, "init")
	workspaceID := w.admin(owner, "workspace", "create", "--name", "personal", "--policy", "personal")["workspace_id"].(string)
	deviceID := w.admin(owner, "device", "register", "--workspace", workspaceID, "--alias", "laptop")["device_id"].(string)
	laptop := w.newMachine("laptop")
	w.installAgents(owner, laptop, workspaceID, deviceID, "claude-code,antigravity,grok,opencode")
	laptop.newCheckout("https://git.example.invalid/acme/reports.git")
	gitIn(t, laptop.checkout, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "first")
	editedFile := filepath.Join(laptop.checkout, "login.go")

	run := func(subcommand, agentKind string, payload map[string]any) map[string]any {
		t.Helper()
		output, exitCode := laptop.hook(w.root, payload, subcommand, "--agent", agentKind, "--managed-by", "pgengram")
		reply := map[string]any{}
		if err := json.Unmarshal([]byte(output), &reply); err != nil || exitCode != 0 {
			t.Fatalf("%s %s: exit %d, not a JSON object: %q", subcommand, agentKind, exitCode, output)
		}
		return reply
	}
	antigravity := func(session, eventName string, extra map[string]any) map[string]any {
		payload := map[string]any{"conversationId": session, "rootConversationId": session, "workspacePaths": []string{laptop.checkout}, "cwd": laptop.checkout, "hookEventName": eventName}
		for key, value := range extra {
			payload[key] = value
		}
		return payload
	}
	grok := func(session, eventName string, extra map[string]any) map[string]any {
		payload := map[string]any{"conversation_id": session, "session_id": session, "workspace_roots": []string{laptop.checkout}, "cursor_version": "3.35.19",
			"user_email": "someone@example.invalid", "hook_event_name": eventName}
		for key, value := range extra {
			payload[key] = value
		}
		return payload
	}

	// Nothing recorded yet: an empty briefing is an empty object.
	if reply := run("brief", "antigravity", antigravity("a1", "SessionStart", nil)); len(reply) != 0 {
		t.Fatalf("first briefing: %v", reply)
	}
	run("record", "antigravity", antigravity("a1", "SessionStart", nil))
	for invocation := 0; invocation < 3; invocation++ {
		run("record", "antigravity", antigravity("a1", "PreInvocation", map[string]any{"invocationNum": invocation, "lastUserInput": "Build the login page"}))
	}
	run("record", "antigravity", antigravity("a1", "PostToolUse", map[string]any{"toolCall": map[string]any{"id": "1", "name": "edit_file",
		"args": map[string]any{"Path": editedFile, "Target": "a", "Replacement": "b"}}}))

	// Grok is about to edit the same file, and is stopped once.
	edit := grok("g1", "preToolUse", map[string]any{"tool_name": "Write", "tool_input": map[string]any{"file_path": editedFile, "content": "x"}})
	stopped := run("notice", "grok", edit)
	if reason, _ := stopped["agent_message"].(string); stopped["permission"] != "deny" || !strings.Contains(reason, "login.go was edited just now by Antigravity") {
		t.Fatalf("stop: %v", stopped)
	}
	if again := run("notice", "grok", edit); again["permission"] != "allow" {
		t.Fatalf("the same edit again: %v", again)
	}

	laptop.mustRun(w.root, "flush")
	briefed := run("brief", "grok", grok("g1", "sessionStart", nil))
	if text, _ := briefed["additional_context"].(string); !strings.Contains(text, "Build the login page") {
		t.Fatalf("Grok's briefing: %v", briefed)
	}

	// Grok also runs Claude Code's hooks: they must keep quiet.
	for _, subcommand := range []string{"record", "brief", "notice"} {
		if output, exitCode := laptop.hook(laptop.checkout, grok("g1", "UserPromptSubmit", map[string]any{"prompt": "hello"}), subcommand, "--agent", "claude-code"); output != "" || exitCode != 0 {
			t.Fatalf("claude-code %s for Grok: %d %q", subcommand, exitCode, output)
		}
	}
	run("record", "grok", grok("g1", "sessionStart", nil))
	run("record", "grok", grok("g1", "beforeSubmitPrompt", map[string]any{"prompt": "Style the login page"}))
	run("record", "grok", grok("g1", "afterAgentResponse", map[string]any{"text": "Shall I use the teal palette?"}))
	run("record", "grok", grok("g1", "stop", map[string]any{"status": "completed"}))

	// Antigravity hears of Grok with its next prompt, once.
	prompt := antigravity("a1", "PreInvocation", map[string]any{"invocationNum": 0, "lastUserInput": "Go on"})
	told, _ := json.Marshal(run("notice", "antigravity", prompt))
	if !strings.Contains(string(told), "injectSteps") || !strings.Contains(string(told), "Grok Build") {
		t.Fatalf("note: %s", told)
	}
	if again := run("notice", "antigravity", prompt); len(again) != 0 {
		t.Fatalf("the same note again: %v", again)
	}

	laptop.mustRun(w.root, "flush")
	sessions := asList(laptop.mustRun(laptop.checkout, "sessions")["sessions"])
	if len(sessions) != 2 {
		t.Fatalf("want one session of each agent, got %v", sessions)
	}
	for _, listed := range sessions {
		header := asMap(t, listed, "session")
		detail, _ := json.Marshal(laptop.mustRun(laptop.checkout, "sessions", "--session", header["session_id"].(string)))
		if header["event_count"].(float64) != 3 || strings.Contains(string(detail), "example.invalid\"") {
			t.Errorf("%s: %s", header["agent_kind"], detail)
		}
		if header["agent_kind"] == "grok" && !strings.Contains(string(detail), "teal palette") {
			t.Errorf("Grok's closing message is missing: %s", detail)
		}
	}
	briefed = run("brief", "antigravity", antigravity("a2", "SessionStart", nil))
	encoded, _ := json.Marshal(briefed["injectSteps"])
	if !strings.Contains(string(encoded), `"systemMessage":{"systemMessage":`) || !strings.Contains(string(encoded), "login page") {
		t.Fatalf("Antigravity's briefing: %s", encoded)
	}
	if doctor := laptop.mustRun(w.root, "doctor"); doctor["healthy"] != true {
		encodedDoctor, _ := json.Marshal(doctor)
		t.Errorf("doctor: %s", encodedDoctor)
	}
}
