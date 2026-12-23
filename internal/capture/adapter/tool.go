package adapter

import (
	"encoding/json"
	"strings"

	"github.com/philmcc/pgengram/internal/capture"
)

// toolCategoryByToolName maps known tool names to their category. Lookups try
// the exact name first and then its lower-case form.
var toolCategoryByToolName = buildToolCategoryByToolName(map[string][]string{
	capture.CategoryShell: {
		"Bash", "shell", "exec_command", "run_command", "run_terminal_cmd", "bash", "local_shell",
		// Beyond the documented list: Gemini-family shell tool name.
		"run_shell_command",
	},
	capture.CategoryEdit: {
		"Edit", "Write", "MultiEdit", "NotebookEdit", "apply_patch", "write_file", "replace", "edit", "write", "patch",
		// Grok Build.
		"StrReplace", "ApplyPatch", "Delete",
		// Beyond the documented list: Antigravity file tools.
		"write_to_file", "replace_file_content", "multi_replace_file_content", "edit_file",
	},
	capture.CategoryRead: {"Read", "read_file", "view_file", "read"},
	capture.CategorySearch: {
		"Grep", "Glob", "grep", "glob", "list", "search", "find",
		// Beyond the documented list: Antigravity search tools.
		"grep_search", "find_by_name", "list_dir",
	},
	capture.CategoryWeb: {
		"WebFetch", "WebSearch", "web_fetch", "web_search", "webfetch", "websearch",
		// Beyond the documented list: Antigravity web tools.
		"read_url_content", "search_web",
	},
})

func buildToolCategoryByToolName(toolNamesByCategory map[string][]string) map[string]string {
	categoryByToolName := make(map[string]string)
	for toolCategory, toolNames := range toolNamesByCategory {
		for _, toolName := range toolNames {
			categoryByToolName[toolName] = toolCategory
			categoryByToolName[strings.ToLower(toolName)] = toolCategory
		}
	}
	return categoryByToolName
}

// categoriseToolName returns the capture.Category… constant for toolName.
// Names starting `mcp__`, or holding a `.` or `:` between a server and a tool
// name, are MCP tools; anything unrecognised is capture.CategoryOther.
func categoriseToolName(toolName string) string {
	if toolCategory, isKnown := toolCategoryByToolName[toolName]; isKnown {
		return toolCategory
	}
	if toolCategory, isKnown := toolCategoryByToolName[strings.ToLower(toolName)]; isKnown {
		return toolCategory
	}
	if strings.HasPrefix(toolName, "mcp_") || strings.ContainsAny(toolName, ".:") {
		return capture.CategoryMCP
	}
	return capture.CategoryOther
}

// countLinesOfText returns how many lines text holds. A trailing newline does
// not start another line, and the empty string has no lines.
func countLinesOfText(text string) int {
	if text == "" {
		return 0
	}
	lineCount := strings.Count(text, "\n")
	if !strings.HasSuffix(text, "\n") {
		lineCount++
	}
	return lineCount
}

// countPatchLines counts the added and removed lines of a patch body: lines
// starting `+` or `-`, leaving out the `+++` and `---` file headers.
func countPatchLines(patchText string) (linesAdded int, linesRemoved int) {
	for _, patchLine := range strings.Split(patchText, "\n") {
		switch {
		case strings.HasPrefix(patchLine, "+++"), strings.HasPrefix(patchLine, "---"):
		case strings.HasPrefix(patchLine, "+"):
			linesAdded++
		case strings.HasPrefix(patchLine, "-"):
			linesRemoved++
		}
	}
	return linesAdded, linesRemoved
}

// patchFileHeaderPrefixes are the Codex patch-envelope lines naming a file.
var patchFileHeaderPrefixes = []string{"*** Update File:", "*** Add File:", "*** Delete File:", "*** Move to:"}

// maximumPatchedFiles bounds the files remembered of one patch.
const maximumPatchedFiles = 20

// filePathsFromPatch returns the files named by the headers of a Codex-style
// patch, in order and without repeats.
func filePathsFromPatch(patchText string) []string {
	var filePaths []string
	isKnown := map[string]bool{}
	for _, patchLine := range strings.Split(patchText, "\n") {
		for _, headerPrefix := range patchFileHeaderPrefixes {
			if !strings.HasPrefix(patchLine, headerPrefix) {
				continue
			}
			filePath := strings.TrimSpace(strings.TrimPrefix(patchLine, headerPrefix))
			if filePath != "" && !isKnown[filePath] && len(filePaths) < maximumPatchedFiles {
				isKnown[filePath] = true
				filePaths = append(filePaths, filePath)
			}
		}
	}
	return filePaths
}

