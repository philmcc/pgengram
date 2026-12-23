package adapter

import (
	"encoding/json"
	"time"

	"github.com/philmcc/pgengram/internal/capture"
)

// grokAdapter reads Grok Build hook payloads. Grok Build's desktop app is
// built on Cursor and reads ~/.cursor/hooks.json: snake_case JSON with
// `conversation_id`, `hook_event_name` (camelCase values), `workspace_roots`
// and `cursor_version` on every event. Its terminal program reads the same
// file and sends `sessionId`, `hookEventName` and `toolName`; field lookups
// ignore case and underscores, so both arrive here alike.
type grokAdapter struct{}

// grokEventKindByEventName is keyed by the normalised event name.
var grokEventKindByEventName = map[string]string{
	"sessionstart":       capture.KindSessionStarted,
	"beforesubmitprompt": capture.KindPrompt,
	"userpromptsubmit":   capture.KindPrompt,
	"stop":               capture.KindTurnEnded,
	"stopfailure":        capture.KindTurnEnded,
	"precompact":         capture.KindCompacted,
	"subagentstop":       capture.KindSubagentEnded,
	"sessionend":         capture.KindSessionEnded,
}

// Kind returns "grok".
func (grokAdapter) Kind() string { return KindGrok }

// Normalise maps one Grok Build hook payload to a RawEvent. The reply arrives
// in its own afterAgentResponse event, before the stop that ends the turn, so
// it is returned as a draft for the recorder to keep until then.
func (grokAdapter) Normalise(payload []byte, now time.Time) (*capture.RawEvent, error) {
	payloadFields, err := decodePayloadObject(payload)
	if err != nil {
		return nil, err
	}
	hookEventName := payloadFields.stringValue("hook_event_name")
	eventKey := normaliseFieldName(hookEventName)
	rawEvent, err := newRawEvent(KindGrok, payloadFields.stringValue("conversation_id", "session_id"), hookEventName,
		grokEventKindByEventName[eventKey], workspaceDirectory(payloadFields), now)
	if err != nil {
		return nil, err
	}
	switch eventKey {
	case "posttooluse", "posttoolusefailure":
		errorText := errorTextFromRawValue(payloadFields.rawValue("error_message", "error"))
		applyToolCallDetails(rawEvent, toolCallDetails{
			toolName:         payloadFields.stringValue("tool_name"),
			toolInput:        payloadFields.rawValue("tool_input"),
			toolResponse:     unwrapJSONText(payloadFields.rawValue("tool_output", "tool_response", "tool_result")),
			errorText:        errorText,
			reportedAsFailed: eventKey == "posttoolusefailure",
		})
	case "beforesubmitprompt", "userpromptsubmit":
		rawEvent.PromptText = payloadFields.stringValue("prompt")
	case "afteragentresponse":
		rawEvent.LastAssistantMessage = payloadFields.stringValue("text")
		rawEvent.IsClosingMessageDraft = true
	case "stop", "stopfailure":
		rawEvent.LastAssistantMessage = payloadFields.stringValue("last_assistant_message")
	}
	return rawEvent, nil
}

// unwrapJSONText returns the object inside a JSON string that itself holds a
// JSON object, as Grok Build sends tool output; anything else is unchanged.
func unwrapJSONText(rawValue json.RawMessage) json.RawMessage {
	if text, isString := stringFromRawValue(rawValue); isString && objectFromRawValue(json.RawMessage(text)) != nil {
		return json.RawMessage(text)
	}
	return rawValue
}

// IsSentByGrok reports whether a hook payload comes from Grok Build. Grok
// Build also runs the hooks in ~/.claude/settings.json, so the Claude Code
// hooks must recognise it: otherwise Grok's work would be recorded as Claude
// Code's, and twice once pgengram is installed in Grok.
func IsSentByGrok(payload []byte, lookupEnvironment func(string) string) bool {
	if lookupEnvironment("GROK_HOOK_EVENT") != "" {
		return true // the terminal program names itself only here
	}
	payloadFields, err := decodePayloadObject(payload)
	return err == nil && payloadFields.stringValue("cursor_version") != ""
}
