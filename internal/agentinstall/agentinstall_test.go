package agentinstall

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// agentTestFixture describes, for one agent, where its three managed files
// live under the home directory and what realistic pre-existing content looks
// like.
type agentTestFixture struct {
	agentKind                     string
	configurationDirectory        string
	hooksOrPluginRelativePath     string
	mcpRelativePath               string
	instructionsRelativePath      string
	preExistingHooksContent       string // empty when the file is wholly ours (OpenCode plugin)
	preExistingMCPContent         string
	hooksFileIsJSON               bool
	mcpFileIsJSON                 bool
	eventNameToRemoveForInspect   string
	textExpectedInPreExistingMCP  string
	textExpectedInPreExistingHook string
}

const preExistingInstructionsContent = "# My rules\n\nAlways write tests first.\n"

const preExistingStandardHooksContent = `{
  "model": "some-model",
  "hooks": {
    "PostToolUse": [
      {
        "matcher": "Bash",
        "hooks": [
          {
            "type": "command",
            "command": "echo existing-hook"
          }
        ]
      }
    ],
    "Notification": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "say done"
          }
        ]
      }
    ]
  },
  "unicode": "caf\u00e9 <b> & é",
  "number": 1.50
}
`

func allAgentTestFixtures() []agentTestFixture {
	return []agentTestFixture{
		{
			agentKind:                 "claude-code",
			configurationDirectory:    ".claude",
			hooksOrPluginRelativePath: ".claude/settings.json",
			mcpRelativePath:           ".claude.json",
			instructionsRelativePath:  ".claude/CLAUDE.md",
			preExistingHooksContent:   preExistingStandardHooksContent,
			preExistingMCPContent: `{
  "numStartups": 12,
  "mcpServers": {
    "other-server": {
      "type": "stdio",
      "command": "npx",
      "args": [
        "-y",
        "other"
      ]
    }
  },
  "projects": {
    "/work": {
      "mcpServers": {}
    }
  }
}
`,
			hooksFileIsJSON:               true,
			mcpFileIsJSON:                 true,
			eventNameToRemoveForInspect:   "Stop",
			textExpectedInPreExistingMCP:  "other-server",
			textExpectedInPreExistingHook: "echo existing-hook",
		},
		{
			agentKind:                 "codex",
			configurationDirectory:    ".codex",
			hooksOrPluginRelativePath: ".codex/hooks.json",
			mcpRelativePath:           ".codex/config.toml",
			instructionsRelativePath:  ".codex/AGENTS.md",
			preExistingHooksContent:   preExistingStandardHooksContent,
			preExistingMCPContent: `model = "gpt-5"

[mcp_servers.other]
command = "npx"
args = ["-y", "other"]
`,
			hooksFileIsJSON:               true,
			mcpFileIsJSON:                 false,
			eventNameToRemoveForInspect:   "Stop",
			textExpectedInPreExistingMCP:  "[mcp_servers.other]",
			textExpectedInPreExistingHook: "echo existing-hook",
		},
		{
			agentKind:                 "antigravity",
			configurationDirectory:    ".gemini/config",
			hooksOrPluginRelativePath: ".gemini/config/hooks.json",
			mcpRelativePath:           ".gemini/config/mcp_config.json",
			instructionsRelativePath:  ".gemini/AGENTS.md",
			preExistingHooksContent: `{
  "my-linter-hook": {
    "PostToolUse": [
      {
        "matcher": "run_command",
        "hooks": [
          {
            "type": "command",
            "command": "echo existing-hook",
            "timeout": 10
          }
        ]
      }
    ]
  }
}
`,
			preExistingMCPContent: `{
  "mcpServers": {
    "other-server": {
      "command": "node",
      "args": [
        "/usr/local/bin/other.js"
      ]
    }
  }
}
`,
			hooksFileIsJSON:               true,
			mcpFileIsJSON:                 true,
			eventNameToRemoveForInspect:   "Stop",
			textExpectedInPreExistingMCP:  "other-server",
			textExpectedInPreExistingHook: "echo existing-hook",
		},
		{
			agentKind:                 "opencode",
			configurationDirectory:    ".config/opencode",
			hooksOrPluginRelativePath: ".config/opencode/plugins/pgengram.ts",
			mcpRelativePath:           ".config/opencode/opencode.json",
			instructionsRelativePath:  ".config/opencode/AGENTS.md",
			preExistingMCPContent: `{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "servers": {
      "other-server": {
        "type": "local",
        "command": [
          "npx",
          "-y",
          "other"
        ]
      }
    }
  }
}
`,
			hooksFileIsJSON:              false,
			mcpFileIsJSON:                true,
			textExpectedInPreExistingMCP: "other-server",
		},
	}
}

const testExecutablePath = "/opt/pgengram/bin/pgengram"

func fixedTestTime() time.Time {
	return time.Date(2026, 12, 22, 10, 30, 45, 0, time.FixedZone("plus-two", 2*60*60))
}

func newTestOptions(t *testing.T) Options {
	t.Helper()
	return Options{HomeDirectory: t.TempDir(), ExecutablePath: testExecutablePath, Now: fixedTestTime}
}

func (fixture agentTestFixture) absolutePaths(options Options) []string {
	return []string{
		filepath.Join(options.HomeDirectory, fixture.hooksOrPluginRelativePath),
		filepath.Join(options.HomeDirectory, fixture.mcpRelativePath),
		filepath.Join(options.HomeDirectory, fixture.instructionsRelativePath),
	}
}

