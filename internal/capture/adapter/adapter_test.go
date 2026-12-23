package adapter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/philmcc/pgengram/internal/capture"
)

// fixedRecorderTime is the "now" handed to every adapter in these tests.
var fixedRecorderTime = time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)

// openCodeFixtureTime is the timestamp carried by every OpenCode fixture.
var openCodeFixtureTime = time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)

const (
	fakeWorkingDirectory    = "/fake/projects/example-app"
	fakeConfigFilePath      = "/fake/projects/example-app/config.go"
	fakeNotesFilePath       = "/fake/projects/example-app/NOTES.md"
	fakePromptText          = "Please raise the fake retry limit to five"
	fakeLastMessage         = "The fake retry limit is now five."
	fakeTestCommandOutput   = "ok  \texample.invalid/app\t0.012s"
	fakeBuildFailureMessage = "pattern ./missing: directory not found"
)

func integerPointer(value int) *int { return &value }

// expectedRawEvent lists the RawEvent fields a fixture must produce. Every
// string field is compared exactly, so an empty expectation means the adapter
// must leave that field empty.
type expectedRawEvent struct {
	eventKind                 string
	originalEventName         string
	agentSessionID            string
	workingDirectory          string
	toolName                  string
	toolCategory              string
	promptText                string
	commandLine               string
	commandOutput             string
	exitStatus                *int
	filePath                  string
	linesAdded                *int
	linesRemoved              *int
	lastAssistantMessage      string
	toolArgumentsMustContain  string
	resultByteCountIsExpected bool
	exactResultByteCount      *int
	occurredAt                time.Time
}

func loadHookFixture(t *testing.T, agentKind string, fixtureName string) []byte {
	t.Helper()
	fixturePath := filepath.Join("testdata", "hooks", agentKind, fixtureName+".json")
	fixtureBytes, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("reading fixture %s: %v", fixturePath, err)
	}
	return fixtureBytes
}

func assertOptionalIntegerEqual(t *testing.T, fieldName string, actual *int, expected *int) {
	t.Helper()
	if !reflect.DeepEqual(actual, expected) {
		describe := func(pointer *int) any {
			if pointer == nil {
				return "<nil>"
			}
			return *pointer
		}
		t.Errorf("%s = %v, want %v", fieldName, describe(actual), describe(expected))
	}
}

func assertStringEqual(t *testing.T, fieldName string, actual string, expected string) {
	t.Helper()
	if actual != expected {
		t.Errorf("%s = %q, want %q", fieldName, actual, expected)
	}
}

