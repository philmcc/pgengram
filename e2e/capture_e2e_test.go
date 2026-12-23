package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// hook runs a hook command the way an agent does: the payload on standard
// input. It returns standard output and the exit code.
func (m *machine) hook(workingDirectory string, payload any, arguments ...string) (string, int) {
	m.world.t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		m.world.t.Fatal(err)
	}
	command := exec.Command(m.world.binary, arguments...)
	command.Dir = workingDirectory
	command.Env = m.environment()
	command.Stdin = bytes.NewReader(encoded)
	var standardOutput, standardError bytes.Buffer
	command.Stdout, command.Stderr = &standardOutput, &standardError
	exitCode := 0
	if err := command.Run(); err != nil {
		exitError, isExit := err.(*exec.ExitError)
		if !isExit {
			m.world.t.Fatalf("run hook %v: %v", arguments, err)
		}
		exitCode = exitError.ExitCode()
	}
	m.world.record("hook-stdout:", standardOutput.Bytes())
	m.world.record("hook-stderr:", standardError.Bytes())
	return standardOutput.String(), exitCode
}

func claudePayload(sessionID, checkout, eventName string, extra map[string]any) map[string]any {
	payload := map[string]any{"session_id": sessionID, "transcript_path": "/nonexistent/transcript.jsonl", "cwd": checkout,
		"permission_mode": "default", "hook_event_name": eventName}
	for key, value := range extra {
		payload[key] = value
	}
	return payload
}

// record sends one Claude Code hook payload through `pgengram record`.
func (m *machine) record(sessionID, eventName string, extra map[string]any) {
	m.world.t.Helper()
	standardOutput, exitCode := m.hook(m.checkout, claudePayload(sessionID, m.checkout, eventName, extra), "record", "--agent", "claude-code", "--managed-by", "pgengram")
	if exitCode != 0 || standardOutput != "" {
		m.world.t.Fatalf("record must exit 0 and print nothing; exit %d, stdout %q", exitCode, standardOutput)
	}
}

func (m *machine) newCheckout(remote string) {
	m.world.t.Helper()
	m.checkout = filepath.Join(m.world.root, m.name, "work", "reports")
	if err := os.MkdirAll(m.checkout, 0o755); err != nil {
		m.world.t.Fatal(err)
	}
	gitIn(m.world.t, m.checkout, "init", "-q", "-b", "main")
	gitIn(m.world.t, m.checkout, "remote", "add", "origin", remote)
}

// captureWorld prepares a deployment, a workspace and a device, and installs
// Claude Code on one machine with an agent login.
func captureWorld(t *testing.T) (*world, *machine, *machine, string, string) {
	t.Helper()
	w, owner := newWorld(t)
	w.admin(owner, "init")
	workspaceID := w.admin(owner, "workspace", "create", "--name", "personal", "--policy", "personal")["workspace_id"].(string)
	deviceID := w.admin(owner, "device", "register", "--workspace", workspaceID, "--alias", "laptop")["device_id"].(string)
	laptop := w.newMachine("laptop")
	w.installAgents(owner, laptop, workspaceID, deviceID, "claude-code")
	return w, owner, laptop, workspaceID, deviceID
}

func (w *world) installAgents(owner, target *machine, workspaceID, deviceID, agentKinds string) map[string]any {
	w.t.Helper()
	descriptorPath := filepath.Join(w.root, "owner", target.name+"-"+strings.ReplaceAll(agentKinds, ",", "-")+".agents.json")
	w.admin(owner, "agent", "issue", "--workspace", workspaceID, "--device", deviceID, "--agent", agentKinds, "--out", descriptorPath)
	contents, err := os.ReadFile(descriptorPath)
	if err != nil {
		w.t.Fatal(err)
	}
	descriptor := struct {
		Agents []struct {
			ConnectionURL string `json:"connection_url"`
		} `json:"agents"`
	}{}
	_ = json.Unmarshal(contents, &descriptor)
	for _, entry := range descriptor.Agents {
		_, afterScheme, _ := strings.Cut(entry.ConnectionURL, "://")
		credentials, _, _ := strings.Cut(afterScheme, "@")
		if _, password, hasPassword := strings.Cut(credentials, ":"); hasPassword {
			w.secrets = append(w.secrets, password)
		}
	}
	for _, kind := range strings.Split(agentKinds, ",") {
		directory := map[string]string{"claude-code": ".claude", "codex": ".codex", "antigravity": ".gemini/config", "opencode": ".config/opencode", "grok": ".grok"}[kind]
		if err := os.MkdirAll(filepath.Join(w.root, target.name, "home", directory), 0o700); err != nil {
			w.t.Fatal(err)
		}
	}
	installed := target.mustRun(w.root, "install", "--all", "--descriptor", descriptorPath, "--local-only", "--yes")
	if _, err := os.Stat(descriptorPath); !os.IsNotExist(err) {
		w.t.Fatal("install must delete the descriptor once every credential in it is imported")
	}
	return installed
}