// Field names tried, in order, inside a tool input or response. All lookups
// ignore case and underscores, so each entry also covers its camelCase form.
var (
	commandFieldNames       = []string{"command", "cmd", "command_line"}
	filePathFieldNames      = []string{"file_path", "path", "absolute_path", "target_file", "notebook_path"}
	oldTextFieldNames       = []string{"old_string", "old_str", "target_content", "target"}
	newTextFieldNames       = []string{"new_string", "new_str", "replacement_content", "replacement"}
	wholeContentFieldNames  = []string{"content", "contents", "code_content"}
	patchFieldNames         = []string{"patch", "patch_text"}
	exitStatusFieldNames    = []string{"exit_code", "exit_status", "exit"}
	combinedOutputFieldName = []string{"output", "aggregated_output", "content"}
)

// toolCallDetails is what an adapter pulled out of a tool event before the
// shared mapping in applyToolCallDetails runs.
type toolCallDetails struct {
	toolName     string
	toolInput    json.RawMessage
	toolResponse json.RawMessage
	// errorText is the agent's separate error field, when it has one.
	errorText string
	// reportedAsFailed is the adapter's own verdict; a non-zero shell exit
	// status turns a success into a failure regardless.
	reportedAsFailed bool
}

// applyToolCallDetails fills every tool-related field of rawEvent, including
// EventKind (capture.KindToolSucceeded or capture.KindToolFailed).
func applyToolCallDetails(rawEvent *capture.RawEvent, details toolCallDetails) {
	rawEvent.ToolName = details.toolName
	rawEvent.ToolCategory = categoriseToolName(details.toolName)
	rawEvent.ToolArguments = compactJSON(details.toolInput)
	if serialisedResponse := compactJSON(details.toolResponse); serialisedResponse != "" {
		resultByteCount := len(serialisedResponse)
		rawEvent.ResultByteCount = &resultByteCount
	}

	toolInputObject := objectFromRawValue(details.toolInput)
	toolFailed := details.reportedAsFailed

	switch rawEvent.ToolCategory {
	case capture.CategoryShell:
		if commandValue := toolInputObject.rawValue(commandFieldNames...); commandValue != nil {
			rawEvent.CommandLine = commandLineFromRawValue(commandValue)
		} else if toolInputObject == nil {
			rawEvent.CommandLine = commandLineFromRawValue(details.toolInput)
		}
		rawEvent.CommandOutput = shellOutputFromResponse(details.toolResponse)
		rawEvent.ExitStatus = exitStatusFromResponse(details.toolResponse)
		if rawEvent.ExitStatus != nil && *rawEvent.ExitStatus != 0 {
			toolFailed = true
		}
	case capture.CategoryEdit:
		applyEditDetails(rawEvent, details.toolName, details.toolInput, toolInputObject)
	case capture.CategoryRead:
		rawEvent.FilePath = toolInputObject.stringValue(filePathFieldNames...)
	}

	rawEvent.EventKind = capture.KindToolSucceeded
	if toolFailed {
		rawEvent.EventKind = capture.KindToolFailed
		// Keep the failure text for every failed tool, so later stages can
		// summarise and fingerprint it.
		if rawEvent.CommandOutput == "" {
			rawEvent.CommandOutput = details.errorText
		}
		if rawEvent.CommandOutput == "" {
			rawEvent.CommandOutput = textFromRawValue(details.toolResponse)
		}
	}
}

// shellOutputFromResponse returns a shell tool's output: the plain string, or
// stdout and stderr joined by a newline, or a single combined output field.
func shellOutputFromResponse(toolResponse json.RawMessage) string {
	if outputText, isString := stringFromRawValue(toolResponse); isString {
		return outputText
	}
	responseObject := objectFromRawValue(toolResponse)
	if responseObject == nil {
		return ""
	}
	outputParts := make([]string, 0, 2)
	for _, streamFieldName := range []string{"stdout", "stderr"} {
		if streamText := responseObject.stringValue(streamFieldName); streamText != "" {
			outputParts = append(outputParts, streamText)
		}
	}
	if len(outputParts) > 0 {
		return strings.Join(outputParts, "\n")
	}
	return responseObject.stringValue(combinedOutputFieldName...)
}

// exitStatusFromResponse finds an exit status at the top of a response object
// or inside its `metadata` object.
func exitStatusFromResponse(toolResponse json.RawMessage) *int {
	responseObject := objectFromRawValue(toolResponse)
	if responseObject == nil {
		return nil
	}
	if exitStatus := integerFromRawValue(responseObject.rawValue(exitStatusFieldNames...)); exitStatus != nil {
		return exitStatus
	}
	metadataObject := objectFromRawValue(responseObject.rawValue("metadata"))
	return integerFromRawValue(metadataObject.rawValue(exitStatusFieldNames...))
}