func TestNormaliseMapsEachFixtureToTheExpectedRawEvent(t *testing.T) {
	const claudeSession = "claude-session-0001"
	const codexSession = "codex-session-0001"
	const antigravitySession = "antigravity-root-0001"
	const openCodeSession = "opencode-session-0001"

	testCases := []struct {
		name        string
		agentKind   string
		fixtureName string
		expected    expectedRawEvent
	}{
		// ---------------- Claude Code ----------------
		{"claude code session start becomes session_started", "claude-code", "session_start", expectedRawEvent{
			eventKind: capture.KindSessionStarted, originalEventName: "SessionStart", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory}},
		{"claude code user prompt carries the prompt text", "claude-code", "prompt", expectedRawEvent{
			eventKind: capture.KindPrompt, originalEventName: "UserPromptSubmit", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory,
			promptText: fakePromptText}},
		{"claude code bash success records command and output", "claude-code", "shell_success", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "Bash", toolCategory: capture.CategoryShell, commandLine: "go test ./...", commandOutput: fakeTestCommandOutput,
			toolArgumentsMustContain: `"command":"go test ./..."`, resultByteCountIsExpected: true}},
		{"claude code bash failure event uses the error text as output", "claude-code", "shell_failure", expectedRawEvent{
			eventKind: capture.KindToolFailed, originalEventName: "PostToolUseFailure", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "Bash", toolCategory: capture.CategoryShell, commandLine: "go build ./missing",
			commandOutput:            "Exit code 1\n" + fakeBuildFailureMessage,
			toolArgumentsMustContain: `"command":"go build ./missing"`}},
		{"claude code bash non-zero exit in the success event is a failure", "claude-code", "shell_nonzero_exit_in_success_event", expectedRawEvent{
			eventKind: capture.KindToolFailed, originalEventName: "PostToolUse", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "Bash", toolCategory: capture.CategoryShell, commandLine: "grep -r nothing-here .",
			commandOutput: "partial output\ngrep: fake warning", exitStatus: integerPointer(2),
			toolArgumentsMustContain: "nothing-here", resultByteCountIsExpected: true}},
		{"claude code edit counts old and new lines", "claude-code", "file_edit", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "Edit", toolCategory: capture.CategoryEdit, filePath: fakeConfigFilePath,
			linesAdded: integerPointer(2), linesRemoved: integerPointer(1),
			toolArgumentsMustContain: `"old_string":"const retryLimit = 3"`, resultByteCountIsExpected: true}},
		{"claude code write counts the content lines as added", "claude-code", "file_write", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "Write", toolCategory: capture.CategoryEdit, filePath: fakeNotesFilePath, linesAdded: integerPointer(3),
			toolArgumentsMustContain: "NOTES.md", resultByteCountIsExpected: true}},
		{"claude code read records the file path and result size", "claude-code", "read", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "Read", toolCategory: capture.CategoryRead, filePath: fakeConfigFilePath,
			toolArgumentsMustContain: "config.go", resultByteCountIsExpected: true, exactResultByteCount: integerPointer(len(`"file contents here"`))}},
		{"claude code grep keeps the pattern in the tool arguments", "claude-code", "search", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "Grep", toolCategory: capture.CategorySearch,
			toolArgumentsMustContain: `"pattern":"retryLimit"`, resultByteCountIsExpected: true}},
		{"claude code mcp tool is categorised as mcp", "claude-code", "mcp_tool", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "mcp__fake_tracker__create_issue", toolCategory: capture.CategoryMCP,
			toolArgumentsMustContain: "Fake issue title", resultByteCountIsExpected: true}},
		{"claude code failed read keeps the error text", "claude-code", "tool_failure_non_shell", expectedRawEvent{
			eventKind: capture.KindToolFailed, originalEventName: "PostToolUseFailure", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "Read", toolCategory: capture.CategoryRead, filePath: "/fake/projects/example-app/absent.go",
			commandOutput: "File does not exist.", toolArgumentsMustContain: "absent.go"}},
		{"claude code stop becomes turn_ended with the last message", "claude-code", "turn_end", expectedRawEvent{
			eventKind: capture.KindTurnEnded, originalEventName: "Stop", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory,
			lastAssistantMessage: fakeLastMessage}},
		{"claude code stop failure becomes turn_ended", "claude-code", "turn_end_failure", expectedRawEvent{
			eventKind: capture.KindTurnEnded, originalEventName: "StopFailure", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory}},
		{"claude code pre compact becomes compacted", "claude-code", "compact", expectedRawEvent{
			eventKind: capture.KindCompacted, originalEventName: "PreCompact", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory}},
		{"claude code subagent start becomes subagent_started", "claude-code", "subagent_start", expectedRawEvent{
			eventKind: capture.KindSubagentStarted, originalEventName: "SubagentStart", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory}},
		{"claude code subagent stop becomes subagent_ended", "claude-code", "subagent_stop", expectedRawEvent{
			eventKind: capture.KindSubagentEnded, originalEventName: "SubagentStop", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory,
			lastAssistantMessage: "Fake exploration finished."}},
		{"claude code session end becomes session_ended", "claude-code", "session_end", expectedRawEvent{
			eventKind: capture.KindSessionEnded, originalEventName: "SessionEnd", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory}},
		{"claude code unknown event becomes other without error", "claude-code", "unknown_event", expectedRawEvent{
			eventKind: capture.KindOther, originalEventName: "Notification", agentSessionID: claudeSession, workingDirectory: fakeWorkingDirectory}},

		// ---------------- Codex ----------------
		{"codex session start becomes session_started", "codex", "session_start", expectedRawEvent{
			eventKind: capture.KindSessionStarted, originalEventName: "SessionStart", agentSessionID: codexSession, workingDirectory: fakeWorkingDirectory}},
		{"codex user prompt carries the prompt text", "codex", "prompt", expectedRawEvent{
			eventKind: capture.KindPrompt, originalEventName: "UserPromptSubmit", agentSessionID: codexSession, workingDirectory: fakeWorkingDirectory,
			promptText: fakePromptText}},
		{"codex shell command array is joined with spaces", "codex", "shell_success", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: codexSession, workingDirectory: fakeWorkingDirectory,
			toolName: "shell", toolCategory: capture.CategoryShell, commandLine: "bash -lc go test ./...", commandOutput: fakeTestCommandOutput,
			exitStatus: integerPointer(0), toolArgumentsMustContain: `["bash","-lc","go test ./..."]`, resultByteCountIsExpected: true}},
		{"codex exec_command with non-zero exit code is a failure", "codex", "shell_failure", expectedRawEvent{
			eventKind: capture.KindToolFailed, originalEventName: "PostToolUse", agentSessionID: codexSession, workingDirectory: fakeWorkingDirectory,
			toolName: "exec_command", toolCategory: capture.CategoryShell, commandLine: "go build ./missing", commandOutput: fakeBuildFailureMessage,
			exitStatus: integerPointer(1), toolArgumentsMustContain: "go build ./missing", resultByteCountIsExpected: true}},
		{"codex apply_patch update takes path and line counts from the patch", "codex", "file_edit", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: codexSession, workingDirectory: fakeWorkingDirectory,
			toolName: "apply_patch", toolCategory: capture.CategoryEdit, filePath: fakeConfigFilePath,
			linesAdded: integerPointer(2), linesRemoved: integerPointer(1),
			toolArgumentsMustContain: "*** Update File:", resultByteCountIsExpected: true}},
		{"codex apply_patch add file counts every added line", "codex", "file_write", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: codexSession, workingDirectory: fakeWorkingDirectory,
			toolName: "apply_patch", toolCategory: capture.CategoryEdit, filePath: fakeNotesFilePath,
			linesAdded: integerPointer(3), linesRemoved: integerPointer(0),
			toolArgumentsMustContain: "*** Add File:", resultByteCountIsExpected: true}},
		{"codex mcp tool is categorised as mcp", "codex", "mcp_tool", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: codexSession, workingDirectory: fakeWorkingDirectory,
			toolName: "mcp__fake_tracker__create_issue", toolCategory: capture.CategoryMCP,
			toolArgumentsMustContain: "Fake issue title", resultByteCountIsExpected: true}},
		{"codex stop becomes turn_ended with the last message", "codex", "turn_end", expectedRawEvent{
			eventKind: capture.KindTurnEnded, originalEventName: "Stop", agentSessionID: codexSession, workingDirectory: fakeWorkingDirectory,
			lastAssistantMessage: fakeLastMessage}},
		{"codex interrupt becomes turn_ended", "codex", "interrupt", expectedRawEvent{
			eventKind: capture.KindTurnEnded, originalEventName: "Interrupt", agentSessionID: codexSession, workingDirectory: fakeWorkingDirectory}},
		{"codex post compact becomes compacted", "codex", "compact", expectedRawEvent{
			eventKind: capture.KindCompacted, originalEventName: "PostCompact", agentSessionID: codexSession, workingDirectory: fakeWorkingDirectory}},
		{"codex subagent start becomes subagent_started", "codex", "subagent_start", expectedRawEvent{
			eventKind: capture.KindSubagentStarted, originalEventName: "SubagentStart", agentSessionID: codexSession, workingDirectory: fakeWorkingDirectory}},
		{"codex subagent stop becomes subagent_ended", "codex", "subagent_stop", expectedRawEvent{
			eventKind: capture.KindSubagentEnded, originalEventName: "SubagentStop", agentSessionID: codexSession, workingDirectory: fakeWorkingDirectory}},
		{"codex session end becomes session_ended", "codex", "session_end", expectedRawEvent{
			eventKind: capture.KindSessionEnded, originalEventName: "SessionEnd", agentSessionID: codexSession, workingDirectory: fakeWorkingDirectory}},
		{"codex unknown event becomes other without error", "codex", "unknown_event", expectedRawEvent{
			eventKind: capture.KindOther, originalEventName: "PermissionRequest", agentSessionID: codexSession, workingDirectory: fakeWorkingDirectory}},

		// ---------------- Antigravity ----------------
		{"antigravity session start falls back to conversation id and first workspace path", "antigravity", "session_start", expectedRawEvent{
			eventKind: capture.KindSessionStarted, originalEventName: "SessionStart", agentSessionID: "antigravity-only-0003",
			workingDirectory: "/fake/projects/first-workspace"}},
		{"antigravity prompt falls back to last user input", "antigravity", "prompt", expectedRawEvent{
			eventKind: capture.KindPrompt, originalEventName: "UserPromptSubmit", agentSessionID: antigravitySession, workingDirectory: fakeWorkingDirectory,
			promptText: fakePromptText}},
		{"antigravity run_command success records command and output", "antigravity", "shell_success", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: antigravitySession, workingDirectory: fakeWorkingDirectory,
			toolName: "run_command", toolCategory: capture.CategoryShell, commandLine: "go test ./...", commandOutput: fakeTestCommandOutput,
			exitStatus: integerPointer(0), toolArgumentsMustContain: "go test ./...", resultByteCountIsExpected: true}},
		{"antigravity run_command with error text is a failure", "antigravity", "shell_failure", expectedRawEvent{
			eventKind: capture.KindToolFailed, originalEventName: "PostToolUse", agentSessionID: antigravitySession, workingDirectory: fakeWorkingDirectory,
			toolName: "run_command", toolCategory: capture.CategoryShell, commandLine: "go build ./missing", commandOutput: fakeBuildFailureMessage,
			exitStatus: integerPointer(1), toolArgumentsMustContain: "go build ./missing", resultByteCountIsExpected: true}},
		{"antigravity replace_file_content counts target and replacement lines", "antigravity", "file_edit", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: antigravitySession, workingDirectory: fakeWorkingDirectory,
			toolName: "replace_file_content", toolCategory: capture.CategoryEdit, filePath: fakeConfigFilePath,
			linesAdded: integerPointer(2), linesRemoved: integerPointer(1),
			toolArgumentsMustContain: "TargetContent", resultByteCountIsExpected: true}},
		{"antigravity write_to_file counts the content lines as added", "antigravity", "file_write", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: antigravitySession, workingDirectory: fakeWorkingDirectory,
			toolName: "write_to_file", toolCategory: capture.CategoryEdit, filePath: fakeNotesFilePath, linesAdded: integerPointer(3),
			toolArgumentsMustContain: "NOTES.md", resultByteCountIsExpected: true}},
		{"antigravity view_file records the file path", "antigravity", "read", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: antigravitySession, workingDirectory: fakeWorkingDirectory,
			toolName: "view_file", toolCategory: capture.CategoryRead, filePath: fakeConfigFilePath,
			toolArgumentsMustContain: "config.go", resultByteCountIsExpected: true, exactResultByteCount: integerPointer(len(`"file contents here"`))}},
		{"antigravity grep_search keeps the query in the tool arguments", "antigravity", "search", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: antigravitySession, workingDirectory: fakeWorkingDirectory,
			toolName: "grep_search", toolCategory: capture.CategorySearch,
			toolArgumentsMustContain: `"Query":"retryLimit"`, resultByteCountIsExpected: true}},
		{"antigravity server-separated tool name is categorised as mcp", "antigravity", "mcp_tool", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "PostToolUse", agentSessionID: antigravitySession, workingDirectory: fakeWorkingDirectory,
			toolName: "fake_tracker:create_issue", toolCategory: capture.CategoryMCP,
			toolArgumentsMustContain: "Fake issue title", resultByteCountIsExpected: true}},
		{"antigravity stop of a child conversation is a subagent end", "antigravity", "turn_end", expectedRawEvent{
			eventKind: capture.KindSubagentEnded, originalEventName: "Stop", agentSessionID: antigravitySession, workingDirectory: fakeWorkingDirectory}},
		{"antigravity pre tool use becomes other", "antigravity", "pre_tool_use", expectedRawEvent{
			eventKind: capture.KindOther, originalEventName: "PreToolUse", agentSessionID: antigravitySession, workingDirectory: fakeWorkingDirectory}},
		{"antigravity unknown event becomes other without error", "antigravity", "unknown_event", expectedRawEvent{
			eventKind: capture.KindOther, originalEventName: "SomethingBrandNew", agentSessionID: antigravitySession, workingDirectory: fakeWorkingDirectory}},

		// ---------------- OpenCode ----------------
		{"opencode session created becomes session_started with payload timestamp", "opencode", "session_start", expectedRawEvent{
			eventKind: capture.KindSessionStarted, originalEventName: "session.created", agentSessionID: openCodeSession, workingDirectory: fakeWorkingDirectory,
			occurredAt: openCodeFixtureTime}},
		{"opencode prompt carries the prompt text", "opencode", "prompt", expectedRawEvent{
			eventKind: capture.KindPrompt, originalEventName: "prompt", agentSessionID: openCodeSession, workingDirectory: fakeWorkingDirectory,
			promptText: fakePromptText, occurredAt: openCodeFixtureTime}},
		{"opencode bash completed records command and output", "opencode", "shell_success", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "tool.execute.after", agentSessionID: openCodeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "bash", toolCategory: capture.CategoryShell, commandLine: "go test ./...", commandOutput: fakeTestCommandOutput,
			toolArgumentsMustContain: `"command":"go test ./..."`, resultByteCountIsExpected: true, occurredAt: openCodeFixtureTime}},
		{"opencode bash with error status is a failure with the error text", "opencode", "shell_failure", expectedRawEvent{
			eventKind: capture.KindToolFailed, originalEventName: "tool.execute.after", agentSessionID: openCodeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "bash", toolCategory: capture.CategoryShell, commandLine: "go build ./missing", commandOutput: fakeBuildFailureMessage,
			toolArgumentsMustContain: "go build ./missing", occurredAt: openCodeFixtureTime}},
		{"opencode edit counts old and new lines from camelCase fields", "opencode", "file_edit", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "tool.execute.after", agentSessionID: openCodeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "edit", toolCategory: capture.CategoryEdit, filePath: fakeConfigFilePath,
			linesAdded: integerPointer(2), linesRemoved: integerPointer(1),
			toolArgumentsMustContain: "oldString", resultByteCountIsExpected: true, occurredAt: openCodeFixtureTime}},
		{"opencode write counts the content lines as added", "opencode", "file_write", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "tool.execute.after", agentSessionID: openCodeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "write", toolCategory: capture.CategoryEdit, filePath: fakeNotesFilePath, linesAdded: integerPointer(3),
			toolArgumentsMustContain: "NOTES.md", resultByteCountIsExpected: true, occurredAt: openCodeFixtureTime}},
		{"opencode read records the file path", "opencode", "read", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "tool.execute.after", agentSessionID: openCodeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "read", toolCategory: capture.CategoryRead, filePath: fakeConfigFilePath,
			toolArgumentsMustContain: "config.go", resultByteCountIsExpected: true, occurredAt: openCodeFixtureTime}},
		{"opencode grep keeps the pattern in the tool arguments", "opencode", "search", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "tool.execute.after", agentSessionID: openCodeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "grep", toolCategory: capture.CategorySearch,
			toolArgumentsMustContain: `"pattern":"retryLimit"`, resultByteCountIsExpected: true, occurredAt: openCodeFixtureTime}},
		{"opencode underscore-named mcp tool cannot be told apart and is other", "opencode", "mcp_tool", expectedRawEvent{
			eventKind: capture.KindToolSucceeded, originalEventName: "tool.execute.after", agentSessionID: openCodeSession, workingDirectory: fakeWorkingDirectory,
			toolName: "fake_tracker_create_issue", toolCategory: capture.CategoryOther,
			toolArgumentsMustContain: "Fake issue title", resultByteCountIsExpected: true, occurredAt: openCodeFixtureTime}},
		{"opencode session idle becomes turn_ended with the last message", "opencode", "turn_end", expectedRawEvent{
			eventKind: capture.KindTurnEnded, originalEventName: "session.idle", agentSessionID: openCodeSession, workingDirectory: fakeWorkingDirectory,
			lastAssistantMessage: fakeLastMessage, occurredAt: openCodeFixtureTime}},
		{"opencode session compaction becomes compacted", "opencode", "compact", expectedRawEvent{
			eventKind: capture.KindCompacted, originalEventName: "session.compaction", agentSessionID: openCodeSession, workingDirectory: fakeWorkingDirectory,
			occurredAt: openCodeFixtureTime}},
		{"opencode session deleted becomes session_ended", "opencode", "session_end", expectedRawEvent{
			eventKind: capture.KindSessionEnded, originalEventName: "session.deleted", agentSessionID: openCodeSession, workingDirectory: fakeWorkingDirectory,
			occurredAt: openCodeFixtureTime}},
		{"opencode unknown event becomes other without error", "opencode", "unknown_event", expectedRawEvent{
			eventKind: capture.KindOther, originalEventName: "session.updated", agentSessionID: openCodeSession, workingDirectory: fakeWorkingDirectory,
			occurredAt: openCodeFixtureTime}},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			agentAdapter, adapterExists := For(testCase.agentKind)
			if !adapterExists {
				t.Fatalf("For(%q) returned no adapter", testCase.agentKind)
			}
			if agentAdapter.Kind() != testCase.agentKind {
				t.Fatalf("Kind() = %q, want %q", agentAdapter.Kind(), testCase.agentKind)
			}
			rawEvent, err := agentAdapter.Normalise(loadHookFixture(t, testCase.agentKind, testCase.fixtureName), fixedRecorderTime)
			if err != nil {
				t.Fatalf("Normalise returned an unexpected error: %v", err)
			}
			expected := testCase.expected
			assertStringEqual(t, "AgentKind", rawEvent.AgentKind, testCase.agentKind)
			assertStringEqual(t, "AgentSessionID", rawEvent.AgentSessionID, expected.agentSessionID)
			assertStringEqual(t, "EventKind", rawEvent.EventKind, expected.eventKind)
			assertStringEqual(t, "OriginalEventName", rawEvent.OriginalEventName, expected.originalEventName)
			assertStringEqual(t, "WorkingDirectory", rawEvent.WorkingDirectory, expected.workingDirectory)
			assertStringEqual(t, "ToolName", rawEvent.ToolName, expected.toolName)
			assertStringEqual(t, "ToolCategory", rawEvent.ToolCategory, expected.toolCategory)
			assertStringEqual(t, "PromptText", rawEvent.PromptText, expected.promptText)
			assertStringEqual(t, "CommandLine", rawEvent.CommandLine, expected.commandLine)
			assertStringEqual(t, "CommandOutput", rawEvent.CommandOutput, expected.commandOutput)
			assertStringEqual(t, "FilePath", rawEvent.FilePath, expected.filePath)
			assertStringEqual(t, "LastAssistantMessage", rawEvent.LastAssistantMessage, expected.lastAssistantMessage)
			assertOptionalIntegerEqual(t, "ExitStatus", rawEvent.ExitStatus, expected.exitStatus)
			assertOptionalIntegerEqual(t, "LinesAdded", rawEvent.LinesAdded, expected.linesAdded)
			assertOptionalIntegerEqual(t, "LinesRemoved", rawEvent.LinesRemoved, expected.linesRemoved)

			if expected.toolArgumentsMustContain == "" {
				assertStringEqual(t, "ToolArguments", rawEvent.ToolArguments, "")
			} else if !strings.Contains(rawEvent.ToolArguments, expected.toolArgumentsMustContain) {
				t.Errorf("ToolArguments = %q, want it to contain %q", rawEvent.ToolArguments, expected.toolArgumentsMustContain)
			}
			switch {
			case !expected.resultByteCountIsExpected:
				assertOptionalIntegerEqual(t, "ResultByteCount", rawEvent.ResultByteCount, nil)
			case rawEvent.ResultByteCount == nil || *rawEvent.ResultByteCount <= 0:
				t.Errorf("ResultByteCount should be a positive count, got %v", rawEvent.ResultByteCount)
			case expected.exactResultByteCount != nil:
				assertOptionalIntegerEqual(t, "ResultByteCount", rawEvent.ResultByteCount, expected.exactResultByteCount)
			}

			expectedOccurredAt := expected.occurredAt
			if expectedOccurredAt.IsZero() {
				expectedOccurredAt = fixedRecorderTime
			}
			if !rawEvent.OccurredAt.Equal(expectedOccurredAt) {
				t.Errorf("OccurredAt = %v, want %v", rawEvent.OccurredAt, expectedOccurredAt)
			}
		})
	}
}

