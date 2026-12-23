package adapter

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/philmcc/pgengram/internal/capture"
)

func normaliseForTest(t *testing.T, agentKind, payload string) *capture.RawEvent {
	t.Helper()
	agentAdapter, _ := For(agentKind)
	rawEvent, err := agentAdapter.Normalise([]byte(payload), fixedRecorderTime)
	if err != nil {
		t.Fatalf("Normalise(%s): %v", payload, err)
	}
	return rawEvent
}

func TestGrokShellOutputInsideAJSONStringGivesOutputAndExitStatus(t *testing.T) {
	base := `"conversation_id":"c1","cursor_version":"3.35","workspace_roots":["/work"],"user_email":"someone@example.invalid"`
	succeeded := normaliseForTest(t, KindGrok, `{`+base+`,"hook_event_name":"postToolUse","tool_name":"Shell","cwd":"/work/sub","tool_input":{"command":"go test"},"tool_output":"{\"exitCode\":0,\"stdout\":\"ok\"}"}`)
	if succeeded.EventKind != capture.KindToolSucceeded || succeeded.CommandLine != "go test" || succeeded.CommandOutput != "ok" ||
		succeeded.ExitStatus == nil || *succeeded.ExitStatus != 0 || succeeded.AgentSessionID != "c1" || succeeded.WorkingDirectory != "/work/sub" {
		t.Fatalf("succeeded: %+v", succeeded)
	}
	nonZero := normaliseForTest(t, KindGrok, `{`+base+`,"hook_event_name":"postToolUse","tool_name":"Shell","tool_input":{"command":"false"},"tool_output":"{\"exitCode\":3,\"stdout\":\"bad\"}"}`)
	if nonZero.EventKind != capture.KindToolFailed || *nonZero.ExitStatus != 3 || nonZero.WorkingDirectory != "/work" {
		t.Fatalf("non-zero: %+v", nonZero)
	}
	failed := normaliseForTest(t, KindGrok, `{`+base+`,"hook_event_name":"postToolUseFailure","tool_name":"Shell","tool_input":{"command":"sleep 9"},"error_message":"timed out","failure_type":"timeout"}`)
	if failed.EventKind != capture.KindToolFailed || failed.CommandOutput != "timed out" {
		t.Fatalf("failed: %+v", failed)
	}
}

func TestGrokEventsMapToEventKinds(t *testing.T) {
	for eventName, wantedKind := range map[string]string{"sessionStart": capture.KindSessionStarted, "beforeSubmitPrompt": capture.KindPrompt,
		"stop": capture.KindTurnEnded, "preCompact": capture.KindCompacted, "subagentStop": capture.KindSubagentEnded,
		"sessionEnd": capture.KindSessionEnded, "somethingNew": capture.KindOther} {
		rawEvent := normaliseForTest(t, KindGrok, `{"conversation_id":"c1","hook_event_name":"`+eventName+`","workspace_roots":["/work"],"prompt":"Fix it"}`)
		if rawEvent.EventKind != wantedKind || rawEvent.WorkingDirectory != "/work" {
			t.Errorf("%s: %+v", eventName, rawEvent)
		}
	}
	reply := normaliseForTest(t, KindGrok, `{"conversation_id":"c1","hook_event_name":"afterAgentResponse","text":"All done."}`)
	if !reply.IsClosingMessageDraft || reply.LastAssistantMessage != "All done." {
		t.Errorf("reply: %+v", reply)
	}
	terminal := normaliseForTest(t, KindGrok, `{"sessionId":"t1","hookEventName":"UserPromptSubmit","workspaceRoot":"/work","prompt":"Hello"}`)
	if terminal.AgentSessionID != "t1" || terminal.EventKind != capture.KindPrompt || terminal.PromptText != "Hello" || terminal.WorkingDirectory != "/work" {
		t.Errorf("terminal: %+v", terminal)
	}
}

func TestIsSentByGrokRecognisesTheDesktopAppAndTheTerminalButNotClaudeCode(t *testing.T) {
	noEnvironment := func(string) string { return "" }
	if !IsSentByGrok([]byte(`{"session_id":"s","cursor_version":"3.35.19"}`), noEnvironment) {
		t.Error("the desktop app was not recognised")
	}
	if !IsSentByGrok([]byte(`{"session_id":"s"}`), func(name string) string { return map[string]string{"GROK_HOOK_EVENT": "Stop"}[name] }) {
		t.Error("the terminal was not recognised")
	}
	if IsSentByGrok([]byte(`{"session_id":"s","hook_event_name":"Stop"}`), noEnvironment) || IsSentByGrok([]byte(`not json`), noEnvironment) {
		t.Error("something else was taken for Grok Build")
	}
}

