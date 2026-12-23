package e2e_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDashboardShowsEveryRecordedProjectOfEveryAgentAndStopsOnInterrupt(t *testing.T) {
	w, owner, laptop, workspaceID, deviceID := captureWorld(t)
	w.installAgents(owner, laptop, workspaceID, deviceID, "codex")
	laptop.newCheckout("https://git.example.invalid/acme/reports.git")
	laptop.record("claude-session", "SessionStart", nil)
	laptop.record("claude-session", "UserPromptSubmit", map[string]any{"prompt": "dashboardclaudeprompt"})

	// Codex works in the same checkout, with the payload shape of
	// codex-cli 0.180: the exit status is only in its session file.
	codexSessionFile := filepath.Join(w.root, "rollout-fake.jsonl")
	if err := os.WriteFile(codexSessionFile, []byte(`{"payload":{"item":{"type":"CommandExecution","id":"exec-1","exit_code":2}}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, event := range []map[string]any{
		{"hook_event_name": "SessionStart", "source": "startup"},
		{"hook_event_name": "PostToolUse", "tool_name": "Bash", "tool_use_id": "exec-1", "tool_input": map[string]any{"command": "make report"},
			"tool_response": "dashboardcodexfailure: missing template\n"},
	} {
		event["session_id"], event["cwd"], event["transcript_path"] = "codex-session", laptop.checkout, codexSessionFile
		if _, exitCode := laptop.hook(laptop.checkout, event, "record", "--agent", "codex", "--managed-by", "pgengram"); exitCode != 0 {
			t.Fatalf("record exited %d", exitCode)
		}
	}
	other := filepath.Join(w.root, "laptop", "work", "unrelated")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, other, "init", "-q", "-b", "main")
	if _, exitCode := laptop.hook(other, claudePayload("other-session", other, "SessionStart", nil), "record", "--agent", "claude-code"); exitCode != 0 {
		t.Fatalf("record exited %d", exitCode)
	}
	laptop.mustRun(w.root, "flush")

	command := exec.Command(w.binary, "dashboard", "--for", "60s")
	command.Dir, command.Env = w.root, laptop.environment()
	standardOutput, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	})
	announcement := map[string]any{}
	if err := json.NewDecoder(standardOutput).Decode(&announcement); err != nil {
		t.Fatalf("dashboard must print one JSON announcement: %v", err)
	}
	address, _ := announcement["url"].(string)
	parsed, err := url.Parse(address)
	if err != nil || parsed.Hostname() != "127.0.0.1" {
		t.Fatalf("announcement: %v", announcement)
	}
	fetch := func(target string) (int, string) {
		t.Helper()
		response, err := http.Get(target)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(body)
	}

	status, body := fetch(address)
	projects := regexp.MustCompile(`href="(/s/[0-9a-f]+/project/[0-9a-f-]+)">([^<]+)<`).FindAllStringSubmatch(body, -1)
	if status != http.StatusOK || len(projects) != 2 {
		t.Fatalf("want two projects, status %d: %v\n%s", status, projects, body)
	}
	if !strings.Contains(body, "claude-code, codex") {
		t.Errorf("a project both agents worked in must be listed once with both:\n%s", body)
	}
	origin := "http://" + parsed.Host
	shown := ""
	for _, project := range projects {
		_, projectBody := fetch(origin + project[1])
		for _, session := range regexp.MustCompile(`href="(/s/[0-9a-f]+/project/[0-9a-f-]+/session/[0-9a-f-]+)"`).FindAllStringSubmatch(projectBody, -1) {
			_, sessionBody := fetch(origin + session[1])
			shown += sessionBody
		}
	}
	for _, want := range []string{"dashboardclaudeprompt", "make report", "exit 2", "dashboardcodexfailure"} {
		if !strings.Contains(shown, want) {
			t.Errorf("session pages lack %q", want)
		}
	}
	if status, body := fetch(address + "health"); status != http.StatusOK || !strings.Contains(body, "database reachable as agent") || strings.Contains(body, ": failed") {
		t.Errorf("health page: status %d\n%s", status, body)
	}
	if status, _ := fetch(origin + "/"); status != http.StatusNotFound {
		t.Errorf("without the token the dashboard must answer 404, got %d", status)
	}

	if err := command.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- command.Wait() }()
	select {
	case err := <-finished:
		stopped = true
		if err != nil {
			t.Fatalf("dashboard after interrupt: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("dashboard did not stop on interrupt")
	}
}