func TestNormaliseReturnsErrorForMalformedJSONForEveryAgent(t *testing.T) {
	for _, agentKind := range Kinds() {
		t.Run(agentKind, func(t *testing.T) {
			agentAdapter, _ := For(agentKind)
			for _, malformedPayload := range []string{`{"session_id": `, ``, `null`, `["not","an","object"]`, `not json`} {
				if rawEvent, err := agentAdapter.Normalise([]byte(malformedPayload), fixedRecorderTime); err == nil {
					t.Errorf("Normalise(%q) = %+v, want an error", malformedPayload, rawEvent)
				}
			}
		})
	}
}

func TestNormaliseReturnsErrorWhenSessionIdentifierIsMissing(t *testing.T) {
	payloadsWithoutSessionIdentifier := map[string]string{
		"claude-code": `{"hook_event_name":"SessionStart","cwd":"/fake/projects/example-app"}`,
		"codex":       `{"hook_event_name":"SessionStart","cwd":"/fake/projects/example-app","session_id":""}`,
		"antigravity": `{"hookEventName":"SessionStart","cwd":"/fake/projects/example-app"}`,
		"grok":        `{"hook_event_name":"sessionStart","workspace_roots":["/fake/projects/example-app"]}`,
		"opencode":    `{"event":"session.created","directory":"/fake/projects/example-app"}`,
	}
	for agentKind, payload := range payloadsWithoutSessionIdentifier {
		t.Run(agentKind, func(t *testing.T) {
			agentAdapter, _ := For(agentKind)
			if rawEvent, err := agentAdapter.Normalise([]byte(payload), fixedRecorderTime); err == nil {
				t.Errorf("Normalise = %+v, want an error for a payload without a session identifier", rawEvent)
			}
		})
	}
}

