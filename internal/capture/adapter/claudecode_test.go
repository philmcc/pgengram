package adapter

import (
	"encoding/json"
	"testing"

	"github.com/philmcc/pgengram/internal/capture"
)

func TestClaudeCodeBackgroundTaskNoticeIsNotRecordedAsAPrompt(t *testing.T) {
	for prompt, wantKind := range map[string]string{
		"<task-notification>\n<task-id>b1</task-id>\n</task-notification>":   capture.KindOther,
		"[SYSTEM NOTIFICATION - NOT USER INPUT]\nThis is an automated event": capture.KindOther,
		"Why does <task-notification> appear in my log?":                     capture.KindPrompt,
	} {
		payload, _ := json.Marshal(map[string]any{"session_id": "s", "cwd": "/fake/project", "hook_event_name": "UserPromptSubmit", "prompt": prompt})
		rawEvent, err := claudeCodeAdapter{}.Normalise(payload, fixedRecorderTime)
		if err != nil {
			t.Fatal(err)
		}
		assertStringEqual(t, "EventKind", rawEvent.EventKind, wantKind)
		if (rawEvent.PromptText != "") != (wantKind == capture.KindPrompt) {
			t.Errorf("PromptText = %q for kind %s", rawEvent.PromptText, wantKind)
		}
	}
}

func TestMessagesClaudeCodeSubmitsItselfAreNotPromptsButQuotingOneIs(t *testing.T) {
	for promptText, wantAutomated := range map[string]bool{
		"<agent-message from=\"a1\">\nreport</agent-message>":                        true,
		"Another Claude session sent a message:\n<agent-message from=\"a1\">":        true,
		"<system-reminder>\n[SYSTEM NOTIFICATION - NOT USER INPUT]\nA task finished": true,
		"<task-notification>done</task-notification>":                                true,
		"Why did I get an <agent-message from=x>?":                                   false,
		"<system-reminder> tags: what are they?":                                     false,
	} {
		if got := isClaudeCodeAutomatedPrompt(promptText); got != wantAutomated {
			t.Errorf("%q: got %v, want %v", promptText, got, wantAutomated)
		}
	}
}
