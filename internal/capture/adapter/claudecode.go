package adapter

import (
	"strings"
	"time"

	"github.com/philmcc/pgengram/internal/capture"
)

// claudeCodeAdapter reads Claude Code hook payloads: snake_case JSON with
// `session_id`, `cwd` and `hook_event_name` on every event.
type claudeCodeAdapter struct{}

// claudeCodeEventKindByHookEventName maps hook event names to event kinds.
// PostToolUse and PostToolUseFailure are handled separately as tool events.
var claudeCodeEventKindByHookEventName = map[string]string{
	"SessionStart":     capture.KindSessionStarted,
	"UserPromptSubmit": capture.KindPrompt,
	"Stop":             capture.KindTurnEnded,
	"StopFailure":      capture.KindTurnEnded,
	"PreCompact":       capture.KindCompacted,
	"PostCompact":      capture.KindCompacted,
	"SubagentStart":    capture.KindSubagentStarted,
	"SubagentStop":     capture.KindSubagentEnded,
	"SessionEnd":       capture.KindSessionEnded,
}

// Kind returns "claude-code".
func (claudeCodeAdapter) Kind() string { return KindClaudeCode }

// Normalise maps one Claude Code hook payload to a RawEvent.
func (claudeCodeAdapter) Normalise(payload []byte, now time.Time) (*capture.RawEvent, error) {
	payloadFields, err := decodePayloadObject(payload)
	if err != nil {
		return nil, err
	}
	hookEventName := payloadFields.stringValue("hook_event_name")
	rawEvent, err := newRawEvent(KindClaudeCode, payloadFields.stringValue("session_id"), hookEventName,
		claudeCodeEventKindByHookEventName[hookEventName], payloadFields.stringValue("cwd"), now)
	if err != nil {
		return nil, err
	}

	switch hookEventName {
	case "PostToolUse", "PostToolUseFailure":
		applyToolCallDetails(rawEvent, toolCallDetails{
			toolName:         payloadFields.stringValue("tool_name"),
			toolInput:        payloadFields.rawValue("tool_input"),
			toolResponse:     payloadFields.rawValue("tool_response"),
			errorText:        errorTextFromRawValue(payloadFields.rawValue("error")),
			reportedAsFailed: hookEventName == "PostToolUseFailure",
		})
	case "UserPromptSubmit":
		rawEvent.PromptText = payloadFields.stringValue("prompt")
		if isClaudeCodeAutomatedPrompt(rawEvent.PromptText) {
			// Nobody typed this, so it must not become the "last request".
			rawEvent.EventKind, rawEvent.OriginalEventName, rawEvent.PromptText = capture.KindOther, "TaskNotification", ""
		}
	case "Stop", "StopFailure", "SubagentStop":
		rawEvent.LastAssistantMessage = payloadFields.stringValue("last_assistant_message")
	}
	return rawEvent, nil
}

// automatedPromptPrefixes begin the messages Claude Code submits itself.
var automatedPromptPrefixes = []string{"<task-notification>", "[SYSTEM NOTIFICATION - NOT USER INPUT]", "<agent-message",
	"Another Claude session sent a message:"}

// isClaudeCodeAutomatedPrompt reports whether a submitted prompt is Claude
// Code's own notice that a background task changed state, or a message from
// another agent. Claude Code submits these through the same hook as text the
// person typed.
func isClaudeCodeAutomatedPrompt(promptText string) bool {
	trimmedPrompt := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(promptText), "<system-reminder>"))
	for _, prefix := range automatedPromptPrefixes {
		if strings.HasPrefix(trimmedPrompt, prefix) {
			return true
		}
	}
	return false
}