func TestForReturnsFalseForUnknownAgentKind(t *testing.T) {
	if agentAdapter, adapterExists := For("nope"); adapterExists || agentAdapter != nil {
		t.Errorf("For(\"nope\") = %v, %v; want nil, false", agentAdapter, adapterExists)
	}
}

func TestKindsReturnsEveryAgentKindSorted(t *testing.T) {
	expectedKinds := []string{"antigravity", "claude-code", "codex", "grok", "opencode"}
	if actualKinds := Kinds(); !reflect.DeepEqual(actualKinds, expectedKinds) {
		t.Errorf("Kinds() = %v, want %v", actualKinds, expectedKinds)
	}
}

func TestNormaliseJoinsShellCommandArrayWithSpaces(t *testing.T) {
	payloadsWithCommandArray := map[string]string{
		"claude-code": `{"session_id":"s","hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":["echo","fake","words"]}}`,
		"codex":       `{"session_id":"s","hook_event_name":"PostToolUse","tool_name":"local_shell","tool_input":{"command":["echo","fake","words"]}}`,
		"antigravity": `{"conversationId":"s","hookEventName":"PostToolUse","toolCall":{"name":"run_command","args":{"command":["echo","fake","words"]}}}`,
		"opencode":    `{"session_id":"s","event":"tool.execute.after","tool":"bash","status":"completed","input":{"command":["echo","fake","words"]}}`,
	}
	for agentKind, payload := range payloadsWithCommandArray {
		t.Run(agentKind, func(t *testing.T) {
			agentAdapter, _ := For(agentKind)
			rawEvent, err := agentAdapter.Normalise([]byte(payload), fixedRecorderTime)
			if err != nil {
				t.Fatalf("Normalise returned an unexpected error: %v", err)
			}
			assertStringEqual(t, "CommandLine", rawEvent.CommandLine, "echo fake words")
			assertStringEqual(t, "ToolCategory", rawEvent.ToolCategory, capture.CategoryShell)
			assertStringEqual(t, "EventKind", rawEvent.EventKind, capture.KindToolSucceeded)
		})
	}
}

