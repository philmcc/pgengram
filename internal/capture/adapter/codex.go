package adapter

import (
	"strings"
	"time"

	"github.com/philmcc/pgengram/internal/capture"
)

// codexAdapter reads Codex hook payloads: snake_case JSON with `session_id`,
// `cwd`, `hook_event_name`, `model` and `turn_id`. Codex has no failure event,
// so a tool failure is decided from the tool response or, for a shell command
// whose response is only its output, from Codex's session file.
type codexAdapter struct{}

// codexEventKindByHookEventName maps hook event names to event kinds.
// PostToolUse is handled separately as the tool event.
var codexEventKindByHookEventName = map[string]string{
	"SessionStart":     capture.KindSessionStarted,
	"SessionEnd":       capture.KindSessionEnded,
	"UserPromptSubmit": capture.KindPrompt,
	"PreCompact":       capture.KindCompacted,
	"PostCompact":      capture.KindCompacted,
	"SubagentStart":    capture.KindSubagentStarted,
	"SubagentStop":     capture.KindSubagentEnded,
	"Stop":             capture.KindTurnEnded,
	"Interrupt":        capture.KindTurnEnded,
}

// Kind returns "codex".
func (codexAdapter) Kind() string { return KindCodex }

// Normalise maps one Codex hook payload to a RawEvent.
func (codexAdapter) Normalise(payload []byte, now time.Time) (*capture.RawEvent, error) {
	payloadFields, err := decodePayloadObject(payload)
	if err != nil {
		return nil, err
	}
	hookEventName := payloadFields.stringValue("hook_event_name")
	rawEvent, err := newRawEvent(KindCodex, payloadFields.stringValue("session_id"), hookEventName,
		codexEventKindByHookEventName[hookEventName], payloadFields.stringValue("cwd"), now)
	if err != nil {
		return nil, err
	}

	switch hookEventName {
	case "PostToolUse":
		toolResponse := payloadFields.rawValue("tool_response")
		errorText := errorTextFromRawValue(payloadFields.rawValue("error"))
		if errorText == "" {
			errorText = errorTextFromRawValue(objectFromRawValue(toolResponse).rawValue("error"))
		}
		toolName := payloadFields.stringValue("tool_name")
		var exitStatus *int
		if responseText, isPlainText := stringFromRawValue(toolResponse); isPlainText {
			if categoriseToolName(toolName) == capture.CategoryShell {
				exitStatus = exitStatusFromCodexSession(payloadFields.stringValue("transcript_path"), payloadFields.stringValue("tool_use_id"))
			} else {
				exitStatus = exitStatusFromCodexText(responseText)
			}
		}
		applyToolCallDetails(rawEvent, toolCallDetails{
			toolName:         toolName,
			toolInput:        payloadFields.rawValue("tool_input"),
			toolResponse:     toolResponse,
			errorText:        errorText,
			reportedAsFailed: errorText != "" || responseIndicatesFailure(toolResponse) || exitStatus != nil && *exitStatus != 0,
		})
		if rawEvent.ToolCategory == capture.CategoryShell && exitStatus != nil {
			rawEvent.ExitStatus = exitStatus
		}
	case "UserPromptSubmit":
		rawEvent.PromptText = payloadFields.stringValue("prompt")
		if isCodexAutomatedPrompt(rawEvent.PromptText) {
			// Nobody typed this, so it must not become the "last request".
			rawEvent.EventKind, rawEvent.OriginalEventName, rawEvent.PromptText = capture.KindOther, "AutomatedPrompt", ""
		}
	case "Stop", "SubagentStop":
		rawEvent.LastAssistantMessage = payloadFields.stringValue("last_assistant_message")
	}
	return rawEvent, nil
}

// codexAutomatedPromptPrefixes begin what the Codex app submits itself: a
// request to suggest the next message, a review of an action that needs
// approval, and a scheduled run.
var codexAutomatedPromptPrefixes = []string{"This is an app-generated request for", "The following is the Codex agent history", "<heartbeat>"}

func isCodexAutomatedPrompt(promptText string) bool {
	trimmedPrompt := strings.TrimSpace(promptText)
	for _, prefix := range codexAutomatedPromptPrefixes {
		if strings.HasPrefix(trimmedPrompt, prefix) {
			return true
		}
	}
	return false
}
