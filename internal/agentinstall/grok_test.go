package agentinstall

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeHomeFile(t *testing.T, options Options, relativePath, content string) string {
	t.Helper()
	path := filepath.Join(options.HomeDirectory, relativePath)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGrok_InstallKeepsOtherHooksIsIdempotentAndUninstallRestoresTheBytes(t *testing.T) {
	options := newTestOptions(t)
	const hooksBefore = `{
  "version": 1,
  "hooks": {
    "postToolUse": [
      {
        "command": "./other.sh"
      }
    ]
  }
}
`
	const serversBefore = `{
  "mcpServers": {
    "other": {
      "command": "other"
    }
  }
}
`
	hooksPath := writeHomeFile(t, options, ".cursor/hooks.json", hooksBefore)
	serversPath := writeHomeFile(t, options, ".cursor/mcp.json", serversBefore)
	mustApply(t, mustPlanInstall(t, "grok", options), options)

	installed := string(mustReadFile(t, hooksPath))
	for _, expected := range []string{"./other.sh", "record --agent grok", "brief --agent grok", "notice --agent grok", `"matcher": "Write|StrReplace|ApplyPatch|Delete"`,
		"beforeSubmitPrompt", "afterAgentResponse", "postToolUseFailure"} {
		if !strings.Contains(installed, expected) {
			t.Errorf("hooks.json lacks %q", expected)
		}
	}
	status, err := Inspect("grok", options)
	if err != nil || !status.HooksInstalled || !status.MCPInstalled || !status.InstructionsInstalled || len(status.Problems) != 0 {
		t.Fatalf("status: %+v %v", status, err)
	}
	if again := mustPlanInstall(t, "grok", options); len(again.Changes) != 0 {
		t.Fatalf("a second install changes %d files", len(again.Changes))
	}
	mustApply(t, mustPlanUninstall(t, "grok", options), options)
	if got := string(mustReadFile(t, hooksPath)); got != hooksBefore {
		t.Errorf("hooks.json after uninstall:\n%s", got)
	}
	if got := string(mustReadFile(t, serversPath)); got != serversBefore {
		t.Errorf("mcp.json after uninstall:\n%s", got)
	}
}

func TestGrok_InstallOnAnEmptyHomeCreatesTwoFilesAndUninstallRemovesThem(t *testing.T) {
	options := newTestOptions(t)
	plan := mustPlanInstall(t, "grok", options)
	if len(plan.Changes) != 2 {
		t.Fatalf("%d changes, want hooks.json and mcp.json", len(plan.Changes))
	}
	mustApply(t, plan, options)
	mustApply(t, mustPlanUninstall(t, "grok", options), options)
	for _, change := range plan.Changes {
		if _, err := os.Stat(change.Path); !os.IsNotExist(err) {
			t.Errorf("%s is still there", change.Path)
		}
	}
}

func TestGrok_StatusReportsAndInstallRepairsAnEditedEntry(t *testing.T) {
	options := newTestOptions(t)
	mustApply(t, mustPlanInstall(t, "grok", options), options)
	hooksPath := filepath.Join(options.HomeDirectory, ".cursor/hooks.json")
	wanted := string(mustReadFile(t, hooksPath))
	writeHomeFile(t, options, ".cursor/hooks.json", strings.Replace(wanted, "Write|StrReplace", "Write", 1))
	if status, err := Inspect("grok", options); err != nil || len(status.Problems) != 1 {
		t.Fatalf("status: %+v %v", status, err)
	}
	mustApply(t, mustPlanInstall(t, "grok", options), options)
	if got := string(mustReadFile(t, hooksPath)); strings.Count(got, "notice --agent grok") != 1 || !strings.Contains(got, "Write|StrReplace") {
		t.Fatalf("not repaired:\n%s", got)
	}
}

func TestOpenCode_InstallDoesNotSwitchOffTheClaudeInstructionsItFallsBackTo(t *testing.T) {
	options := newTestOptions(t)
	writeHomeFile(t, options, ".claude/CLAUDE.md", "my rules\n")
	instructionsPath := filepath.Join(options.HomeDirectory, ".config/opencode/AGENTS.md")
	plan := mustPlanInstall(t, "opencode", options)
	mustApply(t, plan, options)
	if _, err := os.Stat(instructionsPath); !os.IsNotExist(err) {
		t.Fatal("AGENTS.md was created, which hides ~/.claude/CLAUDE.md from OpenCode")
	}
	if !strings.Contains(strings.Join(plan.Notes, "\n"), "CLAUDE.md") {
		t.Errorf("the plan does not say why: %v", plan.Notes)
	}
	if status, err := Inspect("opencode", options); err != nil || !status.InstructionsInstalled || len(status.Problems) != 0 {
		t.Fatalf("status: %+v %v", status, err)
	}

	// A person who has an AGENTS.md does not depend on the fallback.
	writeHomeFile(t, options, ".config/opencode/AGENTS.md", "my OpenCode rules\n")
	mustApply(t, mustPlanInstall(t, "opencode", options), options)
	if got := string(mustReadFile(t, instructionsPath)); !strings.Contains(got, "my OpenCode rules") || !strings.Contains(got, "pgengram:start") {
		t.Fatalf("AGENTS.md: %s", got)
	}
}