func TestCodexDecidesToolFailureFromTheResponse(t *testing.T) {
	testCases := []struct {
		name              string
		toolResponseJSON  string
		expectedEventKind string
	}{
		{"success false is a failure", `{"success":false,"output":"fake refusal"}`, capture.KindToolFailed},
		{"error text present is a failure", `{"error":"fake tool exploded"}`, capture.KindToolFailed},
		{"camelCase exitCode non-zero is a failure", `{"output":"","exitCode":3}`, capture.KindToolFailed},
		{"empty error and success true is a success", `{"success":true,"error":""}`, capture.KindToolSucceeded},
		{"null error is a success", `{"error":null,"output":"fine"}`, capture.KindToolSucceeded},
		{"plain string response is a success", `"plain fake output"`, capture.KindToolSucceeded},
	}
	codexAdapter, _ := For("codex")
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			payload := `{"session_id":"s","hook_event_name":"PostToolUse","tool_name":"mcp__fake_tracker__create_issue","tool_input":{},"tool_response":` + testCase.toolResponseJSON + `}`
			rawEvent, err := codexAdapter.Normalise([]byte(payload), fixedRecorderTime)
			if err != nil {
				t.Fatalf("Normalise returned an unexpected error: %v", err)
			}
			assertStringEqual(t, "EventKind", rawEvent.EventKind, testCase.expectedEventKind)
		})
	}
}

