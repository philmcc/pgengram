package recorder

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/philmcc/pgengram/internal/capture"
	"github.com/philmcc/pgengram/internal/capture/adapter"
)

func (f *recorderFixture) recordRaw(agentKind, payload string) Outcome {
	f.t.Helper()
	outcome, err := f.recorder.Record(context.Background(), agentKind, []byte(payload))
	if err != nil {
		f.t.Fatalf("Record(%s): %v", payload, err)
	}
	return outcome
}

func TestRecordClaudeCodeHooksIgnoreASessionOfGrokBuild(t *testing.T) {
	fixture := newRecorderFixture(t)
	repository := fixture.createRepository("app", "")
	outcome := fixture.recordRaw(agentKindClaudeCode, `{"session_id":"g","cursor_version":"3.35","hook_event_name":"UserPromptSubmit","prompt":"x","cwd":"`+repository+`"}`)
	if outcome.Recorded || outcome.SkipReason != SkipOtherAgent {
		t.Fatalf("%+v", outcome)
	}
}

func TestRecordKeepsGrokRepliesUntilTheTurnEndsAndFiltersThemBeforeTheyReachTheDisk(t *testing.T) {
	fixture := newRecorderFixture(t)
	fixture.installAgent(adapter.KindGrok)
	repository := fixture.createRepository("app", "")
	base := `{"conversation_id":"g","cursor_version":"3.35","workspace_roots":["` + repository + `"],"hook_event_name":`
	for _, reply := range []string{"Looking.", "The token is " + githubTokenValue + ". Shall I go on?"} {
		if outcome := fixture.recordRaw(adapter.KindGrok, base+`"afterAgentResponse","text":"`+reply+`"}`); outcome.Recorded || outcome.SkipReason != SkipKeptForTurnEnd {
			t.Fatalf("reply: %+v", outcome)
		}
	}
	directory := filepath.Join(fixture.store.Directory(), "capture", "turns")
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 {
		t.Fatalf("turn memory: %v %v", entries, err)
	}
	kept, _ := os.ReadFile(filepath.Join(directory, entries[0].Name()))
	if strings.Contains(string(kept), githubTokenValue) || !strings.Contains(string(kept), "Shall I go on?") {
		t.Fatalf("kept on disk: %s", kept)
	}
	if outcome := fixture.recordRaw(adapter.KindGrok, base+`"stop","status":"completed"}`); outcome.EventKind != capture.KindTurnEnded {
		t.Fatalf("stop: %+v", outcome)
	}
	if entries, _ := os.ReadDir(directory); len(entries) != 0 {
		t.Fatalf("the memory outlived the turn: %v", entries)
	}
	if queued := fixture.queuedText(); !strings.Contains(queued, "Shall I go on?") || strings.Contains(queued, githubTokenValue) {
		t.Fatalf("queued: %s", queued)
	}
}

// queuedText returns everything in the local queue as text.
func (f *recorderFixture) queuedText() string {
	f.t.Helper()
	var text strings.Builder
	err := filepath.Walk(f.store.SpoolDirectory(), func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			contents, _ := os.ReadFile(path)
			text.Write(contents)
		}
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return text.String()
}

func TestRecordTakesAnAntigravityPromptOnceATurnHoweverOftenItIsRepeated(t *testing.T) {
	fixture := newRecorderFixture(t)
	fixture.installAgent(adapter.KindAntigravity)
	repository := fixture.createRepository("app", "")
	base := `{"conversationId":"a","cwd":"` + repository + `","hookEventName":`
	prompt := func(number, text string) Outcome {
		return fixture.recordRaw(adapter.KindAntigravity, base+`"PreInvocation","invocationNum":`+number+`,"lastUserInput":"`+text+`"}`)
	}
	if outcome := prompt("0", "go on"); !outcome.Recorded {
		t.Fatalf("first: %+v", outcome)
	}
	if outcome := prompt("1", "go on"); outcome.SkipReason != SkipRepeatedPrompt {
		t.Fatalf("repeated: %+v", outcome)
	}
	if outcome := prompt("2", "and stop there"); !outcome.Recorded {
		t.Fatalf("typed while it worked: %+v", outcome)
	}
	fixture.recordRaw(adapter.KindAntigravity, base+`"Stop"}`)
	if outcome := prompt("3", "and stop there"); !outcome.Recorded {
		t.Fatalf("the same words in the next turn: %+v", outcome)
	}
	if outcome := fixture.recordRaw(adapter.KindAntigravity, base+`"PreInvocation"}`); outcome.SkipReason != SkipNothingToRecord {
		t.Fatalf("no prompt: %+v", outcome)
	}
}

func TestRecordLeavesOutPgengramsOwnToolsInGrokBuildButNotAnotherServers(t *testing.T) {
	fixture := newRecorderFixture(t)
	fixture.installAgent(adapter.KindGrok)
	repository := fixture.createRepository("app", "")
	call := func(toolName string) Outcome {
		return fixture.recordRaw(adapter.KindGrok, `{"conversation_id":"g","cwd":"`+repository+`","hook_event_name":"postToolUse","tool_name":"`+toolName+`","tool_input":{}}`)
	}
	if own := call("MCP:get_briefing"); own.SkipReason != SkipOwnCommand {
		t.Fatalf("own: %+v", own)
	}
	if other := call("MCP:list_projects"); !other.Recorded {
		t.Fatalf("other: %+v", other)
	}
}