func TestRecordedSessionSurvivesAKillAndBriefsTheNextAgent(t *testing.T) {
	w, owner, laptop, workspaceID, _ := captureWorld(t)
	laptop.newCheckout("https://git.example.invalid/acme/reports.git")
	if err := os.WriteFile(filepath.Join(laptop.checkout, "build.go"), []byte("package reports\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, laptop.checkout, "add", ".")
	gitIn(t, laptop.checkout, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "first")

	// The installer wrote hooks into the fake home's Claude Code settings.
	settings, err := os.ReadFile(filepath.Join(w.root, "laptop", "home", ".claude", "settings.json"))
	if err != nil || !strings.Contains(string(settings), "record --agent claude-code") || !strings.Contains(string(settings), "brief --agent claude-code") {
		t.Fatalf("hooks were not installed: %v\n%s", err, settings)
	}

	const secret = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	const session = "session-that-gets-killed"
	laptop.record(session, "SessionStart", map[string]any{"source": "startup"})
	laptop.record(session, "UserPromptSubmit", map[string]any{"prompt": "Make the monthly report build pass"})
	laptop.record(session, "PostToolUse", map[string]any{"tool_name": "Edit", "tool_use_id": "t1",
		"tool_input":    map[string]any{"file_path": filepath.Join(laptop.checkout, "build.go"), "old_string": "a", "new_string": "b"},
		"tool_response": map[string]any{"filePath": filepath.Join(laptop.checkout, "build.go")}})
	laptop.record(session, "PostToolUseFailure", map[string]any{"tool_name": "Bash", "tool_use_id": "t2",
		"tool_input": map[string]any{"command": "go test ./..."},
		"error":      "Exit code 1\nbuild.go:12:4: undefined: monthTotal\nAWS_SECRET_ACCESS_KEY=" + secret + "\nFAIL"})
	// No Stop, no SessionEnd: the agent was killed here.

	flushed := laptop.mustRun(w.root, "flush")
	if waiting := flushed["events_waiting"].(float64); waiting != 0 {
		t.Fatalf("events still waiting after flush: %v", flushed)
	}

	// Nothing the device stored or sent holds the secret.
	_ = filepath.Walk(laptop.configDir, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			if contents, _ := os.ReadFile(path); bytes.Contains(contents, []byte(secret)) {
				t.Errorf("secret found in %s", path)
			}
		}
		return nil
	})

	listed := laptop.mustRun(laptop.checkout, "sessions")
	sessions := asList(listed["sessions"])
	if len(sessions) != 1 {
		t.Fatalf("want one recorded session, got %v", listed)
	}
	header := asMap(t, sessions[0], "session")
	if header["ended"] != false || header["event_count"].(float64) != 4 {
		t.Fatalf("session header: %v", header)
	}
	detail := laptop.mustRun(laptop.checkout, "sessions", "--session", header["session_id"].(string))
	encodedDetail, _ := json.Marshal(detail)
	if bytes.Contains(encodedDetail, []byte(secret)) {
		t.Fatal("the database returned the secret")
	}
	if !bytes.Contains(encodedDetail, []byte("undefined: monthTotal")) {
		t.Fatalf("the failure's error line was not kept: %s", encodedDetail)
	}
	if bytes.Contains(encodedDetail, []byte(laptop.checkout)) {
		t.Fatalf("an absolute path reached the database: %s", encodedDetail)
	}

	// A different session, as the next agent would start it, is briefed.
	briefing, exitCode := laptop.hook(laptop.checkout, claudePayload("the-next-session", laptop.checkout, "SessionStart", map[string]any{"source": "startup"}),
		"brief", "--agent", "claude-code", "--managed-by", "pgengram")
	if exitCode != 0 {
		t.Fatalf("brief exited %d", exitCode)
	}
	for _, want := range []string{"recorded history", "stopped without ending", "Make the monthly report build pass", "go test ./...", "build.go"} {
		if !strings.Contains(briefing, want) {
			t.Errorf("briefing lacks %q:\n%s", want, briefing)
		}
	}
	if len([]rune(briefing)) > 1600 || strings.Contains(briefing, secret) {
		t.Fatalf("briefing too long or leaking:\n%s", briefing)
	}
	// The session's own start hook is not told about itself.
	if own, _ := laptop.hook(laptop.checkout, claudePayload(session, laptop.checkout, "SessionStart", nil), "brief", "--agent", "claude-code"); own != "" {
		t.Fatalf("a session was briefed about itself:\n%s", own)
	}

	// The MCP server in automatic mode serves the same project without a binding.
	started, err := laptop.tryStartAutomaticAgent("claude-code")
	if err != nil {
		t.Fatalf("start automatic MCP: %v\n%s", err, started.stderr.String())
	}
	names := started.toolNames()
	sort.Strings(names)
	for _, want := range []string{"get_briefing", "get_session", "list_patterns", "leave_handover", "resume_work"} {
		if !strings.Contains(strings.Join(names, " "), want) {
			t.Errorf("automatic MCP lacks tool %s: %v", want, names)
		}
	}
	fromTool := started.must("get_briefing", map[string]any{})
	if asMap(t, fromTool["last_session"], "last_session")["interrupted"] != true {
		t.Fatalf("get_briefing: %v", fromTool)
	}
	started.must("leave_handover", map[string]any{"title": "Monthly report build", "observed": "monthTotal is undefined in build.go",
		"next_step": "Define monthTotal in build.go"})

	// A second computer with the same repository reaches the same project.
	desktopDevice := w.admin(owner, "device", "register", "--workspace", workspaceID, "--alias", "desktop")["device_id"].(string)
	desktop := w.newMachine("desktop")
	w.installAgents(owner, desktop, workspaceID, desktopDevice, "claude-code")
	desktop.newCheckout("git@git.example.invalid:acme/reports.git")
	gitIn(t, desktop.checkout, "pull", "-q", laptop.checkout, "main")
	fromDesktop, _ := desktop.hook(desktop.checkout, claudePayload("desktop-session", desktop.checkout, "SessionStart", nil), "brief", "--agent", "claude-code")
	for _, want := range []string{"stopped without ending", "Define monthTotal in build.go"} {
		if !strings.Contains(fromDesktop, want) {
			t.Errorf("the other computer's briefing lacks %q:\n%s", want, fromDesktop)
		}
	}

	// A different repository on the same computer is a different project.
	other := filepath.Join(w.root, "laptop", "work", "unrelated")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, other, "init", "-q", "-b", "main")
	if text, _ := laptop.hook(other, claudePayload("other-session", other, "SessionStart", nil), "brief", "--agent", "claude-code"); text != "" {
		t.Fatalf("an unrelated folder was briefed with another project's history:\n%s", text)
	}

	// No secret reached any output.
	for _, known := range append(w.secrets, secret) {
		if known != "" && bytes.Contains(w.transcript.Bytes(), []byte(known)) {
			t.Fatal("a secret appeared in command output")
		}
	}
}