// writePreExistingFiles writes the fixture's rich settings and returns the
// original bytes by absolute path.
func (fixture agentTestFixture) writePreExistingFiles(t *testing.T, options Options) map[string][]byte {
	t.Helper()
	originalContentByPath := map[string][]byte{}
	write := func(relativePath, content string) {
		if content == "" {
			return
		}
		absolutePath := filepath.Join(options.HomeDirectory, relativePath)
		if err := os.MkdirAll(filepath.Dir(absolutePath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(absolutePath, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		originalContentByPath[absolutePath] = []byte(content)
	}
	write(fixture.hooksOrPluginRelativePath, fixture.preExistingHooksContent)
	write(fixture.mcpRelativePath, fixture.preExistingMCPContent)
	write(fixture.instructionsRelativePath, preExistingInstructionsContent)
	return originalContentByPath
}

func mustPlanInstall(t *testing.T, agentKind string, options Options) *Plan {
	t.Helper()
	plan, err := PlanInstall(agentKind, options)
	if err != nil {
		t.Fatalf("PlanInstall(%s): %v", agentKind, err)
	}
	return plan
}

func mustPlanUninstall(t *testing.T, agentKind string, options Options) *Plan {
	t.Helper()
	plan, err := PlanUninstall(agentKind, options)
	if err != nil {
		t.Fatalf("PlanUninstall(%s): %v", agentKind, err)
	}
	return plan
}

func mustApply(t *testing.T, plan *Plan, options Options) []string {
	t.Helper()
	backupPaths, err := Apply(plan, options)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	return backupPaths
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func forEachAgent(t *testing.T, test func(t *testing.T, fixture agentTestFixture)) {
	t.Helper()
	for _, fixture := range allAgentTestFixtures() {
		t.Run(fixture.agentKind, func(t *testing.T) { test(t, fixture) })
	}
}

// listAllFilesUnder returns every regular file path under the directory.
func listAllFilesUnder(t *testing.T, directory string) []string {
	t.Helper()
	var filePaths []string
	err := filepath.Walk(directory, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			filePaths = append(filePaths, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return filePaths
}

func TestSupportedAgents_ReturnsEveryAgentKindSorted(t *testing.T) {
	want := []string{"antigravity", "claude-code", "codex", "grok", "opencode"}
	if got := SupportedAgents(); !reflect.DeepEqual(got, want) {
		t.Fatalf("SupportedAgents() = %v, want %v", got, want)
	}
}

func TestPlanInstall_UnknownAgentKindReturnsErrorNamingSupportedAgents(t *testing.T) {
	_, err := PlanInstall("cursor", newTestOptions(t))
	if err == nil || !strings.Contains(err.Error(), "claude-code") {
		t.Fatalf("want error naming supported agents, got %v", err)
	}
}

func TestPlanInstall_RelativeExecutablePathIsRefused(t *testing.T) {
	options := newTestOptions(t)
	options.ExecutablePath = "pgengram"
	if _, err := PlanInstall("codex", options); err == nil {
		t.Fatal("want error for relative executable path")
	}
}

func TestPlanInstall_OnEmptyHomeListsThreeFilesToCreateAndApplyCreatesThemWithPrivateModes(t *testing.T) {
	forEachAgent(t, func(t *testing.T, fixture agentTestFixture) {
		options := newTestOptions(t)
		plan := mustPlanInstall(t, fixture.agentKind, options)

		if plan.AgentKind != fixture.agentKind {
			t.Errorf("AgentKind = %q", plan.AgentKind)
		}
		var plannedPaths []string
		for _, change := range plan.Changes {
			plannedPaths = append(plannedPaths, change.Path)
			if change.Exists || change.Before != nil || change.After == nil {
				t.Errorf("%s: want a creation, got Exists=%v", change.Path, change.Exists)
			}
			if change.Description == "" || change.Purpose == "" {
				t.Errorf("%s: missing description or purpose", change.Path)
			}
		}
		if !reflect.DeepEqual(plannedPaths, fixture.absolutePaths(options)) {
			t.Fatalf("planned paths = %v, want %v", plannedPaths, fixture.absolutePaths(options))
		}
		if files := listAllFilesUnder(t, options.HomeDirectory); len(files) != 0 {
			t.Fatalf("planning must not write, found %v", files)
		}

		backupPaths := mustApply(t, plan, options)
		if len(backupPaths) != 0 {
			t.Errorf("no backups expected for new files, got %v", backupPaths)
		}
		for _, path := range fixture.absolutePaths(options) {
			fileInfo, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if fileInfo.Mode().Perm() != 0o600 {
				t.Errorf("%s mode = %v, want 0600", path, fileInfo.Mode().Perm())
			}
			if path == filepath.Join(options.HomeDirectory, ".claude.json") {
				continue // its parent is the home directory itself
			}
			directoryInfo, err := os.Stat(filepath.Dir(path))
			if err != nil {
				t.Fatal(err)
			}
			if directoryInfo.Mode().Perm() != 0o700 {
				t.Errorf("%s mode = %v, want 0700", filepath.Dir(path), directoryInfo.Mode().Perm())
			}
		}
		for _, path := range fixture.absolutePaths(options)[:2] {
			if !bytes.Contains(mustReadFile(t, path), []byte(testExecutablePath)) {
				t.Errorf("%s does not mention the executable path", path)
			}
		}
		instructions := string(mustReadFile(t, fixture.absolutePaths(options)[2]))
		if !strings.HasPrefix(instructions, "<!-- pgengram:start -->\n## pgengram\n") || !strings.HasSuffix(instructions, "<!-- pgengram:end -->\n") {
			t.Errorf("instruction block not as specified:\n%s", instructions)
		}
	})
}

func TestPlanInstall_HooksUseTheManagedMarkerAndTheAgentKind(t *testing.T) {
	forEachAgent(t, func(t *testing.T, fixture agentTestFixture) {
		options := newTestOptions(t)
		mustApply(t, mustPlanInstall(t, fixture.agentKind, options), options)
		hooksContent := string(mustReadFile(t, fixture.absolutePaths(options)[0]))
		mcpContent := string(mustReadFile(t, fixture.absolutePaths(options)[1]))
		if fixture.hooksFileIsJSON {
			for _, expected := range []string{
				testExecutablePath + " record --agent " + fixture.agentKind + " --managed-by pgengram",
				testExecutablePath + " brief --agent " + fixture.agentKind + " --managed-by pgengram",
			} {
				if !strings.Contains(hooksContent, expected) {
					t.Errorf("hooks file lacks %q:\n%s", expected, hooksContent)
				}
			}
		}
		for _, argument := range []string{"mcp", "--stdio", "--auto", "--agent", fixture.agentKind} {
			if !strings.Contains(mcpContent, `"`+argument+`"`) {
				t.Errorf("mcp file lacks argument %q:\n%s", argument, mcpContent)
			}
		}
	})
}

func TestPlanInstall_ClaudeCodeRecordHooksAreAsyncButBriefAndSessionEndAreNot(t *testing.T) {
	options := newTestOptions(t)
	mustApply(t, mustPlanInstall(t, "claude-code", options), options)
	var settings struct {
		Hooks map[string][]struct {
			Matcher *string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Async   bool   `json:"async"`
				Timeout int    `json:"timeout"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(mustReadFile(t, filepath.Join(options.HomeDirectory, ".claude/settings.json")), &settings); err != nil {
		t.Fatal(err)
	}
	wantEvents := []string{"SessionStart", "UserPromptSubmit", "PostToolUse", "PostToolUseFailure", "Stop", "PreCompact", "SubagentStart", "SubagentStop", "SessionEnd", "PreToolUse"}
	if len(settings.Hooks) != len(wantEvents) {
		t.Errorf("got %d events, want %d", len(settings.Hooks), len(wantEvents))
	}
	for _, eventName := range wantEvents {
		groups := settings.Hooks[eventName]
		wantGroupCount := 1
		if eventName == "SessionStart" || eventName == "UserPromptSubmit" {
			wantGroupCount = 2
		}
		if len(groups) != wantGroupCount {
			t.Fatalf("%s: %d groups, want %d", eventName, len(groups), wantGroupCount)
		}
		for _, group := range groups {
			if eventName == "PreToolUse" {
				if group.Matcher == nil || *group.Matcher != "Edit|Write|MultiEdit|NotebookEdit" || !strings.Contains(group.Hooks[0].Command, " notice ") {
					t.Errorf("PreToolUse must run notice for edit tools only: %+v", group)
				}
			} else if group.Matcher != nil {
				t.Errorf("%s: matcher should be omitted", eventName)
			}
			for _, handler := range group.Hooks {
				isBrief := strings.Contains(handler.Command, " brief ")
				// Only tool events run in the background: background handlers
				// are numbered in the order they start, and a turn end must
				// not be numbered after the session end that follows it.
				wantAsync := !isBrief && (eventName == "PostToolUse" || eventName == "PostToolUseFailure")
				if handler.Async != wantAsync {
					t.Errorf("%s %q: async = %v, want %v", eventName, handler.Command, handler.Async, wantAsync)
				}
				if handler.Type != "command" || handler.Timeout <= 0 {
					t.Errorf("%s: handler %+v lacks type or timeout", eventName, handler)
				}
			}
		}
	}
}

func TestPlanInstall_AntigravityUsesNamedEntryWithFlatAndMatcherGroupEvents(t *testing.T) {
	options := newTestOptions(t)
	mustApply(t, mustPlanInstall(t, "antigravity", options), options)
	var hooksFile map[string]map[string][]map[string]any
	if err := json.Unmarshal(mustReadFile(t, filepath.Join(options.HomeDirectory, ".gemini/config/hooks.json")), &hooksFile); err != nil {
		t.Fatal(err)
	}
	entry := hooksFile["pgengram"]
	if len(entry["SessionStart"]) != 2 || entry["SessionStart"][0]["command"] == nil {
		t.Errorf("SessionStart should be a flat list of two handlers: %v", entry["SessionStart"])
	}
	if len(entry["Stop"]) != 1 || entry["Stop"][0]["command"] == nil {
		t.Errorf("Stop should be a flat list of one handler: %v", entry["Stop"])
	}
	if len(entry["PostToolUse"]) != 1 || entry["PostToolUse"][0]["hooks"] == nil || entry["PostToolUse"][0]["matcher"] == nil {
		t.Errorf("PostToolUse should be a matcher group: %v", entry["PostToolUse"])
	}
	if _, present := entry["UserPromptSubmit"]; present {
		t.Error("UserPromptSubmit is not a native Antigravity event and must not be registered")
	}
}

func TestPlanInstall_WithPreExistingRichSettingsKeepsAllOfThemAndUninstallRestoresOriginalBytes(t *testing.T) {
	forEachAgent(t, func(t *testing.T, fixture agentTestFixture) {
		options := newTestOptions(t)
		originalContentByPath := fixture.writePreExistingFiles(t, options)

		installPlan := mustPlanInstall(t, fixture.agentKind, options)
		if len(installPlan.Changes) != 3 {
			t.Fatalf("want 3 changes, got %d", len(installPlan.Changes))
		}
		backupPaths := mustApply(t, installPlan, options)
		if len(backupPaths) != len(originalContentByPath) {
			t.Fatalf("want %d backups, got %v", len(originalContentByPath), backupPaths)
		}
		for _, backupPath := range backupPaths {
			if !strings.Contains(backupPath, ".pgengram-backup-20261222T083045Z") {
				t.Errorf("backup path %q lacks the UTC timestamp", backupPath)
			}
			originalPath := backupPath[:strings.Index(backupPath, ".pgengram-backup-")]
			if !bytes.Equal(mustReadFile(t, backupPath), originalContentByPath[originalPath]) {
				t.Errorf("backup %q does not hold the old bytes", backupPath)
			}
		}

		paths := fixture.absolutePaths(options)
		hooksAfterInstall, mcpAfterInstall, instructionsAfterInstall := mustReadFile(t, paths[0]), mustReadFile(t, paths[1]), mustReadFile(t, paths[2])
		if fixture.textExpectedInPreExistingHook != "" && !bytes.Contains(hooksAfterInstall, []byte(fixture.textExpectedInPreExistingHook)) {
			t.Error("pre-existing hook was lost")
		}
		if !bytes.Contains(mcpAfterInstall, []byte(fixture.textExpectedInPreExistingMCP)) {
			t.Error("pre-existing MCP server was lost")
		}
		if !bytes.HasPrefix(instructionsAfterInstall, []byte(preExistingInstructionsContent)) {
			t.Error("pre-existing instruction text was lost")
		}
		if fixture.hooksFileIsJSON {
			assertJSONEqualAfterRemovingManagedEntries(t, originalContentByPath[paths[0]], hooksAfterInstall)
			if fileInfo, _ := os.Stat(paths[0]); fileInfo.Mode().Perm() != 0o644 {
				t.Errorf("original file mode not kept: %v", fileInfo.Mode().Perm())
			}
		}
		if fixture.mcpFileIsJSON && !json.Valid(mcpAfterInstall) {
			t.Error("mcp file is not valid JSON after install")
		}

		if secondPlan := mustPlanInstall(t, fixture.agentKind, options); len(secondPlan.Changes) != 0 {
			t.Fatalf("second install should be a no-op, got %d changes:\n%s", len(secondPlan.Changes), RenderPlan(secondPlan))
		}

		mustApply(t, mustPlanUninstall(t, fixture.agentKind, options), options)
		for path, originalContent := range originalContentByPath {
			if restored := mustReadFile(t, path); !bytes.Equal(restored, originalContent) {
				t.Errorf("%s not restored byte-for-byte:\n--- got\n%s\n--- want\n%s", path, restored, originalContent)
			}
		}
		if fixture.preExistingHooksContent == "" {
			if _, err := os.Stat(paths[0]); !os.IsNotExist(err) {
				t.Errorf("plugin file should be removed, stat err = %v", err)
			}
		}
		if thirdPlan := mustPlanUninstall(t, fixture.agentKind, options); len(thirdPlan.Changes) != 0 {
			t.Errorf("second uninstall should be a no-op, got %d changes", len(thirdPlan.Changes))
		}
	})
}

// assertJSONEqualAfterRemovingManagedEntries checks that everything not ours
// is semantically identical: it decodes both documents, strips every array
// element or object member that mentions pgengram from the installed one, drops
// containers that emptied, and compares.
func assertJSONEqualAfterRemovingManagedEntries(t *testing.T, originalContent, installedContent []byte) {
	t.Helper()
	var original, installed any
	if err := json.Unmarshal(originalContent, &original); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(installedContent, &installed); err != nil {
		t.Fatalf("installed file is not valid JSON: %v", err)
	}
	stripped, _ := stripValuesMentioningPgengram(installed)
	if !reflect.DeepEqual(original, stripped) {
		originalText, _ := json.MarshalIndent(original, "", " ")
		strippedText, _ := json.MarshalIndent(stripped, "", " ")
		t.Errorf("unrelated content changed:\n--- original\n%s\n--- installed minus ours\n%s", originalText, strippedText)
	}
}

func stripValuesMentioningPgengram(value any) (any, bool) {
	switch typed := value.(type) {
	case map[string]any:
		if command, isString := typed["command"].(string); isString && strings.Contains(command, "--managed-by pgengram") {
			return nil, false
		}
		// A matcher group whose handlers are all ours goes as a whole.
		if handlers, isGroup := typed["hooks"].([]any); isGroup && len(handlers) > 0 {
			if _, keep := stripValuesMentioningPgengram(handlers); !keep {
				return nil, false
			}
		}
		result := map[string]any{}
		removedSomething := false
		for name, member := range typed {
			if name == "pgengram" {
				removedSomething = true
				continue
			}
			strippedMember, keep := stripValuesMentioningPgengram(member)
			if !keep {
				removedSomething = true
				continue
			}
			result[name] = strippedMember
		}
		return result, !(removedSomething && len(result) == 0)
	case []any:
		result := []any{}
		removedSomething := false
		for _, element := range typed {
			strippedElement, keep := stripValuesMentioningPgengram(element)
			if !keep {
				removedSomething = true
				continue
			}
			result = append(result, strippedElement)
		}
		return result, !(removedSomething && len(result) == 0)
	default:
		return value, true
	}
}

func TestPlanUninstall_AfterInstallOnEmptyHomeRemovesEveryFileWeCreated(t *testing.T) {
	forEachAgent(t, func(t *testing.T, fixture agentTestFixture) {
		options := newTestOptions(t)
		mustApply(t, mustPlanInstall(t, fixture.agentKind, options), options)

		uninstallPlan := mustPlanUninstall(t, fixture.agentKind, options)
		if len(uninstallPlan.Changes) != 3 {
			t.Fatalf("want 3 removals, got %d", len(uninstallPlan.Changes))
		}
		for _, change := range uninstallPlan.Changes {
			if change.After != nil {
				t.Errorf("%s: want removal (After nil), got %q", change.Path, change.After)
			}
		}
		backupPaths := mustApply(t, uninstallPlan, options)
		if len(backupPaths) != 3 {
			t.Errorf("want 3 backups of removed files, got %v", backupPaths)
		}
		for _, path := range fixture.absolutePaths(options) {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("%s should be gone, stat err = %v", path, err)
			}
		}
	})
}

func TestPlanUninstall_OnHomeWithoutPgengramHasNoChanges(t *testing.T) {
	forEachAgent(t, func(t *testing.T, fixture agentTestFixture) {
		options := newTestOptions(t)
		fixture.writePreExistingFiles(t, options)
		if plan := mustPlanUninstall(t, fixture.agentKind, options); len(plan.Changes) != 0 {
			t.Fatalf("want no changes, got:\n%s", RenderPlan(plan))
		}
	})
}

func TestPlanInstall_WhenExecutablePathChangesReplacesOurEntriesInsteadOfDuplicatingThem(t *testing.T) {
	forEachAgent(t, func(t *testing.T, fixture agentTestFixture) {
		options := newTestOptions(t)
		originalContentByPath := fixture.writePreExistingFiles(t, options)
		options.ExecutablePath = "/old/location/pgengram"
		mustApply(t, mustPlanInstall(t, fixture.agentKind, options), options)
		paths := fixture.absolutePaths(options)
		managedMarkerCountBefore := bytes.Count(mustReadFile(t, paths[0]), []byte("--managed-by"))
		hooksLengthBefore := len(mustReadFile(t, paths[0]))

		options.ExecutablePath = "/new/location/pgengram"
		upgradePlan := mustPlanInstall(t, fixture.agentKind, options)
		if len(upgradePlan.Changes) != 2 {
			t.Fatalf("want hooks and mcp to change (instructions unchanged), got %d changes", len(upgradePlan.Changes))
		}
		mustApply(t, upgradePlan, options)

		for _, path := range paths[:2] {
			content := mustReadFile(t, path)
			if bytes.Contains(content, []byte("/old/location/pgengram")) {
				t.Errorf("%s still mentions the old executable", path)
			}
			if !bytes.Contains(content, []byte("/new/location/pgengram")) {
				t.Errorf("%s does not mention the new executable", path)
			}
		}
		if got := bytes.Count(mustReadFile(t, paths[0]), []byte("--managed-by")); got != managedMarkerCountBefore {
			t.Errorf("managed entries went from %d to %d", managedMarkerCountBefore, got)
		}
		if got := len(mustReadFile(t, paths[0])); got != hooksLengthBefore {
			t.Errorf("hooks file length went from %d to %d: entries duplicated or lost", hooksLengthBefore, got)
		}
		if bytes.Count(mustReadFile(t, paths[1]), []byte("/new/location/pgengram")) != 1 {
			t.Errorf("mcp registration duplicated:\n%s", mustReadFile(t, paths[1]))
		}
		status, err := Inspect(fixture.agentKind, options)
		if err != nil || len(status.Problems) != 0 {
			t.Errorf("after upgrade Inspect = %+v, %v", status, err)
		}

		mustApply(t, mustPlanUninstall(t, fixture.agentKind, options), options)
		for path, originalContent := range originalContentByPath {
			if !bytes.Equal(mustReadFile(t, path), originalContent) {
				t.Errorf("%s not restored after upgrade and uninstall", path)
			}
		}
	})
}

func TestPlanInstall_UnparseableJSONIsRefusedWithTheManualSnippetAndNothingIsWritten(t *testing.T) {
	forEachAgent(t, func(t *testing.T, fixture agentTestFixture) {
		jsonRelativePaths := []string{}
		if fixture.hooksFileIsJSON {
			jsonRelativePaths = append(jsonRelativePaths, fixture.hooksOrPluginRelativePath)
		}
		if fixture.mcpFileIsJSON {
			jsonRelativePaths = append(jsonRelativePaths, fixture.mcpRelativePath)
		}
		for _, relativePath := range jsonRelativePaths {
			for name, unparseableContent := range map[string]string{
				"comments":  "{\n  // my settings\n  \"model\": \"x\"\n}\n",
				"truncated": "{\n  \"model\": ",
				"array":     "[1, 2]\n",
			} {
				if name == "comments" && fixture.agentKind == "opencode" {
					continue // OpenCode's format allows comments; see jsonc_test.go
				}
				t.Run(relativePath+"/"+name, func(t *testing.T) {
					options := newTestOptions(t)
					absolutePath := filepath.Join(options.HomeDirectory, relativePath)
					if err := os.MkdirAll(filepath.Dir(absolutePath), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(absolutePath, []byte(unparseableContent), 0o644); err != nil {
						t.Fatal(err)
					}
					plan, err := PlanInstall(fixture.agentKind, options)
					if err == nil || plan != nil {
						t.Fatalf("want refusal, got plan %v", plan)
					}
					for _, expected := range []string{absolutePath, "by hand", "pgengram", testExecutablePath} {
						if !strings.Contains(err.Error(), expected) {
							t.Errorf("error lacks %q:\n%v", expected, err)
						}
					}
					if files := listAllFilesUnder(t, options.HomeDirectory); len(files) != 1 {
						t.Errorf("nothing may be written, found %v", files)
					}
					if !bytes.Equal(mustReadFile(t, absolutePath), []byte(unparseableContent)) {
						t.Error("unparseable file was modified")
					}
				})
			}
		}
	})
}

func TestApply_RefusesWhenAFileChangedOnDiskAfterPlanningAndWritesNothing(t *testing.T) {
	forEachAgent(t, func(t *testing.T, fixture agentTestFixture) {
		options := newTestOptions(t)
		fixture.writePreExistingFiles(t, options)
		plan := mustPlanInstall(t, fixture.agentKind, options)
		instructionsPath := fixture.absolutePaths(options)[2] // last in the plan: earlier files must stay untouched too
		if err := os.WriteFile(instructionsPath, []byte("edited meanwhile\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		filesBefore := listAllFilesUnder(t, options.HomeDirectory)
		mcpBefore := mustReadFile(t, fixture.absolutePaths(options)[1])

		backupPaths, err := Apply(plan, options)
		if err == nil || !strings.Contains(err.Error(), instructionsPath) {
			t.Fatalf("want refusal naming %s, got %v", instructionsPath, err)
		}
		if len(backupPaths) != 0 {
			t.Errorf("no backups expected, got %v", backupPaths)
		}
		if filesAfter := listAllFilesUnder(t, options.HomeDirectory); !reflect.DeepEqual(filesBefore, filesAfter) {
			t.Errorf("files changed: before %v after %v", filesBefore, filesAfter)
		}
		if !bytes.Equal(mcpBefore, mustReadFile(t, fixture.absolutePaths(options)[1])) {
			t.Error("another file was written despite the refusal")
		}
	})
}

func TestApply_RefusesWhenAFileAppearedAfterPlanningACreation(t *testing.T) {
	options := newTestOptions(t)
	plan := mustPlanInstall(t, "codex", options)
	hooksPath := filepath.Join(options.HomeDirectory, ".codex/hooks.json")
	if err := os.MkdirAll(filepath.Dir(hooksPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hooksPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(plan, options); err == nil {
		t.Fatal("want refusal because the file now exists")
	}
}

func TestApply_WritesThroughASymbolicLinkWithoutReplacingIt(t *testing.T) {
	options := newTestOptions(t)
	dotfilesDirectory := filepath.Join(options.HomeDirectory, "dotfiles")
	if err := os.MkdirAll(dotfilesDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(options.HomeDirectory, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	realSettingsPath := filepath.Join(dotfilesDirectory, "settings.json")
	if err := os.WriteFile(realSettingsPath, []byte("{\n  \"model\": \"x\"\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(options.HomeDirectory, ".claude/settings.json")
	if err := os.Symlink(realSettingsPath, linkPath); err != nil {
		t.Skip("symbolic links not available")
	}
	mustApply(t, mustPlanInstall(t, "claude-code", options), options)
	linkInfo, err := os.Lstat(linkPath)
	if err != nil || linkInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the symbolic link was replaced: %v %v", linkInfo, err)
	}
	if !bytes.Contains(mustReadFile(t, realSettingsPath), []byte("--managed-by pgengram")) {
		t.Error("the link target was not updated")
	}
}

func TestInspect_ReportsEachOfTheThreePartsBeforeAndAfterInstall(t *testing.T) {
	forEachAgent(t, func(t *testing.T, fixture agentTestFixture) {
		options := newTestOptions(t)
		fixture.writePreExistingFiles(t, options)
		status, err := Inspect(fixture.agentKind, options)
		if err != nil {
			t.Fatal(err)
		}
		if status.AgentKind != fixture.agentKind || status.HooksInstalled || status.MCPInstalled || status.InstructionsInstalled || len(status.Problems) != 0 {
			t.Fatalf("before install: %+v", status)
		}

		plan := mustPlanInstall(t, fixture.agentKind, options)
		for changeIndex, wantStatus := range []Status{
			{HooksInstalled: true},
			{HooksInstalled: true, MCPInstalled: true},
			{HooksInstalled: true, MCPInstalled: true, InstructionsInstalled: true},
		} {
			mustApply(t, &Plan{AgentKind: plan.AgentKind, Changes: plan.Changes[changeIndex : changeIndex+1]}, options)
			status, err := Inspect(fixture.agentKind, options)
			if err != nil {
				t.Fatal(err)
			}
			if status.HooksInstalled != wantStatus.HooksInstalled || status.MCPInstalled != wantStatus.MCPInstalled || status.InstructionsInstalled != wantStatus.InstructionsInstalled {
				t.Errorf("after %d parts: %+v", changeIndex+1, status)
			}
			if len(status.Problems) != 0 {
				t.Errorf("unexpected problems: %v", status.Problems)
			}
		}
	})
}

func TestInspect_ReportsAProblemWhenHooksPointAtADifferentExecutablePath(t *testing.T) {
	forEachAgent(t, func(t *testing.T, fixture agentTestFixture) {
		options := newTestOptions(t)
		mustApply(t, mustPlanInstall(t, fixture.agentKind, options), options)
		options.ExecutablePath = "/somewhere/else/pgengram"
		status, err := Inspect(fixture.agentKind, options)
		if err != nil {
			t.Fatal(err)
		}
		if !status.HooksInstalled || !status.MCPInstalled {
			t.Errorf("parts should still count as installed: %+v", status)
		}
		problems := strings.Join(status.Problems, "\n")
		if !strings.Contains(problems, "/somewhere/else/pgengram") || !strings.Contains(problems, "pgengram install "+fixture.agentKind) {
			t.Errorf("problems should name the expected executable and the fix:\n%s", problems)
		}
		if len(status.Problems) < 2 {
			t.Errorf("want a problem for hooks and one for the mcp server, got %v", status.Problems)
		}
	})
}

func TestInspect_ReportsAProblemWhenSomeOfOurHookEventsAreMissing(t *testing.T) {
	forEachAgent(t, func(t *testing.T, fixture agentTestFixture) {
		if fixture.eventNameToRemoveForInspect == "" {
			t.Skip("the plugin is one file; there are no separate hook events to lose")
		}
		options := newTestOptions(t)
		mustApply(t, mustPlanInstall(t, fixture.agentKind, options), options)
		hooksPath := fixture.absolutePaths(options)[0]
		var hooksFile map[string]map[string]any
		if err := json.Unmarshal(mustReadFile(t, hooksPath), &hooksFile); err != nil {
			t.Fatal(err)
		}
		for _, eventsByName := range hooksFile {
			delete(eventsByName, fixture.eventNameToRemoveForInspect)
		}
		editedContent, _ := json.MarshalIndent(hooksFile, "", "  ")
		if err := os.WriteFile(hooksPath, editedContent, 0o600); err != nil {
			t.Fatal(err)
		}
		status, err := Inspect(fixture.agentKind, options)
		if err != nil {
			t.Fatal(err)
		}
		problems := strings.Join(status.Problems, "\n")
		if !status.HooksInstalled || !strings.Contains(problems, "missing") || !strings.Contains(problems, fixture.eventNameToRemoveForInspect) {
			t.Errorf("want a missing-event problem naming %s, got %+v", fixture.eventNameToRemoveForInspect, status)
		}
		if plan := mustPlanInstall(t, fixture.agentKind, options); len(plan.Changes) != 1 {
			t.Errorf("install should repair the hooks file, got %d changes", len(plan.Changes))
		}
	})
}

func TestInspect_ReportsAProblemForAnUnparseableSettingsFileInsteadOfFailing(t *testing.T) {
	options := newTestOptions(t)
	settingsPath := filepath.Join(options.HomeDirectory, ".claude/settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, []byte("{ nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	status, err := Inspect("claude-code", options)
	if err != nil {
		t.Fatal(err)
	}
	if status.HooksInstalled || len(status.Problems) != 1 || !strings.Contains(status.Problems[0], settingsPath) {
		t.Errorf("got %+v", status)
	}
}

func TestDetect_FindsOnlyAgentsWhoseConfigurationDirectoryExists(t *testing.T) {
	options := newTestOptions(t)
	if detected := Detect(options); len(detected) != 0 {
		t.Fatalf("empty home: %v", detected)
	}
	for _, directory := range []string{".codex", ".config/opencode"} {
		if err := os.MkdirAll(filepath.Join(options.HomeDirectory, directory), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// A plain file with an agent directory's name is not a configuration directory.
	if err := os.WriteFile(filepath.Join(options.HomeDirectory, ".claude"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if detected := Detect(options); !reflect.DeepEqual(detected, []string{"codex", "opencode"}) {
		t.Fatalf("Detect = %v", detected)
	}
	forEachAgent(t, func(t *testing.T, fixture agentTestFixture) {
		options := newTestOptions(t)
		if err := os.MkdirAll(filepath.Join(options.HomeDirectory, fixture.configurationDirectory), 0o700); err != nil {
			t.Fatal(err)
		}
		if detected := Detect(options); !reflect.DeepEqual(detected, []string{fixture.agentKind}) {
			t.Fatalf("Detect = %v", detected)
		}
	})
}

func TestRenderPlan_ContainsEachPathTheDescriptionsAndBackupGuidance(t *testing.T) {
	forEachAgent(t, func(t *testing.T, fixture agentTestFixture) {
		options := newTestOptions(t)
		fixture.writePreExistingFiles(t, options)
		plan := mustPlanInstall(t, fixture.agentKind, options)
		rendered := RenderPlan(plan)
		for _, change := range plan.Changes {
			if !strings.Contains(rendered, change.Path) || !strings.Contains(rendered, change.Description) {
				t.Errorf("rendering lacks %s or its description", change.Path)
			}
		}
		for _, expected := range []string{"backup", fixture.agentKind, "+<!-- pgengram:start -->", "--managed-by pgengram"} {
			if !strings.Contains(rendered, expected) {
				t.Errorf("rendering lacks %q:\n%s", expected, rendered)
			}
		}
		for _, manualStep := range plan.ManualSteps {
			if !strings.Contains(rendered, manualStep) {
				t.Errorf("rendering lacks manual step %q", manualStep)
			}
		}
		if strings.Contains(rendered, "-# My rules") || strings.Contains(rendered, "+# My rules") {
			t.Errorf("unchanged lines must not be shown as changed:\n%s", rendered)
		}
		if fixture.agentKind == "claude-code" && strings.Contains(rendered, "numStartups") {
			t.Errorf("only the changed region should be shown:\n%s", rendered)
		}
	})
}

func TestRenderPlan_ForAPlanWithoutChangesSaysSo(t *testing.T) {
	rendered := RenderPlan(&Plan{AgentKind: "codex"})
	if !strings.Contains(rendered, "No file changes") {
		t.Errorf("got:\n%s", rendered)
	}
}

func TestPlanInstall_CodexManualStepsSayHooksNeedApprovingAndAgainAfterUpdates(t *testing.T) {
	plan := mustPlanInstall(t, "codex", newTestOptions(t))
	manualSteps := strings.Join(plan.ManualSteps, "\n")
	for _, expected := range []string{"/hooks", "again", "update"} {
		if !strings.Contains(manualSteps, expected) {
			t.Errorf("manual steps lack %q: %s", expected, manualSteps)
		}
	}
}

func TestPlanInstall_ExecutablePathWithASpaceIsShellQuotedAndRoundTrips(t *testing.T) {
	forEachAgent(t, func(t *testing.T, fixture agentTestFixture) {
		options := newTestOptions(t)
		originalContentByPath := fixture.writePreExistingFiles(t, options)
		options.ExecutablePath = "/Users/some one/My Apps/it's/pgengram"
		mustApply(t, mustPlanInstall(t, fixture.agentKind, options), options)
		paths := fixture.absolutePaths(options)

		if fixture.hooksFileIsJSON {
			var decoded any
			if err := json.Unmarshal(mustReadFile(t, paths[0]), &decoded); err != nil {
				t.Fatal(err)
			}
			wantCommand := `'/Users/some one/My Apps/it'\''s/pgengram' record --agent ` + fixture.agentKind + " --managed-by pgengram"
			if !jsonValueContainsString(decoded, wantCommand) {
				t.Errorf("no hook command equals %q in:\n%s", wantCommand, mustReadFile(t, paths[0]))
			}
		}
		if fixture.mcpFileIsJSON {
			var decoded any
			if err := json.Unmarshal(mustReadFile(t, paths[1]), &decoded); err != nil {
				t.Fatal(err)
			}
			if !jsonValueContainsString(decoded, options.ExecutablePath) {
				t.Errorf("mcp command should be the unquoted path:\n%s", mustReadFile(t, paths[1]))
			}
		}
		if plan := mustPlanInstall(t, fixture.agentKind, options); len(plan.Changes) != 0 {
			t.Errorf("second install should be a no-op, got %d changes", len(plan.Changes))
		}
		status, err := Inspect(fixture.agentKind, options)
		if err != nil || !status.HooksInstalled || !status.MCPInstalled || len(status.Problems) != 0 {
			t.Errorf("Inspect = %+v, %v", status, err)
		}
		mustApply(t, mustPlanUninstall(t, fixture.agentKind, options), options)
		for path, originalContent := range originalContentByPath {
			if !bytes.Equal(mustReadFile(t, path), originalContent) {
				t.Errorf("%s not restored", path)
			}
		}
	})
}

func jsonValueContainsString(value any, wanted string) bool {
	switch typed := value.(type) {
	case map[string]any:
		for _, member := range typed {
			if jsonValueContainsString(member, wanted) {
				return true
			}
		}
	case []any:
		for _, element := range typed {
			if jsonValueContainsString(element, wanted) {
				return true
			}
		}
	case string:
		return typed == wanted
	}
	return false
}

func TestPlanInstall_JSONWithOtherFormattingStaysSemanticallyIdenticalAndIsNoted(t *testing.T) {
	options := newTestOptions(t)
	settingsPath := filepath.Join(options.HomeDirectory, ".claude/settings.json")
	originalContent := []byte("{\"model\":\"x\",   \"hooks\":{\"Stop\":[{\"hooks\":[{\"type\":\"command\",\"command\":\"echo hi\"}]}]},\n\t\"list\":[1,2,{\"a\":null}],\"empty\":{},\"none\":[]}")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, originalContent, 0o600); err != nil {
		t.Fatal(err)
	}
	plan := mustPlanInstall(t, "claude-code", options)
	if !strings.Contains(strings.Join(plan.Notes, "\n"), "reformat") {
		t.Errorf("want a note that the file will be reformatted, got %v", plan.Notes)
	}
	mustApply(t, plan, options)
	assertJSONEqualAfterRemovingManagedEntries(t, originalContent, mustReadFile(t, settingsPath))
	mustApply(t, mustPlanUninstall(t, "claude-code", options), options)
	var original, restored any
	if err := json.Unmarshal(originalContent, &original); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(mustReadFile(t, settingsPath), &restored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original, restored) {
		t.Errorf("not semantically restored:\n%s", mustReadFile(t, settingsPath))
	}
}

func TestPlanInstall_JSONWithFourSpaceOrTabIndentationAndNoTrailingNewlineRoundTripsByteForByte(t *testing.T) {
	for name, originalContent := range map[string]string{
		"four spaces": "{\n    \"model\": \"x\",\n    \"hooks\": {\n        \"Stop\": [\n            {\n                \"hooks\": [\n                    {\n                        \"type\": \"command\",\n                        \"command\": \"echo hi\"\n                    }\n                ]\n            }\n        ]\n    }\n}",
		"tabs":        "{\n\t\"model\": \"x\",\n\t\"permissions\": {\n\t\t\"allow\": []\n\t}\n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			options := newTestOptions(t)
			settingsPath := filepath.Join(options.HomeDirectory, ".claude/settings.json")
			if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(settingsPath, []byte(originalContent), 0o600); err != nil {
				t.Fatal(err)
			}
			plan := mustPlanInstall(t, "claude-code", options)
			if len(plan.Notes) != 0 && strings.Contains(strings.Join(plan.Notes, "\n"), "reformat") {
				t.Errorf("consistently indented input should not need reformatting: %v", plan.Notes)
			}
			mustApply(t, plan, options)
			mustApply(t, mustPlanUninstall(t, "claude-code", options), options)
			if restored := string(mustReadFile(t, settingsPath)); restored != originalContent {
				t.Errorf("not restored:\n%q\nwant\n%q", restored, originalContent)
			}
		})
	}
}

func TestPlanInstall_CodexRefusesWhenAPgengramTableExistsOutsideTheMarkers(t *testing.T) {
	for name, existingContent := range map[string]string{
		"table header":        "[mcp_servers.pgengram]\ncommand = \"x\"\n",
		"quoted table header": "[ mcp_servers . \"pgengram\" ]\ncommand = \"x\"\n",
		"sub table":           "[mcp_servers.pgengram.env]\nA = \"b\"\n",
		"dotted key":          "mcp_servers.pgengram.command = \"x\"\n",
		"key in parent table": "[mcp_servers]\npgengram = { command = \"x\" }\n",
	} {
		t.Run(name, func(t *testing.T) {
			options := newTestOptions(t)
			configPath := filepath.Join(options.HomeDirectory, ".codex/config.toml")
			if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(configPath, []byte(existingContent), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := PlanInstall("codex", options)
			if err == nil || !strings.Contains(err.Error(), configPath) || !strings.Contains(err.Error(), "mcp_servers.pgengram") {
				t.Fatalf("want refusal naming the file and the table, got %v", err)
			}
		})
	}
}

func TestPlanInstall_CodexAppendsTheMarkedTomlBlockAtTheEnd(t *testing.T) {
	options := newTestOptions(t)
	options.ExecutablePath = `/opt/pg "x"/pgengram`
	mustApply(t, mustPlanInstall(t, "codex", options), options)
	want := "# >>> pgengram (managed; remove with: pgengram uninstall codex) >>>\n" +
		"[mcp_servers.pgengram]\n" +
		"command = \"/opt/pg \\\"x\\\"/pgengram\"\n" +
		"args = [\"mcp\", \"--stdio\", \"--auto\", \"--agent\", \"codex\"]\n" +
		"# <<< pgengram <<<\n"
	if got := string(mustReadFile(t, filepath.Join(options.HomeDirectory, ".codex/config.toml"))); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestPlanInstall_TextFilesWithoutATrailingNewlineOrWithTextAfterOurBlockRoundTrip(t *testing.T) {
	for name, originalContent := range map[string]string{
		"no trailing newline":   "# Rules\nBe brief.",
		"two trailing newlines": "# Rules\n\n",
		"only a newline":        "\n",
	} {
		t.Run(name, func(t *testing.T) {
			options := newTestOptions(t)
			paths := []string{filepath.Join(options.HomeDirectory, ".codex/AGENTS.md"), filepath.Join(options.HomeDirectory, ".codex/config.toml")}
			for _, path := range paths {
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(originalContent), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			mustApply(t, mustPlanInstall(t, "codex", options), options)
			if plan := mustPlanInstall(t, "codex", options); len(plan.Changes) != 0 {
				t.Errorf("second install should be a no-op")
			}
			options.ExecutablePath = "/another/pgengram"
			mustApply(t, mustPlanInstall(t, "codex", options), options)
			mustApply(t, mustPlanUninstall(t, "codex", options), options)
			for _, path := range paths {
				if restored := string(mustReadFile(t, path)); restored != originalContent {
					t.Errorf("%s: got %q, want %q", path, restored, originalContent)
				}
			}
		})
	}

	t.Run("text added after our block is kept", func(t *testing.T) {
		options := newTestOptions(t)
		mustApply(t, mustPlanInstall(t, "codex", options), options)
		instructionsPath := filepath.Join(options.HomeDirectory, ".codex/AGENTS.md")
		withAddedText := append(mustReadFile(t, instructionsPath), []byte("\n# Added later\n")...)
		if err := os.WriteFile(instructionsPath, withAddedText, 0o600); err != nil {
			t.Fatal(err)
		}
		mustApply(t, mustPlanUninstall(t, "codex", options), options)
		if remaining := string(mustReadFile(t, instructionsPath)); remaining != "\n# Added later\n" {
			t.Errorf("got %q", remaining)
		}
	})
}

func TestPlanInstall_StartMarkerWithoutEndMarkerIsRefused(t *testing.T) {
	options := newTestOptions(t)
	instructionsPath := filepath.Join(options.HomeDirectory, ".codex/AGENTS.md")
	if err := os.MkdirAll(filepath.Dir(instructionsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(instructionsPath, []byte("<!-- pgengram:start -->\nhalf a block\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanInstall("codex", options); err == nil || !strings.Contains(err.Error(), instructionsPath) {
		t.Fatalf("want refusal naming the file, got %v", err)
	}
}

func TestPlanInstall_OpenCodeUsesJsoncFileWhenThatIsWhatExistsAndLegacyMcpLayoutWhenPresent(t *testing.T) {
	t.Run("jsonc file is used", func(t *testing.T) {
		options := newTestOptions(t)
		jsoncPath := filepath.Join(options.HomeDirectory, ".config/opencode/opencode.jsonc")
		if err := os.MkdirAll(filepath.Dir(jsoncPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(jsoncPath, []byte("{\n  \"theme\": \"dark\"\n}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		plan := mustPlanInstall(t, "opencode", options)
		if plan.Changes[1].Path != jsoncPath {
			t.Fatalf("mcp path = %s", plan.Changes[1].Path)
		}
		mustApply(t, plan, options)
		var config struct {
			Mcp map[string]struct {
				Type    string   `json:"type"`
				Command []string `json:"command"`
			} `json:"mcp"`
		}
		if err := json.Unmarshal(mustReadFile(t, jsoncPath), &config); err != nil {
			t.Fatal(err)
		}
		server := config.Mcp["pgengram"]
		wantCommand := []string{testExecutablePath, "mcp", "--stdio", "--auto", "--agent", "opencode"}
		if server.Type != "local" || !reflect.DeepEqual(server.Command, wantCommand) {
			t.Errorf("server = %+v", server)
		}
	})

	t.Run("legacy layout with servers directly under mcp is followed", func(t *testing.T) {
		options := newTestOptions(t)
		configPath := filepath.Join(options.HomeDirectory, ".config/opencode/opencode.json")
		originalContent := "{\n  \"mcp\": {\n    \"other\": {\n      \"type\": \"local\",\n      \"command\": [\n        \"npx\"\n      ]\n    }\n  }\n}\n"
		if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(configPath, []byte(originalContent), 0o600); err != nil {
			t.Fatal(err)
		}
		plan := mustPlanInstall(t, "opencode", options)
		mustApply(t, plan, options)
		var config map[string]map[string]map[string]any
		if err := json.Unmarshal(mustReadFile(t, configPath), &config); err != nil {
			t.Fatal(err)
		}
		if config["mcp"]["pgengram"]["type"] != "local" || config["mcp"]["servers"] != nil {
			t.Errorf("want mcp.pgengram beside the existing legacy entry:\n%s", mustReadFile(t, configPath))
		}
		status, _ := Inspect("opencode", options)
		if !status.MCPInstalled || len(status.Problems) != 0 {
			t.Errorf("Inspect = %+v", status)
		}
		mustApply(t, mustPlanUninstall(t, "opencode", options), options)
		if restored := string(mustReadFile(t, configPath)); restored != originalContent {
			t.Errorf("not restored:\n%s", restored)
		}
	})
}

// OpenCode 1 does not start when its settings hold "mcp.servers".
func TestPlanInstall_OpenCodeNeverIntroducesTheLayoutThatVersion1Refuses(t *testing.T) {
	ours := `{"type": "local", "command": ["/old/pgengram"]}`
	for name, testCase := range map[string]struct {
		original                  string
		wantsServers              bool
		problemBeforeInstallation string
	}{
		"no settings yet":                      {original: ""},
		"empty settings":                       {original: `{}`},
		"written by an earlier pgengram":       {original: `{"mcp": {"servers": {"pgengram": ` + ours + `}}}`, problemBeforeInstallation: "mcp.servers"},
		"an old server named servers":          {original: `{"mcp": {"servers": {"type": "local", "command": ["x"]}}}`, wantsServers: true},
		"others in the version 2 layout":       {original: `{"mcp": {"servers": {"other": {"type": "local", "command": ["x"]}}}}`, wantsServers: true},
		"others in version 2, ours in the old": {original: `{"mcp": {"pgengram": ` + ours + `, "servers": {"other": {"type": "local", "command": ["x"]}}}}`, wantsServers: true, problemBeforeInstallation: "\"mcp\""},
	} {
		t.Run(name, func(t *testing.T) {
			options := newTestOptions(t)
			path := filepath.Join(options.HomeDirectory, ".config/opencode/opencode.json")
			if testCase.original != "" {
				writeHomeFile(t, options, ".config/opencode/opencode.json", testCase.original)
			}
			if status, err := Inspect("opencode", options); err != nil || !strings.Contains(strings.Join(status.Problems, "\n"), testCase.problemBeforeInstallation) {
				t.Errorf("before: %+v %v", status, err)
			}
			mustApply(t, mustPlanInstall(t, "opencode", options), options)
			installed := string(mustReadFile(t, path))
			if strings.Contains(installed, `"servers"`) != testCase.wantsServers || strings.Count(installed, `"pgengram"`) != 1 || strings.Contains(installed, "/old/pgengram") {
				t.Errorf("installed:\n%s", installed)
			}
			if status, err := Inspect("opencode", options); err != nil || !status.MCPInstalled || len(status.Problems) != 0 {
				t.Errorf("after: %+v %v", status, err)
			}
			mustApply(t, mustPlanUninstall(t, "opencode", options), options)
			if left, _ := os.ReadFile(path); strings.Contains(string(left), "pgengram") {
				t.Errorf("left behind:\n%s", left)
			}
		})
	}
}

func TestPlanInstall_OpenCodeRefusesToOverwriteAPluginFileThatIsNotOurs(t *testing.T) {
	options := newTestOptions(t)
	pluginPath := filepath.Join(options.HomeDirectory, ".config/opencode/plugins/pgengram.ts")
	if err := os.MkdirAll(filepath.Dir(pluginPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pluginPath, []byte("export default {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanInstall("opencode", options); err == nil || !strings.Contains(err.Error(), pluginPath) {
		t.Fatalf("want refusal naming the file, got %v", err)
	}
	if plan := mustPlanUninstall(t, "opencode", options); len(plan.Changes) != 0 {
		t.Errorf("uninstall must leave a foreign plugin file alone")
	}
}

func TestOpenCodePluginSource_ContainsEveryEventNameOfTheAdapterContractAndTheSafetyProperties(t *testing.T) {
	options := newTestOptions(t)
	options.ExecutablePath = `/opt/with "quote" and space/pgengram`
	mustApply(t, mustPlanInstall(t, "opencode", options), options)
	pluginSource := string(mustReadFile(t, filepath.Join(options.HomeDirectory, ".config/opencode/plugins/pgengram.ts")))

	if !strings.HasPrefix(pluginSource, "// pgengram:managed") {
		t.Errorf("line 1 must be the marker comment, got %q", strings.SplitN(pluginSource, "\n", 2)[0])
	}
	for _, eventName := range []string{"session.created", "prompt", "tool.execute.after", "session.idle", "session.deleted", "session.compaction"} {
		if !strings.Contains(pluginSource, `"`+eventName+`"`) {
			t.Errorf("plugin source lacks event name %q", eventName)
		}
	}
	for _, payloadFieldName := range []string{"session_id", "directory", "timestamp", "prompt", "tool", "input", "status", "result", "error"} {
		if !strings.Contains(pluginSource, payloadFieldName) {
			t.Errorf("plugin source lacks payload field %q", payloadFieldName)
		}
	}
	for _, expected := range []string{
		`"/opt/with \"quote\" and space/pgengram"`,
		`"record"`, `"brief"`, `"--agent"`, `"opencode"`,
		"2000", "catch",
	} {
		if !strings.Contains(pluginSource, expected) {
			t.Errorf("plugin source lacks %q", expected)
		}
	}
	if strings.Contains(pluginSource, "__PGENGRAM") {
		t.Error("placeholder was not replaced")
	}
}

func TestInstallRepairsAChangedMatcherAndStatusReportsIt(t *testing.T) {
	options := newTestOptions(t)
	mustApply(t, mustPlanInstall(t, "claude-code", options), options)
	path := filepath.Join(options.HomeDirectory, ".claude/settings.json")
	changed := bytes.Replace(mustReadFile(t, path), []byte("Edit|Write|MultiEdit|NotebookEdit"), []byte("Bash"), 1)
	if err := os.WriteFile(path, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	status, err := Inspect("claude-code", options)
	if err != nil || len(status.Problems) != 1 || !strings.Contains(status.Problems[0], "matcher") {
		t.Fatalf("status must report it: %+v %v", status, err)
	}
	mustApply(t, mustPlanInstall(t, "claude-code", options), options)
	if status, err = Inspect("claude-code", options); err != nil || len(status.Problems) != 0 {
		t.Fatalf("install must repair it: %+v %v", status, err)
	}
}
