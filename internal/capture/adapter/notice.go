package adapter

import "github.com/philmcc/pgengram/internal/capture"

// NoticeCall is what `pgengram notice` needs from a hook payload: which
// session is asking, where, and which files it is about to edit.
type NoticeCall struct {
	HookEventName    string
	SessionID        string
	WorkingDirectory string
	// EditedPaths is set for an edit tool, as the agent wrote the paths.
	EditedPaths []string
}

// noticeEventNameByEventKey gives each agent's name for the two events one name.
var noticeEventNameByEventKey = map[string]string{
	"userpromptsubmit": "UserPromptSubmit", "beforesubmitprompt": "UserPromptSubmit", "preinvocation": "UserPromptSubmit", "pretooluse": "PreToolUse",
}

// ParseNotice reads the payload sent with a prompt or before a tool call.
// Claude Code, Codex and Grok Build name the tool in `tool_name`; Antigravity
// puts it in `toolCall`.
//
// Example:
//
//	call, err := adapter.ParseNotice(payload) // call.EditedPaths: ["src/login.go"]
func ParseNotice(payload []byte) (*NoticeCall, error) {
	payloadFields, err := decodePayloadObject(payload)
	if err != nil {
		return nil, err
	}
	call := &NoticeCall{
		HookEventName:    noticeEventNameByEventKey[normaliseFieldName(payloadFields.stringValue("hook_event_name"))],
		SessionID:        payloadFields.stringValue("root_conversation_id", "conversation_id", "session_id"),
		WorkingDirectory: workspaceDirectory(payloadFields),
	}
	toolName, toolInput := payloadFields.stringValue("tool_name"), payloadFields.rawValue("tool_input")
	if toolCallFields := objectFromRawValue(payloadFields.rawValue("tool_call")); toolName == "" && toolCallFields != nil {
		toolName, toolInput = toolCallFields.stringValue("name"), toolCallFields.rawValue("args")
	}
	if categoriseToolName(toolName) == capture.CategoryEdit {
		rawEvent := &capture.RawEvent{}
		applyEditDetails(rawEvent, toolName, toolInput, objectFromRawValue(toolInput))
		if rawEvent.FilePath != "" {
			call.EditedPaths = append([]string{rawEvent.FilePath}, rawEvent.OtherFilePaths...)
		}
	}
	return call, nil
}