func TestAntigravityPreInvocationGivesThePromptAndSaysWhetherItMayRepeat(t *testing.T) {
	first := normaliseForTest(t, KindAntigravity, `{"conversationId":"r","hookEventName":"PreInvocation","cwd":"/work","invocationNum":0,"lastUserInput":"Fix it"}`)
	if first.EventKind != capture.KindPrompt || first.PromptText != "Fix it" || first.PromptMayBeRepeated || !first.RemembersPrompt {
		t.Fatalf("first: %+v", first)
	}
	if later := normaliseForTest(t, KindAntigravity, `{"conversationId":"r","hookEventName":"PreInvocation","cwd":"/work","invocationNum":2,"lastUserInput":"Fix it"}`); !later.PromptMayBeRepeated {
		t.Fatalf("later: %+v", later)
	}
	agentAdapter, _ := For(KindAntigravity)
	for name, payload := range map[string]string{
		"subagent":  `{"conversationId":"child","rootConversationId":"r","hookEventName":"PreInvocation","lastUserInput":"Look around"}`,
		"no prompt": `{"conversationId":"r","hookEventName":"PreInvocation"}`,
	} {
		if _, err := agentAdapter.Normalise([]byte(payload), fixedRecorderTime); !errors.Is(err, ErrNothingToRecord) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAntigravityStopReadsTheClosingMessageFromTheTranscript(t *testing.T) {
	transcriptPath := filepath.Join(t.TempDir(), "transcript.jsonl")
	stop := `{"conversationId":"r","hookEventName":"Stop","cwd":"/work","transcriptPath":"` + transcriptPath + `"}`
	if missing := normaliseForTest(t, KindAntigravity, stop); missing.EventKind != capture.KindTurnEnded || missing.LastAssistantMessage != "" {
		t.Fatalf("missing transcript: %+v", missing)
	}
	question := `{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"Do it"}` + "\n"
	answered := question + `{"source":"MODEL","type":"PLANNER_RESPONSE","content":"Shall I go on?"}` + "\n" +
		`{"source":"MODEL","type":"PLANNER_RESPONSE","thinking":"private","tool_calls":[]}` + "\nnot json\n"
	for name, testCase := range map[string]struct{ transcript, wanted string }{
		"last reply with text":                        {answered, "Shall I go on?"},
		"reply of an earlier turn is not this turn's": {answered + question, ""},
	} {
		if err := os.WriteFile(transcriptPath, []byte(testCase.transcript), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := normaliseForTest(t, KindAntigravity, stop).LastAssistantMessage; got != testCase.wanted {
			t.Errorf("%s: %q, want %q", name, got, testCase.wanted)
		}
	}
}

func TestAntigravityCurrentToolNamesAndTheMCPToolBehindCallMCPTool(t *testing.T) {
	edited := normaliseForTest(t, KindAntigravity, `{"conversationId":"r","hookEventName":"PostToolUse","toolCall":{"name":"edit_file","args":{"Path":"/work/a.go","Target":"one","Replacement":"one\ntwo"}}}`)
	if edited.ToolCategory != capture.CategoryEdit || edited.FilePath != "/work/a.go" || *edited.LinesAdded != 2 || *edited.LinesRemoved != 1 {
		t.Fatalf("edit: %+v", edited)
	}
	viaMCP := normaliseForTest(t, KindAntigravity, `{"conversationId":"r","hookEventName":"PostToolUse","toolCall":{"name":"call_mcp_tool","args":{"ServerName":"pgengram","ToolName":"get_briefing","Arguments":{}}}}`)
	if viaMCP.ToolName != "pgengram.get_briefing" || viaMCP.ToolCategory != capture.CategoryMCP {
		t.Fatalf("mcp: %+v", viaMCP)
	}
}

func TestOpenCodeVersion2ShellAndPathFields(t *testing.T) {
	shell := normaliseForTest(t, KindOpenCode, `{"event":"tool.execute.after","session_id":"s","directory":"/work","tool":"shell","input":{"command":"exit 3"},"status":"completed","result":{"exitCode":3,"output":"bad\n"}}`)
	if shell.EventKind != capture.KindToolFailed || *shell.ExitStatus != 3 || shell.CommandOutput != "bad\n" {
		t.Fatalf("shell: %+v", shell)
	}
	if edit := normaliseForTest(t, KindOpenCode, `{"event":"tool.execute.after","session_id":"s","tool":"edit","input":{"path":"b.txt","oldString":"a","newString":"b"},"status":"completed"}`); edit.FilePath != "b.txt" {
		t.Fatalf("edit: %+v", edit)
	}
}

func TestParseNoticeReadsAntigravityAndGrokEdits(t *testing.T) {
	antigravity, err := ParseNotice([]byte(`{"conversationId":"child","rootConversationId":"r","cwd":"/work","hookEventName":"PreToolUse","toolCall":{"name":"write_file","args":{"Path":"/work/a.go","Content":"x"}}}`))
	if err != nil || antigravity.HookEventName != "PreToolUse" || antigravity.SessionID != "r" || !reflect.DeepEqual(antigravity.EditedPaths, []string{"/work/a.go"}) {
		t.Fatalf("antigravity: %+v %v", antigravity, err)
	}
	grok, err := ParseNotice([]byte(`{"conversation_id":"g","workspace_roots":["/work"],"hook_event_name":"preToolUse","tool_name":"Write","tool_input":{"file_path":"/work/a.go","content":"x"}}`))
	if err != nil || grok.HookEventName != "PreToolUse" || grok.WorkingDirectory != "/work" || !reflect.DeepEqual(grok.EditedPaths, []string{"/work/a.go"}) {
		t.Fatalf("grok: %+v %v", grok, err)
	}
}

func TestAntigravityClosingMessageIsFoundByAPathInTheHomeFolderOrByTheConversation(t *testing.T) {
	homeDirectory := t.TempDir()
	t.Setenv("HOME", homeDirectory)
	logs := filepath.Join(homeDirectory, ".gemini", "antigravity", "brain", "r", ".system_generated", "logs")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logs, "transcript.jsonl"), []byte(`{"source":"MODEL","type":"PLANNER_RESPONSE","content":"Done."}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, transcriptField := range []string{``, `,"transcriptPath":"~/.gemini/antigravity/brain/r/.system_generated/logs/transcript.jsonl"`} {
		if got := normaliseForTest(t, KindAntigravity, `{"conversationId":"r","hookEventName":"Stop","cwd":"/work"`+transcriptField+`}`).LastAssistantMessage; got != "Done." {
			t.Errorf("%q: %q", transcriptField, got)
		}
	}
}
