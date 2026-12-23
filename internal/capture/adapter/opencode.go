package adapter

// OpenCode payload contract
//
// OpenCode has no native hook JSON. The pgengram OpenCode plugin runs
// `pgengram record --agent opencode` once per event and writes ONE JSON object
// to standard input. This file is the definition of that object; the plugin
// must match it.
//
//	{
//	  "event":      "session.created" | "prompt" | "tool.execute.after" |
//	                "session.idle" | "session.deleted" | "session.compaction" |
//	                "subagent.ended",
//	  "session_id": "<OpenCode session id>",            // required, every event
//	  "directory":  "<absolute working directory>",     // recommended, every event
//	  "timestamp":  "<RFC 3339 time of the event>",     // optional; recorder time is used when absent or unparseable
//	  "prompt":     "<user prompt text>",               // event "prompt"
//	  "tool":       "<tool name, e.g. bash>",           // event "tool.execute.after"
//	  "input":      { ...tool arguments... },           // event "tool.execute.after"
//	  "status":     "completed" | "error",              // event "tool.execute.after"
//	  "result":     <any JSON: the tool output>,        // event "tool.execute.after", when it completed
//	  "error":      "<error text>",                     // event "tool.execute.after", when it failed
//	  "last_assistant_message": "<final reply text>"    // optional, event "session.idle"
//	}
//
// Event mapping:
//
//	session.created     -> session_started
//	prompt              -> prompt
//	tool.execute.after  -> tool_succeeded, or tool_failed when status is "error"
//	                       or "error" is non-empty (or a shell exit status is non-zero)
//	session.idle        -> turn_ended
//	session.deleted     -> session_ended
//	session.compaction  -> compacted
//	subagent.ended      -> subagent_ended
//	anything else       -> other
//
// Tool inputs are passed through exactly as OpenCode supplies them, with its
// lowercase tool names and camelCase arguments:
//
//	bash, shell input.command
//	edit        input.path (before version 2: input.filePath), input.oldString, input.newString
//	write       input.path, input.content
//	read        input.path
//	grep, glob  input.pattern
//
// A subagent runs in a session of its own; the plugin sends its tool calls with
// the session_id of the session the user started, and leaves out its prompts.
//
// For a shell, "result" is either the output as a plain string, or an object with
// "stdout"/"stderr" or "output", optionally with "exit_code" (also accepted
// under "metadata"). Field names are matched ignoring case and underscores, so
// "sessionID" and "session_id" are the same field. Unknown fields are ignored.

import (
	"time"

	"github.com/philmcc/pgengram/internal/capture"
)

// openCodeAdapter reads the plugin-defined payload documented at the top of
// this file.
type openCodeAdapter struct{}

// openCodeEventKindByEventName maps plugin event names to event kinds.
// tool.execute.after is handled separately as the tool event.
var openCodeEventKindByEventName = map[string]string{
	"session.created":    capture.KindSessionStarted,
	"prompt":             capture.KindPrompt,
	"session.idle":       capture.KindTurnEnded,
	"session.deleted":    capture.KindSessionEnded,
	"session.compaction": capture.KindCompacted,
	"subagent.ended":     capture.KindSubagentEnded,
}

// Kind returns "opencode".
func (openCodeAdapter) Kind() string { return KindOpenCode }

// Normalise maps one pgengram OpenCode plugin payload to a RawEvent.
func (openCodeAdapter) Normalise(payload []byte, now time.Time) (*capture.RawEvent, error) {
	payloadFields, err := decodePayloadObject(payload)
	if err != nil {
		return nil, err
	}
	occurredAt := now
	if payloadTimestamp, err := time.Parse(time.RFC3339, payloadFields.stringValue("timestamp")); err == nil {
		occurredAt = payloadTimestamp
	}
	eventName := payloadFields.stringValue("event")
	rawEvent, err := newRawEvent(KindOpenCode, payloadFields.stringValue("session_id"), eventName,
		openCodeEventKindByEventName[eventName], payloadFields.stringValue("directory"), occurredAt)
	if err != nil {
		return nil, err
	}

	switch eventName {
	case "tool.execute.after":
		errorText := errorTextFromRawValue(payloadFields.rawValue("error"))
		applyToolCallDetails(rawEvent, toolCallDetails{
			toolName:         payloadFields.stringValue("tool"),
			toolInput:        payloadFields.rawValue("input"),
			toolResponse:     payloadFields.rawValue("result"),
			errorText:        errorText,
			reportedAsFailed: errorText != "" || payloadFields.stringValue("status") == "error",
		})
	case "prompt":
		rawEvent.PromptText = payloadFields.stringValue("prompt")
	case "session.idle":
		rawEvent.LastAssistantMessage = payloadFields.stringValue("last_assistant_message")
	}
	return rawEvent, nil
}