func TestOpenCodeFallsBackToRecorderTimeWhenTimestampIsAbsentOrInvalid(t *testing.T) {
	openCodeAdapter, _ := For("opencode")
	for _, payload := range []string{
		`{"event":"session.created","session_id":"s"}`,
		`{"event":"session.created","session_id":"s","timestamp":"yesterday-ish"}`,
	} {
		rawEvent, err := openCodeAdapter.Normalise([]byte(payload), fixedRecorderTime)
		if err != nil {
			t.Fatalf("Normalise(%s) returned an unexpected error: %v", payload, err)
		}
		if !rawEvent.OccurredAt.Equal(fixedRecorderTime) {
			t.Errorf("OccurredAt = %v, want the recorder time %v", rawEvent.OccurredAt, fixedRecorderTime)
		}
	}
}

func TestCategoriseToolNameCoversEveryCategory(t *testing.T) {
	expectedCategoryByToolName := map[string]string{
		"Bash": capture.CategoryShell, "shell": capture.CategoryShell, "exec_command": capture.CategoryShell,
		"run_command": capture.CategoryShell, "run_terminal_cmd": capture.CategoryShell, "bash": capture.CategoryShell, "local_shell": capture.CategoryShell,
		"Edit": capture.CategoryEdit, "Write": capture.CategoryEdit, "MultiEdit": capture.CategoryEdit, "NotebookEdit": capture.CategoryEdit,
		"apply_patch": capture.CategoryEdit, "write_file": capture.CategoryEdit, "replace": capture.CategoryEdit,
		"edit": capture.CategoryEdit, "write": capture.CategoryEdit, "patch": capture.CategoryEdit,
		"Read": capture.CategoryRead, "read_file": capture.CategoryRead, "view_file": capture.CategoryRead, "read": capture.CategoryRead,
		"Grep": capture.CategorySearch, "Glob": capture.CategorySearch, "grep": capture.CategorySearch, "glob": capture.CategorySearch,
		"list": capture.CategorySearch, "search": capture.CategorySearch, "find": capture.CategorySearch,
		"WebFetch": capture.CategoryWeb, "WebSearch": capture.CategoryWeb, "web_fetch": capture.CategoryWeb,
		"web_search": capture.CategoryWeb, "webfetch": capture.CategoryWeb, "websearch": capture.CategoryWeb,
		"mcp__fake_server__fake_tool": capture.CategoryMCP, "fake_server.fake_tool": capture.CategoryMCP, "fake_server:fake_tool": capture.CategoryMCP,
		"TodoWrite": capture.CategoryOther, "Task": capture.CategoryOther, "": capture.CategoryOther,
	}
	for toolName, expectedCategory := range expectedCategoryByToolName {
		if actualCategory := categoriseToolName(toolName); actualCategory != expectedCategory {
			t.Errorf("categoriseToolName(%q) = %q, want %q", toolName, actualCategory, expectedCategory)
		}
	}
}

