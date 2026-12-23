package adapter

import (
	"reflect"
	"testing"
)

func TestParseNoticeFindsEveryFileOfACodexPatchAndTheFileOfAClaudeEdit(t *testing.T) {
	codex, err := ParseNotice([]byte(`{"session_id":"s","cwd":"/work","hook_event_name":"PreToolUse","tool_name":"apply_patch",
		"tool_input":{"command":"*** Begin Patch\n*** Update File: a.go\n*** Move to: b.go\n@@\n-x\n+y\n*** Add File: c.go\n+z\n*** End Patch"}}`))
	if err != nil || !reflect.DeepEqual(codex.EditedPaths, []string{"a.go", "b.go", "c.go"}) {
		t.Fatalf("codex: %+v %v", codex, err)
	}
	claude, err := ParseNotice([]byte(`{"session_id":"s","cwd":"/work","hook_event_name":"PreToolUse","tool_name":"Edit","tool_input":{"file_path":"/work/a.go","old_string":"x","new_string":"y"}}`))
	if err != nil || !reflect.DeepEqual(claude.EditedPaths, []string{"/work/a.go"}) {
		t.Fatalf("claude: %+v %v", claude, err)
	}
	shell, err := ParseNotice([]byte(`{"session_id":"s","cwd":"/work","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`))
	if err != nil || shell.EditedPaths != nil {
		t.Fatalf("shell: %+v %v", shell, err)
	}
}
