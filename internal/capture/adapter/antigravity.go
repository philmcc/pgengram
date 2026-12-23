package adapter

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/philmcc/pgengram/internal/capture"
)

// antigravityAdapter reads Antigravity's native hook payloads
// (https://antigravity.google/docs/hooks): camelCase JSON with
// `conversationId`, `rootConversationId`, `workspacePaths`, `cwd` and
// `hookEventName`; tool events carry `toolCall{id,name,args}`, and PostToolUse
// adds `result` and `error`. There is no event for a submitted prompt, but
// every event names the last one in `lastUserInput`.
type antigravityAdapter struct{}

// antigravityEventKindByHookEventName maps hook event names to event kinds.
// PostToolUse and PreInvocation are handled separately; anything else falls
// through to capture.KindOther.
var antigravityEventKindByHookEventName = map[string]string{
	"SessionStart":     capture.KindSessionStarted,
	"UserPromptSubmit": capture.KindPrompt,
	"PreInvocation":    capture.KindPrompt,
	"Stop":             capture.KindTurnEnded,
}

// Kind returns "antigravity".
func (antigravityAdapter) Kind() string { return KindAntigravity }

// Normalise maps one Antigravity hook payload to a RawEvent. The session is
// the root conversation when there is one, so subagent conversations are
// recorded under the conversation the user started.
func (antigravityAdapter) Normalise(payload []byte, now time.Time) (*capture.RawEvent, error) {
	payloadFields, err := decodePayloadObject(payload)
	if err != nil {
		return nil, err
	}
	hookEventName := payloadFields.stringValue("hookEventName")
	conversationID := payloadFields.stringValue("conversationId")
	sessionID := payloadFields.stringValue("rootConversationId", "conversationId")
	rawEvent, err := newRawEvent(KindAntigravity, sessionID, hookEventName,
		antigravityEventKindByHookEventName[hookEventName], workspaceDirectory(payloadFields), now)
	if err != nil {
		return nil, err
	}
	isSubagent := conversationID != "" && conversationID != sessionID

	switch hookEventName {
	case "SessionStart":
		if isSubagent {
			rawEvent.EventKind = capture.KindSubagentStarted
		}
	case "PostToolUse":
		toolCallFields := objectFromRawValue(payloadFields.rawValue("toolCall"))
		toolName, toolInput := toolCallFields.stringValue("name"), toolCallFields.rawValue("args")
		if toolName == "call_mcp_tool" {
			// One tool stands in front of every MCP server; name the real one.
			argumentFields := objectFromRawValue(toolInput)
			toolName = argumentFields.stringValue("ServerName") + "." + argumentFields.stringValue("ToolName")
		}
		errorText := errorTextFromRawValue(payloadFields.rawValue("error"))
		applyToolCallDetails(rawEvent, toolCallDetails{
			toolName:         toolName,
			toolInput:        toolInput,
			toolResponse:     payloadFields.rawValue("result"),
			errorText:        errorText,
			reportedAsFailed: errorText != "",
		})
	case "UserPromptSubmit":
		rawEvent.PromptText = payloadFields.stringValue("prompt", "lastUserInput")
	case "PreInvocation":
		// Runs before every model call, so most repeat the same prompt. A
		// subagent's prompt was written by the agent, not by a person.
		if rawEvent.PromptText = payloadFields.stringValue("lastUserInput"); rawEvent.PromptText == "" || isSubagent {
			return nil, ErrNothingToRecord
		}
		invocationNumber := integerFromRawValue(payloadFields.rawValue("invocationNum"))
		rawEvent.RemembersPrompt = true
		rawEvent.PromptMayBeRepeated = invocationNumber == nil || *invocationNumber != 0
	case "Stop":
		if isSubagent {
			rawEvent.EventKind = capture.KindSubagentEnded
			break
		}
		rawEvent.LastAssistantMessage = closingMessageOfAntigravity(payloadFields.stringValue("transcriptPath"), sessionID)
	}
	return rawEvent, nil
}