func (m *machine) tryStartAutomaticAgent(agentKind string) (*agent, error) {
	saved := m.bindingID
	defer func() { m.bindingID = saved }()
	return m.tryStartAgentWith("automatic", m.checkout, "mcp", "--stdio", "--auto", "--agent", agentKind)
}

func TestRecordIsFastSilentAndKeepsEventsWhileTheDatabaseIsDown(t *testing.T) {
	w, _, laptop, _, _ := captureWorld(t)
	laptop.newCheckout("https://git.example.invalid/acme/outage.git")
	gitIn(t, laptop.checkout, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "first")

	// Point the stored credential at a port where nothing listens.
	credentialDirectory := filepath.Join(w.root, "laptop", "credentials")
	entries, err := os.ReadDir(credentialDirectory)
	if err != nil || len(entries) != 1 {
		t.Fatalf("want one stored credential: %v %v", entries, err)
	}
	credentialPath := filepath.Join(credentialDirectory, entries[0].Name())
	original, _ := os.ReadFile(credentialPath)
	broken := []byte(strings.Replace(string(original), "@127.0.0.1:", "@127.0.0.1:1", 1))
	if bytes.Equal(broken, original) {
		broken = []byte(strings.Replace(string(original), "@localhost:", "@localhost:1", 1))
	}
	if bytes.Equal(broken, original) {
		t.Skip("the test database is not on a loopback address this test knows how to break")
	}
	if err := os.WriteFile(credentialPath, broken, 0o600); err != nil {
		t.Fatal(err)
	}

	const session = "outage-session"
	laptop.record(session, "SessionStart", nil)
	var durations []time.Duration
	for index := 0; index < 60; index++ {
		started := time.Now()
		laptop.record(session, "PostToolUse", map[string]any{"tool_name": "Bash", "tool_use_id": fmt.Sprint(index),
			"tool_input": map[string]any{"command": fmt.Sprintf("echo step %d", index)}, "tool_response": map[string]any{"stdout": "ok"}})
		durations = append(durations, time.Since(started))
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p95 := durations[len(durations)*95/100]
	t.Logf("record latency with the database down: median %v, p95 %v", durations[len(durations)/2], p95)
	if p95 > 100*time.Millisecond {
		t.Errorf("record p95 %v is too slow for a hook", p95)
	}
	// The briefing gives up quietly.
	startedAt := time.Now()
	if text, exitCode := laptop.hook(laptop.checkout, claudePayload("x", laptop.checkout, "SessionStart", nil), "brief", "--agent", "claude-code"); text != "" || exitCode != 0 {
		t.Fatalf("brief with the database down must print nothing and exit 0: %q %d", text, exitCode)
	}
	if elapsed := time.Since(startedAt); elapsed > 4*time.Second {
		t.Errorf("brief took %v with the database down", elapsed)
	}
	_, _, exitCode := laptop.run(w.root, "flush")
	if exitCode == 0 {
		t.Fatal("flush must report failure while the database is unreachable")
	}

	// The database comes back: everything queued arrives once, in order.
	if err := os.WriteFile(credentialPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	flushed := laptop.mustRun(w.root, "flush")
	if flushed["events_waiting"].(float64) != 0 {
		t.Fatalf("flush after recovery: %v", flushed)
	}
	listed := laptop.mustRun(laptop.checkout, "sessions")
	header := asMap(t, asList(listed["sessions"])[0], "session")
	if header["event_count"].(float64) != 61 {
		t.Fatalf("want 61 events after the outage, got %v", header["event_count"])
	}
	detail := laptop.mustRun(laptop.checkout, "sessions", "--session", header["session_id"].(string), "--limit", "200")
	previous := 0.0
	for _, item := range asList(detail["events"]) {
		sequence := asMap(t, item, "event")["client_seq"].(float64)
		if sequence != previous+1 {
			t.Fatalf("events out of order or missing after %v: %v", previous, sequence)
		}
		previous = sequence
	}
	again := laptop.mustRun(w.root, "flush")
	if delivered := asMap(t, again["report"], "report")["events_delivered"].(float64); delivered != 0 {
		t.Fatalf("a second flush delivered %v events again", delivered)
	}
}

func TestPauseExcludeIgnoreFileAndUninstallStopRecording(t *testing.T) {
	w, _, laptop, _, _ := captureWorld(t)
	laptop.newCheckout("https://git.example.invalid/acme/private.git")
	waiting := func() float64 {
		t.Helper()
		_, _, _ = laptop.run(w.root, "flush")
		listed, _, exitCode := laptop.run(laptop.checkout, "sessions")
		if exitCode != 0 {
			return -1
		}
		return float64(len(asList(listed["sessions"])))
	}
	prompt := func(session string) {
		laptop.record(session, "UserPromptSubmit", map[string]any{"prompt": "hello"})
	}

	laptop.mustRun(w.root, "pause")
	prompt("paused")
	laptop.mustRun(w.root, "unpause")
	laptop.mustRun(w.root, "exclude", "add", "--path", filepath.Dir(laptop.checkout))
	prompt("excluded-path")
	laptop.mustRun(w.root, "exclude", "remove", "--path", filepath.Dir(laptop.checkout))
	laptop.mustRun(w.root, "exclude", "add", "--host", "git.example.invalid")
	prompt("excluded-host")
	// An excluded repository is not even enrolled: the briefing is empty and
	// a command that needs the project is refused.
	if output, _ := laptop.hook(laptop.checkout, claudePayload("excluded-host", laptop.checkout, "SessionStart", nil), "brief", "--agent", "claude-code"); strings.TrimSpace(output) != "" {
		t.Fatalf("a briefing was printed for an excluded repository: %q", output)
	}
	if _, _, exitCode := laptop.run(laptop.checkout, "sessions"); exitCode == 0 {
		t.Fatal("an excluded repository was enrolled and listed")
	}
	laptop.mustRun(w.root, "exclude", "remove", "--host", "git.example.invalid")
	if err := os.WriteFile(filepath.Join(laptop.checkout, ".pgengram-ignore"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	prompt("ignored")
	if got := waiting(); got > 0 {
		t.Fatalf("%v session(s) were recorded while paused, excluded or ignored", got)
	}
	_ = os.Remove(filepath.Join(laptop.checkout, ".pgengram-ignore"))
	prompt("recorded")
	if got := waiting(); got != 1 {
		t.Fatalf("want exactly the one allowed session, got %v", got)
	}

	// doctor is healthy, then uninstall removes hooks and credential.
	doctor := laptop.mustRun(w.root, "doctor")
	if doctor["healthy"] != true {
		t.Fatalf("doctor: %v", doctor)
	}
	settingsPath := filepath.Join(w.root, "laptop", "home", ".claude", "settings.json")
	laptop.mustRun(w.root, "uninstall", "claude-code", "--yes")
	if contents, err := os.ReadFile(settingsPath); err == nil && strings.Contains(string(contents), "pgengram") {
		t.Fatalf("uninstall left hook entries:\n%s", contents)
	}
	prompt("after-uninstall")
	if _, _, exitCode := laptop.run(laptop.checkout, "sessions"); exitCode == 0 {
		t.Fatal("the credential still works after uninstall")
	}
}

func TestInstallShowsChangesAndNeedsConfirmation(t *testing.T) {
	w, owner := newWorld(t)
	w.admin(owner, "init")
	workspaceID := w.admin(owner, "workspace", "create", "--name", "personal", "--policy", "personal")["workspace_id"].(string)
	deviceID := w.admin(owner, "device", "register", "--workspace", workspaceID, "--alias", "laptop")["device_id"].(string)
	laptop := w.newMachine("laptop")
	home := filepath.Join(w.root, "laptop", "home")
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	existing := "{\n  \"model\": \"opus\",\n  \"hooks\": {\n    \"Stop\": [\n      {\n        \"hooks\": [\n          {\n            \"type\": \"command\",\n            \"command\": \"say done\"\n          }\n        ]\n      }\n    ]\n  }\n}\n"
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	if err := os.WriteFile(settingsPath, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	descriptorPath := filepath.Join(w.root, "owner", "laptop.agents.json")
	w.admin(owner, "agent", "issue", "--workspace", workspaceID, "--device", deviceID, "--agent", "claude-code", "--out", descriptorPath)

	// --dry-run changes nothing and keeps the descriptor.
	_, shown, exitCode := laptop.run(w.root, "install", "claude-code", "--descriptor", descriptorPath, "--local-only", "--dry-run")
	if exitCode != 0 || !strings.Contains(shown, settingsPath) {
		t.Fatalf("dry run must show the file it would change (exit %d):\n%s", exitCode, shown)
	}
	if contents, _ := os.ReadFile(settingsPath); string(contents) != existing {
		t.Fatal("dry run changed the settings file")
	}
	if _, err := os.Stat(descriptorPath); err != nil {
		t.Fatal("dry run removed the descriptor")
	}
	// Without --yes and with no answer, nothing is changed.
	if _, _, exitCode := laptop.run(w.root, "install", "claude-code", "--descriptor", descriptorPath, "--local-only"); exitCode == 0 {
		t.Fatal("install without confirmation must not succeed")
	}
	if contents, _ := os.ReadFile(settingsPath); string(contents) != existing {
		t.Fatal("unconfirmed install changed the settings file")
	}
	// Confirmed: the owner's own hook and setting survive, with a backup.
	laptop.mustRun(w.root, "install", "claude-code", "--descriptor", descriptorPath, "--local-only", "--yes")
	contents, _ := os.ReadFile(settingsPath)
	for _, want := range []string{"say done", "\"model\": \"opus\"", "record --agent claude-code"} {
		if !strings.Contains(string(contents), want) {
			t.Errorf("settings after install lack %q:\n%s", want, contents)
		}
	}
	backups, _ := filepath.Glob(settingsPath + ".pgengram-backup-*")
	if len(backups) != 1 {
		t.Fatalf("want one backup, got %v", backups)
	}
	if backup, _ := os.ReadFile(backups[0]); string(backup) != existing {
		t.Fatal("the backup does not hold the original settings")
	}
	// Installing again is a no-op; uninstall restores the original bytes.
	laptop.mustRun(w.root, "install", "claude-code", "--yes")
	if again, _ := os.ReadFile(settingsPath); string(again) != string(contents) {
		t.Fatal("a second install changed the file")
	}
	laptop.mustRun(w.root, "uninstall", "claude-code", "--yes")
	if restored, _ := os.ReadFile(settingsPath); string(restored) != existing {
		t.Fatalf("uninstall did not restore the original settings:\n%s", restored)
	}
}

func TestSetupPreparesEverythingForOnePersonInOneCommand(t *testing.T) {
	w, owner := newWorld(t)
	home := filepath.Join(w.root, "owner", "home")
	for _, directory := range []string{".claude", ".codex"} {
		if err := os.MkdirAll(filepath.Join(home, directory), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// A dry run changes neither the settings nor the database.
	if preview := w.admin(owner, "setup", "--dry-run", "--device-alias", "this-mac"); preview["database_contacted"] != false || len(asList(preview["would_install"])) != 2 {
		t.Fatalf("dry run: %v", preview)
	}
	adminURL, err := os.ReadFile(w.adminFile)
	if err != nil {
		t.Fatal(err)
	}
	connection, err := pgx.Connect(context.Background(), strings.TrimSpace(string(adminURL)))
	if err != nil {
		t.Fatal(err)
	}
	var isInstalled bool
	err = connection.QueryRow(context.Background(), `SELECT to_regnamespace('engram') IS NOT NULL`).Scan(&isInstalled)
	_ = connection.Close(context.Background())
	if err != nil || isInstalled {
		t.Fatalf("a dry run prepared the database: %v %v", isInstalled, err)
	}
	first := w.admin(owner, "setup", "--yes", "--device-alias", "this-mac")
	installed := asList(first["installed"])
	if len(installed) != 2 {
		t.Fatalf("setup should install the two agents found: %v", first)
	}
	owner.checkout = filepath.Join(w.root, "owner", "work", "thing")
	if err := os.MkdirAll(owner.checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	owner.record("s1", "UserPromptSubmit", map[string]any{"prompt": "first words"})
	owner.mustRun(w.root, "flush")
	if listed := owner.mustRun(owner.checkout, "sessions", "--agent", "claude-code"); len(asList(listed["sessions"])) != 1 {
		t.Fatalf("nothing recorded after setup: %v", listed)
	}
	// Running setup again reuses the workspace, device and credentials.
	second := w.admin(owner, "setup", "--yes", "--device-alias", "this-mac")
	if second["workspace_id"] != first["workspace_id"] || second["device_id"] != first["device_id"] {
		t.Fatalf("setup is not repeatable: %v vs %v", first, second)
	}
	for _, item := range asList(second["installed"]) {
		if asMap(t, item, "installed")["credential_imported"] == true {
			t.Fatal("a second setup issued a new credential")
		}
	}
	if doctor := owner.mustRun(w.root, "doctor"); doctor["healthy"] != true {
		t.Fatalf("doctor after setup: %v", doctor)
	}

	// A credential the database no longer accepts is replaced by setup.
	var claudeLogin string
	for _, item := range asList(first["installed"]) {
		entry := asMap(t, item, "installed")
		if entry["agent_kind"] == "claude-code" {
			claudeLogin, _ = entry["login"].(string)
		}
	}
	if claudeLogin == "" {
		t.Fatalf("setup did not report the login it issued: %v", first)
	}
	w.admin(owner, "agent", "revoke", "--login", claudeLogin)
	third := w.admin(owner, "setup", "--yes", "--device-alias", "this-mac")
	replaced := 0
	for _, item := range asList(third["installed"]) {
		entry := asMap(t, item, "installed")
		if entry["credential_imported"] == true {
			replaced++
			if entry["agent_kind"] != "claude-code" {
				t.Fatalf("setup replaced a working credential: %v", entry)
			}
		}
	}
	if replaced != 1 {
		t.Fatalf("setup should replace exactly the revoked credential: %v", third)
	}
	if doctor := owner.mustRun(w.root, "doctor"); doctor["healthy"] != true {
		t.Fatalf("doctor after replacing a revoked credential: %v", doctor)
	}
}

func TestSetupAsksAgentByAgentAndCarriesOnPastOneItCannotEdit(t *testing.T) {
	w, owner := newWorld(t)
	home := filepath.Join(w.root, "owner", "home")
	for _, directory := range []string{".claude", ".codex", ".gemini/config", ".config/opencode"} {
		if err := os.MkdirAll(filepath.Join(home, directory), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Antigravity comes first in the order and cannot be edited.
	broken := filepath.Join(home, ".gemini", "config", "hooks.json")
	if err := os.WriteFile(broken, []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	arguments := []string{"setup", "--device-alias", "this-mac", "--dsn-file", w.adminFile, "--local-only"}
	if w.poolerAddress != "" {
		arguments = append(arguments, "--host", w.poolerAddress)
	}
	preview, _, exitCode := owner.run(w.root, append(arguments, "--dry-run")...)
	if exitCode != 1 || len(asList(preview["would_install"])) != 3 || len(asList(preview["failed"])) != 1 {
		t.Fatalf("dry run: exit %d %v", exitCode, preview)
	}
	// Yes to claude-code, no to codex, yes to opencode.
	output, standardError, exitCode := owner.runWithInput(w.root, "yes\nno\nyes\n", arguments...)
	if exitCode != 1 || !strings.Contains(standardError, "fix_suggestion") {
		t.Fatalf("a failed agent must be reported: exit %d\n%s", exitCode, standardError)
	}
	failed := asList(output["failed"])
	if len(failed) != 1 || asMap(t, failed[0], "failed")["agent_kind"] != "antigravity" {
		t.Fatalf("failed: %v", output)
	}
	logins := map[string]bool{}
	for _, item := range asList(output["installed"]) {
		entry := asMap(t, item, "installed")
		login, _ := entry["login"].(string)
		logins[entry["agent_kind"].(string)] = login != ""
		if isSkipped := entry["skipped"] != nil; isSkipped != (entry["agent_kind"] == "codex") {
			t.Fatalf("skipped: %v", entry)
		}
	}
	if len(logins) != 3 || !logins["claude-code"] || logins["codex"] || !logins["opencode"] {
		t.Fatalf("logins: %v in %v", logins, output)
	}
	if entries, _ := os.ReadDir(filepath.Join(home, ".codex")); len(entries) != 0 {
		t.Fatalf("codex was refused but changed: %v", entries)
	}
	if contents, _ := os.ReadFile(broken); string(contents) != "{ not json" {
		t.Fatalf("the unreadable file was changed: %s", contents)
	}
	// No login exists for an agent that was refused or could not be edited.
	adminURL, err := os.ReadFile(w.adminFile)
	if err != nil {
		t.Fatal(err)
	}
	connection, err := pgx.Connect(context.Background(), strings.TrimSpace(string(adminURL)))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close(context.Background())
	var issuedCount int
	if err := connection.QueryRow(context.Background(), `SELECT count(*) FROM engram.agent_login WHERE agent_kind IN ('codex', 'antigravity')`).Scan(&issuedCount); err != nil || issuedCount != 0 {
		t.Fatalf("logins were issued for agents not installed: %d %v", issuedCount, err)
	}
	if doctor := owner.mustRun(w.root, "doctor"); doctor["healthy"] != true {
		t.Fatalf("doctor: %v", doctor)
	}
}
