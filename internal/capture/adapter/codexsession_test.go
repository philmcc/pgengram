package adapter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/philmcc/pgengram/internal/capture"
)

// codexShellPayload has the shape codex-cli 0.180 really sends: the response
// is only the command's output.
func codexShellPayload(sessionFilePath, toolUseID string) []byte {
	payload, _ := json.Marshal(map[string]any{"session_id": "s", "turn_id": "t", "transcript_path": sessionFilePath, "cwd": "/fake/project",
		"hook_event_name": "PostToolUse", "model": "fake", "permission_mode": "default", "tool_name": "Bash",
		"tool_input": map[string]any{"command": "go build ./missing"}, "tool_response": "directory not found\n", "tool_use_id": toolUseID})
	return payload
}

func TestCodexShellOutcomeIsReadFromTheSessionFileByCallID(t *testing.T) {
	const entry = `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"%ID%","status":"x","aggregated_output":"directory not found\n","exit_code":%CODE%}}}` + "\n"
	line := func(callID, code string) string {
		return strings.NewReplacer("%ID%", callID, "%CODE%", code).Replace(entry)
	}
	sessionFilePath := filepath.Join(t.TempDir(), "rollout-fake.jsonl")
	contents := strings.Repeat(`{"padding":"`+strings.Repeat("x", 1000)+`"}`+"\n", 700) +
		line("exec-failed", "1") + line("exec-passed", "0") + `{"payload":{"item":{"type":"AgentMessage","id":"exec-mentioned"}}}` + "\n" + "not json exec-broken\n"
	if err := os.WriteFile(sessionFilePath, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	one, zero := 1, 0
	for _, testCase := range []struct {
		name, path, callID, wantKind string
		wantExit                     *int
	}{
		{"failed call", sessionFilePath, "exec-failed", capture.KindToolFailed, &one},
		{"passed call", sessionFilePath, "exec-passed", capture.KindToolSucceeded, &zero},
		{"id only mentioned elsewhere", sessionFilePath, "exec-mentioned", capture.KindToolSucceeded, nil},
		{"broken line", sessionFilePath, "exec-broken", capture.KindToolSucceeded, nil},
		{"no session file, as with --ephemeral", "", "exec-failed", capture.KindToolSucceeded, nil},
		{"missing file", sessionFilePath + ".gone.jsonl", "exec-failed", capture.KindToolSucceeded, nil},
		{"a directory", filepath.Dir(sessionFilePath), "exec-failed", capture.KindToolSucceeded, nil},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			rawEvent, err := codexAdapter{}.Normalise(codexShellPayload(testCase.path, testCase.callID), fixedRecorderTime)
			if err != nil {
				t.Fatal(err)
			}
			assertStringEqual(t, "EventKind", rawEvent.EventKind, testCase.wantKind)
			assertStringEqual(t, "CommandOutput", rawEvent.CommandOutput, "directory not found\n")
			assertOptionalIntegerEqual(t, "ExitStatus", rawEvent.ExitStatus, testCase.wantExit)
		})
	}
}

func TestCodexPatchOutcomeIsReadFromItsResponseText(t *testing.T) {
	for exitCode, wantKind := range map[string]string{"0": capture.KindToolSucceeded, "1": capture.KindToolFailed} {
		payload, _ := json.Marshal(map[string]any{"session_id": "s", "cwd": "/fake/project", "hook_event_name": "PostToolUse", "tool_name": "apply_patch",
			"tool_input":    map[string]any{"command": "*** Begin Patch\n*** Update File: notes.txt\n@@\n-two\n+three\n*** End Patch"},
			"tool_response": "Exit code: " + exitCode + "\nWall time: 0 seconds\nOutput:\nM notes.txt\n"})
		rawEvent, err := codexAdapter{}.Normalise(payload, fixedRecorderTime)
		if err != nil {
			t.Fatal(err)
		}
		assertStringEqual(t, "EventKind", rawEvent.EventKind, wantKind)
		assertStringEqual(t, "FilePath", rawEvent.FilePath, "notes.txt")
	}
}