// responseIndicatesFailure reports whether a response object itself says the
// call failed: `success:false`, a non-empty `error`, or a non-zero exit status.
// It is for agents with no separate failure event.
func responseIndicatesFailure(toolResponse json.RawMessage) bool {
	responseObject := objectFromRawValue(toolResponse)
	if responseObject == nil {
		return false
	}
	var succeeded bool
	if successValue := responseObject.rawValue("success"); successValue != nil {
		if err := json.Unmarshal(successValue, &succeeded); err == nil && !succeeded {
			return true
		}
	}
	if errorTextFromRawValue(responseObject.rawValue("error")) != "" {
		return true
	}
	exitStatus := exitStatusFromResponse(toolResponse)
	return exitStatus != nil && *exitStatus != 0
}

// isPatchToolName reports whether toolName takes a patch body as its input.
func isPatchToolName(toolName string) bool {
	lowerCaseToolName := strings.ToLower(toolName)
	return lowerCaseToolName == "apply_patch" || lowerCaseToolName == "patch"
}

// patchTextFromToolInput returns the patch body of an edit tool, or "".
func patchTextFromToolInput(toolName string, toolInput json.RawMessage, toolInputObject payloadObject) string {
	if patchText := toolInputObject.stringValue(patchFieldNames...); patchText != "" {
		return patchText
	}
	if !isPatchToolName(toolName) {
		return ""
	}
	if patchText, isString := stringFromRawValue(toolInput); isString {
		return patchText
	}
	if patchText := toolInputObject.stringValue("input"); patchText != "" {
		return patchText
	}
	// Some Codex builds deliver the patch as the `command` of apply_patch.
	if commandValue := toolInputObject.rawValue(commandFieldNames...); commandValue != nil {
		if commandText := commandLineFromRawValue(commandValue); strings.Contains(commandText, "*** Begin Patch") {
			return commandText
		}
	}
	return ""
}

// applyEditDetails sets FilePath and the line counts of an edit tool call.
func applyEditDetails(rawEvent *capture.RawEvent, toolName string, toolInput json.RawMessage, toolInputObject payloadObject) {
	rawEvent.FilePath = toolInputObject.stringValue(filePathFieldNames...)

	if patchText := patchTextFromToolInput(toolName, toolInput, toolInputObject); patchText != "" {
		if patchedFilePaths := filePathsFromPatch(patchText); len(patchedFilePaths) > 0 {
			rawEvent.FilePath, rawEvent.OtherFilePaths = patchedFilePaths[0], patchedFilePaths[1:]
		}
		linesAdded, linesRemoved := countPatchLines(patchText)
		rawEvent.LinesAdded, rawEvent.LinesRemoved = &linesAdded, &linesRemoved
		return
	}

	// MultiEdit-style input: a list of old/new replacements.
	var replacementValues []json.RawMessage
	if editsValue := toolInputObject.rawValue("edits"); editsValue != nil && json.Unmarshal(editsValue, &replacementValues) == nil {
		linesAdded, linesRemoved := 0, 0
		for _, replacementValue := range replacementValues {
			replacementObject := objectFromRawValue(replacementValue)
			linesRemoved += countLinesOfText(replacementObject.stringValue(oldTextFieldNames...))
			linesAdded += countLinesOfText(replacementObject.stringValue(newTextFieldNames...))
		}
		rawEvent.LinesAdded, rawEvent.LinesRemoved = &linesAdded, &linesRemoved
		return
	}

	oldTextValue := toolInputObject.rawValue(oldTextFieldNames...)
	newTextValue := toolInputObject.rawValue(newTextFieldNames...)
	if oldTextValue != nil || newTextValue != nil {
		linesRemoved := countLinesOfText(toolInputObject.stringValue(oldTextFieldNames...))
		linesAdded := countLinesOfText(toolInputObject.stringValue(newTextFieldNames...))
		rawEvent.LinesAdded, rawEvent.LinesRemoved = &linesAdded, &linesRemoved
		return
	}

	// Whole-file write: every line of the content is an added line.
	if contentValue := toolInputObject.rawValue(wholeContentFieldNames...); contentValue != nil {
		linesAdded := countLinesOfText(toolInputObject.stringValue(wholeContentFieldNames...))
		rawEvent.LinesAdded = &linesAdded
	}
}