func TestCountLinesOfText(t *testing.T) {
	expectedLineCountByText := map[string]int{
		"":                 0,
		"one":              1,
		"one\n":            1,
		"one\ntwo":         2,
		"one\ntwo\n":       2,
		"one\n\nthree\n":   3,
		"\n":               1,
		"windows\r\nlines": 2,
	}
	for text, expectedLineCount := range expectedLineCountByText {
		if actualLineCount := countLinesOfText(text); actualLineCount != expectedLineCount {
			t.Errorf("countLinesOfText(%q) = %d, want %d", text, actualLineCount, expectedLineCount)
		}
	}
}

func TestCountPatchLinesIgnoresFileHeaders(t *testing.T) {
	unifiedDiff := "--- a/fake.go\n+++ b/fake.go\n@@ -1,2 +1,3 @@\n unchanged\n-removed line\n+added line one\n+added line two\n"
	linesAdded, linesRemoved := countPatchLines(unifiedDiff)
	if linesAdded != 2 || linesRemoved != 1 {
		t.Errorf("countPatchLines = +%d -%d, want +2 -1", linesAdded, linesRemoved)
	}
}

func TestMultiEditSumsLineCountsAcrossEdits(t *testing.T) {
	payload := `{"session_id":"s","hook_event_name":"PostToolUse","tool_name":"MultiEdit","tool_input":{"file_path":"/fake/projects/example-app/config.go","edits":[{"old_string":"a","new_string":"a\nb"},{"old_string":"c\nd","new_string":"e"}]}}`
	claudeCodeAdapter, _ := For("claude-code")
	rawEvent, err := claudeCodeAdapter.Normalise([]byte(payload), fixedRecorderTime)
	if err != nil {
		t.Fatalf("Normalise returned an unexpected error: %v", err)
	}
	assertStringEqual(t, "FilePath", rawEvent.FilePath, fakeConfigFilePath)
	assertOptionalIntegerEqual(t, "LinesAdded", rawEvent.LinesAdded, integerPointer(3))
	assertOptionalIntegerEqual(t, "LinesRemoved", rawEvent.LinesRemoved, integerPointer(3))
}

func TestCodexPromptsNobodyTypedAreNotRecordedAsPrompts(t *testing.T) {
	for prompt, wantKind := range map[string]string{
		"This is an app-generated request for a suggested next user message. The user did not write this message.": capture.KindOther,
		"The following is the Codex agent history added since your last approval assessment.":                      capture.KindOther,
		"The following is the Codex agent history whose request action you are assessing.":                         capture.KindOther,
		"<heartbeat>\n  <automation_id>daily</automation_id>\n</heartbeat>":                                        capture.KindOther,
		"Why does <heartbeat> appear in my log?":                                                                   capture.KindPrompt,
	} {
		payload, err := json.Marshal(map[string]any{"session_id": "s1", "hook_event_name": "UserPromptSubmit", "cwd": "/fake", "prompt": prompt})
		if err != nil {
			t.Fatal(err)
		}
		codex, _ := For(KindCodex)
		rawEvent, err := codex.Normalise(payload, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if rawEvent.EventKind != wantKind || (wantKind == capture.KindOther && rawEvent.PromptText != "") {
			t.Errorf("%q: kind %q, text %q", prompt, rawEvent.EventKind, rawEvent.PromptText)
		}
	}
}