// workspaceDirectory returns `cwd`, else the first workspace folder, else the
// home directory: a conversation without a folder would otherwise be filed
// under the settings folder the hook happens to run in.
func workspaceDirectory(payloadFields payloadObject) string {
	if workingDirectory := payloadFields.stringValue("cwd"); workingDirectory != "" {
		return workingDirectory
	}
	var workspacePaths []string
	if err := json.Unmarshal(payloadFields.rawValue("workspacePaths", "workspace_roots"), &workspacePaths); err == nil && len(workspacePaths) > 0 && workspacePaths[0] != "" {
		return workspacePaths[0]
	}
	if workspaceRoot := payloadFields.stringValue("workspace_root"); workspaceRoot != "" {
		return workspaceRoot
	}
	homeDirectory, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return homeDirectory
}

// antigravityTranscriptTailBytes is how much of the end of a transcript is
// searched for the closing message.
const antigravityTranscriptTailBytes = 512 * 1024

// closingMessageRetryDelay is waited once when the transcript has no closing
// message yet: the Stop event can come before it is written.
const closingMessageRetryDelay = 300 * time.Millisecond

// closingMessageOfAntigravity looks in the transcript the event names, which
// may start with `~/`, and then where the app keeps it.
func closingMessageOfAntigravity(transcriptPath, conversationID string) string {
	var candidates []string
	homeDirectory, err := os.UserHomeDir()
	if relativePath, isInHome := strings.CutPrefix(transcriptPath, "~/"); isInHome && err == nil {
		transcriptPath = filepath.Join(homeDirectory, relativePath)
	}
	if transcriptPath != "" {
		candidates = append(candidates, transcriptPath)
	}
	if err == nil && conversationID != "" && filepath.Base(conversationID) == conversationID {
		candidates = append(candidates, filepath.Join(homeDirectory, ".gemini", "antigravity", "brain", conversationID, ".system_generated", "logs", "transcript.jsonl"))
	}
	for attempt := range 2 {
		foundTranscript := false
		for _, candidate := range candidates {
			if _, err := os.Stat(candidate); err != nil {
				continue
			}
			foundTranscript = true
			if message := closingMessageFromAntigravityTranscript(candidate); message != "" {
				return message
			}
		}
		if !foundTranscript {
			return ""
		}
		if attempt == 0 {
			time.Sleep(closingMessageRetryDelay)
		}
	}
	return ""
}

// closingMessageFromAntigravityTranscript returns the text of the last model
// reply in Antigravity's own transcript, which the Stop event names but does
// not quote. The format is Antigravity's and may change, so any problem means
// "unknown", which is the empty string, never an error.
func closingMessageFromAntigravityTranscript(transcriptPath string) string {
	if !filepath.IsAbs(transcriptPath) || filepath.Ext(transcriptPath) != ".jsonl" {
		return ""
	}
	fileInfo, err := os.Stat(transcriptPath)
	if err != nil || !fileInfo.Mode().IsRegular() {
		return ""
	}
	transcriptFile, err := os.Open(transcriptPath)
	if err != nil {
		return ""
	}
	defer transcriptFile.Close()
	tailOffset := max(fileInfo.Size()-antigravityTranscriptTailBytes, 0)
	tail, err := io.ReadAll(io.NewSectionReader(transcriptFile, tailOffset, antigravityTranscriptTailBytes))
	if err != nil {
		return ""
	}
	lines := bytes.Split(tail, []byte("\n"))
	for index := len(lines) - 1; index >= 0; index-- {
		var step struct {
			Source  string `json:"source"`
			Type    string `json:"type"`
			Content string `json:"content"`
		}
		if json.Unmarshal(lines[index], &step) != nil {
			continue
		}
		if step.Type == "USER_INPUT" {
			return "" // nothing was said in this turn
		}
		if step.Source == "MODEL" && step.Type == "PLANNER_RESPONSE" && step.Content != "" {
			return step.Content
		}
	}
	return ""
}
