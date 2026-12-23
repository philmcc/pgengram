package recorder

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/philmcc/pgengram/internal/agentstore"
	"github.com/philmcc/pgengram/internal/capture"
	"github.com/philmcc/pgengram/internal/capture/projectkey"
	"github.com/philmcc/pgengram/internal/capture/spool"
)

const (
	agentKindClaudeCode = "claude-code"
	testSessionID       = "claude-session-0001"

	awsSecretValue      = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	passwordSecretValue = "hunter2hunter2"
	urlPasswordValue    = "s3cretpw"
	// githubTokenValue is 40 characters: "ghp_" and 36 letters and digits.
	githubTokenValue = "ghp_Zk3Qw9Lm2Xv7Bn4Tr8Yp1Hs6Dc5Jf0GaUeRi"
)

var sixteenHexadecimalCharacters = regexp.MustCompile(`^[0-9a-f]{16}$`)

// recorderFixture is a private store under a fake home directory with a
// recorder whose clock and environment the test controls.
type recorderFixture struct {
	t             *testing.T
	homeDirectory string
	store         *agentstore.Store
	recorder      *Recorder
	now           time.Time
	environment   map[string]string
}

func newRecorderFixture(t *testing.T) *recorderFixture {
	t.Helper()
	// Keep the developer's own git configuration out of the test repositories.
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	homeDirectory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store, err := agentstore.Open(filepath.Join(homeDirectory, ".config", "pgengram"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	fixture := &recorderFixture{t: t, homeDirectory: homeDirectory, store: store,
		now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC), environment: map[string]string{}}
	fixture.installAgent(agentKindClaudeCode)
	fixture.recorder = &Recorder{
		Store:         store,
		Now:           func() time.Time { return fixture.now },
		HomeDirectory: homeDirectory,
		LookupEnv:     func(name string) string { return fixture.environment[name] },
		WorkingDirectory: func() (string, error) {
			return "", fmt.Errorf("the test gave no working directory")
		},
	}
	return fixture
}

func (f *recorderFixture) installAgent(agentKind string) {
	f.t.Helper()
	if err := f.store.SaveProfile(&agentstore.Profile{AgentKind: agentKind, DeviceID: "device-0001", DeploymentID: "deployment-0001"}); err != nil {
		f.t.Fatalf("save profile: %v", err)
	}
}

func runGit(t *testing.T, directory string, arguments ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", directory}, arguments...)...)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(arguments, " "), err, output)
	}
}

// createRepository makes a real git repository with one commit under the
// fake home directory and returns its canonical root. remoteURL may be "".
func (f *recorderFixture) createRepository(name, remoteURL string) string {
	f.t.Helper()
	repositoryRoot := filepath.Join(f.homeDirectory, "projects", name)
	if err := os.MkdirAll(filepath.Join(repositoryRoot, "internal"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repositoryRoot, "internal", "config.go"), []byte("package internal\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
	runGit(f.t, repositoryRoot, "init", "--quiet", "--initial-branch=main")
	runGit(f.t, repositoryRoot, "add", ".")
	runGit(f.t, repositoryRoot, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "--quiet", "-m", "initial")
	if remoteURL != "" {
		runGit(f.t, repositoryRoot, "remote", "add", "origin", remoteURL)
	}
	return repositoryRoot
}

// encodePayload builds a Claude Code hook payload.
func encodePayload(t *testing.T, workingDirectory, hookEventName string, extraFields map[string]any) []byte {
	t.Helper()
	fields := map[string]any{"session_id": testSessionID, "cwd": workingDirectory, "hook_event_name": hookEventName,
		"permission_mode": "default"}
	for name, value := range extraFields {
		fields[name] = value
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func shellPayload(t *testing.T, workingDirectory, commandLine string) []byte {
	return encodePayload(t, workingDirectory, "PostToolUse", map[string]any{"tool_name": "Bash",
		"tool_input":    map[string]any{"command": commandLine},
		"tool_response": map[string]any{"stdout": "ok", "stderr": "", "interrupted": false}})
}

func failedShellPayload(t *testing.T, workingDirectory, commandLine, errorText string) []byte {
	return encodePayload(t, workingDirectory, "PostToolUseFailure", map[string]any{"tool_name": "Bash",
		"tool_input": map[string]any{"command": commandLine}, "error": errorText})
}

// fixturePayload loads one of the adapter's realistic Claude Code payloads
// and points its working directory at the test repository.
func fixturePayload(t *testing.T, fixtureName, workingDirectory string) []byte {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join("..", "adapter", "testdata", "hooks", "claude-code", fixtureName))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(contents, &fields); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	fields["cwd"] = workingDirectory
	encoded, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func (f *recorderFixture) record(agentKind string, payload []byte) Outcome {
	f.t.Helper()
	outcome, err := f.recorder.Record(context.Background(), agentKind, payload)
	if err != nil {
		f.t.Fatalf("Record: %v", err)
	}
	return outcome
}

func (f *recorderFixture) queue() *spool.Queue {
	f.t.Helper()
	queue, err := spool.Open(f.store.SpoolDirectory())
	if err != nil {
		f.t.Fatalf("open queue: %v", err)
	}
	return queue
}

// queuedEvents returns every pending event, session by session.
func (f *recorderFixture) queuedEvents() []capture.Event {
	f.t.Helper()
	queue := f.queue()
	segments, err := queue.Pending()
	if err != nil {
		f.t.Fatalf("pending: %v", err)
	}
	var events []capture.Event
	for _, segment := range segments {
		batch, _, err := queue.ReadBatch(segment, 10000)
		if err != nil {
			f.t.Fatalf("read batch: %v", err)
		}
		events = append(events, batch...)
	}
	return events
}

func (f *recorderFixture) requireNothingQueued() {
	f.t.Helper()
	stats, err := f.queue().Stats()
	if err != nil {
		f.t.Fatalf("queue stats: %v", err)
	}
	if stats.PendingEvents != 0 {
		f.t.Errorf("%d events are queued, want none", stats.PendingEvents)
	}
}

func (f *recorderFixture) onlyQueuedEvent() capture.Event {
	f.t.Helper()
	events := f.queuedEvents()
	if len(events) != 1 {
		f.t.Fatalf("%d events are queued, want exactly 1", len(events))
	}
	return events[0]
}

// storeBytes returns the raw bytes of every file under the store directory,
// which includes every file of the spool.
func (f *recorderFixture) storeBytes() string {
	f.t.Helper()
	var allBytes strings.Builder
	spoolFileCount := 0
	err := filepath.WalkDir(f.store.Directory(), func(path string, entry os.DirEntry, walkError error) error {
		if walkError != nil {
			return walkError
		}
		if entry.IsDir() {
			return nil
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.HasPrefix(path, f.store.SpoolDirectory()+string(filepath.Separator)) {
			spoolFileCount++
		}
		allBytes.WriteString("\n" + path + ":\n")
		allBytes.Write(contents)
		return nil
	})
	if err != nil {
		f.t.Fatalf("read store files: %v", err)
	}
	if spoolFileCount == 0 {
		f.t.Fatalf("no file was found under the spool directory %s", f.store.SpoolDirectory())
	}
	return allBytes.String()
}

func encodeEvent(t *testing.T, event *capture.Event) string {
	t.Helper()
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func requireDetailWithinLimit(t *testing.T, event *capture.Event) {
	t.Helper()
	encodedDetail, err := json.Marshal(event.Detail)
	if err != nil {
		t.Fatal(err)
	}
	if len(encodedDetail) > capture.MaximumDetailBytes {
		t.Errorf("the encoded detail is %d bytes, more than %d", len(encodedDetail), capture.MaximumDetailBytes)
	}
	if summaryCharacters := utf8.RuneCountInString(event.Summary); summaryCharacters > capture.MaximumSummaryCharacters {
		t.Errorf("the summary is %d characters, more than %d", summaryCharacters, capture.MaximumSummaryCharacters)
	}
}

// requireNoPartOfSecret fails when text holds the secret or any run of at
// least minimumLeak consecutive characters of it.
func requireNoPartOfSecret(t *testing.T, text, secret string, minimumLeak int, where string) {
	t.Helper()
	for start := 0; start+minimumLeak <= len(secret); start++ {
		if fragment := secret[start : start+minimumLeak]; strings.Contains(text, fragment) {
			t.Errorf("%s contains %q, a part of the secret %q", where, fragment, secret)
			return
		}
	}
}

// wordFiller returns exactly length characters of ordinary words ending in a
// space, which no secret pattern matches.
func wordFiller(length int) string {
	var builder strings.Builder
	for index := 0; builder.Len() < length; index++ {
		fmt.Fprintf(&builder, "please update item %d of the list ", index)
	}
	return builder.String()[:length-1] + " "
}

func TestRecordOfAClaudeCodeBashPayloadQueuesOneEventWithTheCommandAsSummaryAFingerprintAndAGitProjectKey(t *testing.T) {
	testCases := []struct {
		name              string
		remoteURL         string
		expectedKeyPrefix string
	}{
		{"repository with a remote", "https://git.example.invalid/org/example-app.git", "git:"},
		{"repository without a remote", "", "gitlocal:"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newRecorderFixture(t)
			repositoryRoot := fixture.createRepository("example-app", testCase.remoteURL)

			outcome := fixture.record(agentKindClaudeCode, fixturePayload(t, "shell_success.json", repositoryRoot))
			if !outcome.Recorded || outcome.SkipReason != "" || outcome.EventKind != capture.KindToolSucceeded || outcome.ClientSequence != 1 {
				t.Errorf("outcome = %+v, want a recorded tool_succeeded event with sequence 1", outcome)
			}
			event := fixture.onlyQueuedEvent()
			if event.Summary != "go test ./..." {
				t.Errorf("summary = %q, want the command", event.Summary)
			}
			if !sixteenHexadecimalCharacters.MatchString(event.CommandFingerprint) {
				t.Errorf("command fingerprint = %q, want 16 hexadecimal characters", event.CommandFingerprint)
			}
			if event.ErrorFingerprint != "" {
				t.Errorf("a successful command has error fingerprint %q", event.ErrorFingerprint)
			}
			if !strings.HasPrefix(event.ProjectKey, testCase.expectedKeyPrefix) {
				t.Errorf("project key = %q, want prefix %q", event.ProjectKey, testCase.expectedKeyPrefix)
			}
			if event.ProjectTitle != "example-app" {
				t.Errorf("project title = %q, want example-app", event.ProjectTitle)
			}
			if event.AgentKind != agentKindClaudeCode || event.AgentSessionID != testSessionID || event.ClientSequence != 1 {
				t.Errorf("event identity = %q/%q/%d", event.AgentKind, event.AgentSessionID, event.ClientSequence)
			}
			if event.EventKind != capture.KindToolSucceeded || event.ToolCategory != capture.CategoryShell || event.ToolName != "Bash" {
				t.Errorf("event kind/category/tool = %q/%q/%q", event.EventKind, event.ToolCategory, event.ToolName)
			}
			if len(event.SourceCommit) != 40 || event.SourceBranch != "main" {
				t.Errorf("source commit %q or branch %q is wrong", event.SourceCommit, event.SourceBranch)
			}
			if !event.OccurredAt.Equal(fixture.now) {
				t.Errorf("occurred at %v, want the recorder's clock %v", event.OccurredAt, fixture.now)
			}
			encodedEvent := encodeEvent(t, &event)
			if strings.Contains(encodedEvent, fixture.homeDirectory) {
				t.Errorf("the encoded event contains the absolute home path %q:\n%s", fixture.homeDirectory, encodedEvent)
			}
			if strings.Contains(fixture.storeBytes()[strings.Index(fixture.storeBytes(), fixture.store.SpoolDirectory()):], "/fake/home") {
				t.Errorf("the spool holds the transcript path of the payload")
			}
			requireDetailWithinLimit(t, &event)
		})
	}
}

func TestRecordOfAFailedCommandNeverWritesItsSecretsToDiskButKeepsTheErrorLineAnExcerptAndAnErrorFingerprint(t *testing.T) {
	fixture := newRecorderFixture(t)
	repositoryRoot := fixture.createRepository("example-app", "")
	commandLine := "PGPASSWORD=" + passwordSecretValue + " psql postgres://user:" + urlPasswordValue + "@host/db -f migrate.sql"
	failureOutput := strings.Join([]string{
		"Exit code 1",
		"loading environment",
		"export AWS_SECRET_ACCESS_KEY=" + awsSecretValue,
		"connecting with password=" + passwordSecretValue,
		"dsn postgres://user:" + urlPasswordValue + "@host/db",
		"migrate.go:12:5: undefined: retryDelaySeconds",
		"build failed",
	}, "\n")

	outcome := fixture.record(agentKindClaudeCode, failedShellPayload(t, repositoryRoot, commandLine, failureOutput))
	if !outcome.Recorded || outcome.EventKind != capture.KindToolFailed {
		t.Fatalf("outcome = %+v, want a recorded tool_failed event", outcome)
	}

	// The raw bytes of every file under the store (the spool included).
	storeBytes := fixture.storeBytes()
	for _, secretValue := range []string{awsSecretValue, passwordSecretValue, urlPasswordValue} {
		if strings.Contains(storeBytes, secretValue) {
			t.Errorf("the secret %q was written to disk", secretValue)
		}
	}
	requireNoPartOfSecret(t, storeBytes, awsSecretValue, 12, "the store")

	event := fixture.onlyQueuedEvent()
	if !sixteenHexadecimalCharacters.MatchString(event.ErrorFingerprint) {
		t.Errorf("error fingerprint = %q, want 16 hexadecimal characters", event.ErrorFingerprint)
	}
	if !sixteenHexadecimalCharacters.MatchString(event.CommandFingerprint) {
		t.Errorf("command fingerprint = %q, want 16 hexadecimal characters", event.CommandFingerprint)
	}
	if errorLine, _ := event.Detail["error_line"].(string); errorLine != "migrate.go:12:5: undefined: retryDelaySeconds" {
		t.Errorf("error line = %q, want the compiler diagnostic", errorLine)
	}
	outputExcerpt, _ := event.Detail["output_excerpt"].(string)
	for _, expectedText := range []string{"Exit code 1", "loading environment", "migrate.go:12:5: undefined: retryDelaySeconds", "build failed", capture.RedactedPlaceholder} {
		if !strings.Contains(outputExcerpt, expectedText) {
			t.Errorf("the output excerpt lacks %q:\n%s", expectedText, outputExcerpt)
		}
	}
	if !strings.Contains(event.Summary, "psql") || !strings.Contains(event.Summary, "migrate.sql") || !strings.Contains(event.Summary, capture.RedactedPlaceholder) {
		t.Errorf("summary = %q, want the command with its secrets replaced", event.Summary)
	}
	requireDetailWithinLimit(t, &event)
}

func TestRecordKeepsASecretOnTheErrorLineItselfOutOfTheQueue(t *testing.T) {
	fixture := newRecorderFixture(t)
	repositoryRoot := fixture.createRepository("example-app", "")
	failureOutput := "Error: cannot connect to postgres://user:" + urlPasswordValue + "@host/db with token " + githubTokenValue
	fixture.record(agentKindClaudeCode, failedShellPayload(t, repositoryRoot, "make migrate", failureOutput))
	storeBytes := fixture.storeBytes()
	if strings.Contains(storeBytes, urlPasswordValue) {
		t.Errorf("the URL password on the error line was written to disk")
	}
	requireNoPartOfSecret(t, storeBytes, githubTokenValue, 8, "the store")
	event := fixture.onlyQueuedEvent()
	if errorLine, _ := event.Detail["error_line"].(string); !strings.HasPrefix(errorLine, "Error: cannot connect to ") {
		t.Errorf("error line = %q, want the filtered error line", errorLine)
	}
}

func TestRecordDoesNotLeaveAPartOfASecretThatStraddlesATruncationBoundary(t *testing.T) {
	// Characters 3990 to 4030 of the text are the secret, so a cut at the
	// 4000 character limit made before filtering would keep its first ten.
	textWithSecretAt := func(offset int) string {
		return wordFiller(offset) + githubTokenValue + " " + wordFiller(3000)
	}
	testCases := []struct {
		name    string
		payload func(t *testing.T, repositoryRoot string) []byte
	}{
		{"prompt cut at 4000 characters", func(t *testing.T, repositoryRoot string) []byte {
			return encodePayload(t, repositoryRoot, "UserPromptSubmit", map[string]any{"prompt": textWithSecretAt(3990)})
		}},
		{"prompt summary cut at 2000 characters", func(t *testing.T, repositoryRoot string) []byte {
			return encodePayload(t, repositoryRoot, "UserPromptSubmit", map[string]any{"prompt": textWithSecretAt(1990)})
		}},
		{"last assistant message cut at 4000 characters", func(t *testing.T, repositoryRoot string) []byte {
			return encodePayload(t, repositoryRoot, "Stop", map[string]any{"last_assistant_message": textWithSecretAt(3990)})
		}},
		{"command cut at 2000 characters", func(t *testing.T, repositoryRoot string) []byte {
			return shellPayload(t, repositoryRoot, "echo "+textWithSecretAt(1985))
		}},
		{"tool arguments cut at 1000 characters", func(t *testing.T, repositoryRoot string) []byte {
			return encodePayload(t, repositoryRoot, "PostToolUse", map[string]any{"tool_name": "mcp__fake_tracker__create_issue",
				"tool_input": map[string]any{"title": textWithSecretAt(980)}, "tool_response": "created"})
		}},
		{"tool summary cut at 300 characters", func(t *testing.T, repositoryRoot string) []byte {
			return encodePayload(t, repositoryRoot, "PostToolUse", map[string]any{"tool_name": "mcp__fake_tracker__create_issue",
				"tool_input": map[string]any{"title": textWithSecretAt(250)}, "tool_response": "created"})
		}},
		{"failure output line cut at 400 characters", func(t *testing.T, repositoryRoot string) []byte {
			return failedShellPayload(t, repositoryRoot, "make build", "Exit code 1\n"+textWithSecretAt(390)+"\nbuild failed")
		}},
		{"error line cut at 300 characters", func(t *testing.T, repositoryRoot string) []byte {
			return failedShellPayload(t, repositoryRoot, "make build", "Error: "+textWithSecretAt(283))
		}},
		{"failure output with a secret straddling the middle of the examined window", func(t *testing.T, repositoryRoot string) []byte {
			// One very long line: the window keeps its start and its end,
			// and the end begins inside the secret.
			return failedShellPayload(t, repositoryRoot, "make build",
				wordFiller(100000)+githubTokenValue+" "+wordFiller(rawWindowBytes/2-20-1))
		}},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newRecorderFixture(t)
			repositoryRoot := fixture.createRepository("example-app", "")
			outcome := fixture.record(agentKindClaudeCode, testCase.payload(t, repositoryRoot))
			if !outcome.Recorded {
				t.Fatalf("outcome = %+v, want a recorded event", outcome)
			}
			requireNoPartOfSecret(t, fixture.storeBytes(), githubTokenValue, 6, "the store")
			event := fixture.onlyQueuedEvent()
			requireDetailWithinLimit(t, &event)
		})
	}
}

func TestRecordCutsATenThousandCharacterPromptToTheSummaryAndDetailLimits(t *testing.T) {
	for _, fillerCharacter := range []string{"a", "é", "日", "🙂"} {
		t.Run("prompt of "+fillerCharacter, func(t *testing.T) {
			fixture := newRecorderFixture(t)
			repositoryRoot := fixture.createRepository("example-app", "")
			var promptBuilder strings.Builder
			for index := 0; index < 1000; index++ {
				fmt.Fprintf(&promptBuilder, "%03d %s ", index, strings.Repeat(fillerCharacter, 5))
			}
			prompt := promptBuilder.String()
			if promptCharacters := utf8.RuneCountInString(prompt); promptCharacters != 10000 {
				t.Fatalf("the test prompt is %d characters, want 10000", promptCharacters)
			}
			promptRunes := []rune(prompt)

			outcome := fixture.record(agentKindClaudeCode, encodePayload(t, repositoryRoot, "UserPromptSubmit", map[string]any{"prompt": prompt}))
			if !outcome.Recorded || outcome.EventKind != capture.KindPrompt {
				t.Fatalf("outcome = %+v", outcome)
			}
			event := fixture.onlyQueuedEvent()
			if event.Summary != string(promptRunes[:capture.MaximumSummaryCharacters]) {
				t.Errorf("summary is %d characters and is not the first %d of the prompt",
					utf8.RuneCountInString(event.Summary), capture.MaximumSummaryCharacters)
			}
			detailPrompt, hasDetailPrompt := event.Detail["prompt"].(string)
			if detailCharacters := utf8.RuneCountInString(detailPrompt); detailCharacters > capture.MaximumPromptCharacters {
				t.Errorf("detail prompt is %d characters, more than %d", detailCharacters, capture.MaximumPromptCharacters)
			}
			// 4000 characters fit the 8192 byte detail limit only when they
			// are at most two bytes each.
			if len(fillerCharacter) <= 2 {
				if !hasDetailPrompt || detailPrompt != string(promptRunes[:capture.MaximumPromptCharacters]) {
					t.Errorf("detail prompt is not the first %d characters of the prompt (it has %d)",
						capture.MaximumPromptCharacters, utf8.RuneCountInString(detailPrompt))
				}
			}
			if !utf8.ValidString(event.Summary) || !utf8.ValidString(detailPrompt) {
				t.Errorf("a multi-byte character was cut in half")
			}
			requireDetailWithinLimit(t, &event)
		})
	}
}

func TestFilterHandlesAFiveMegabyteCommandOutputInUnder200MillisecondsAndKeepsTheDetailWithinItsByteLimit(t *testing.T) {
	var outputBuilder strings.Builder
	outputBuilder.Grow(5*1024*1024 + 4096)
	for lineNumber := 0; outputBuilder.Len() < 5*1024*1024; lineNumber++ {
		fmt.Fprintf(&outputBuilder, "step %d: compiled package example.invalid/app/internal/module%d without problems ✓\n", lineNumber, lineNumber%97)
		if lineNumber%5000 == 0 {
			outputBuilder.WriteString("export AWS_SECRET_ACCESS_KEY=" + awsSecretValue + "\n")
		}
	}
	outputBuilder.WriteString("token " + githubTokenValue + "\nmain.go:12:5: undefined: retryDelaySeconds\nFAIL\n")
	hugeOutput := outputBuilder.String()
	exitStatus := 1
	rawEvent := &capture.RawEvent{AgentKind: agentKindClaudeCode, AgentSessionID: testSessionID, EventKind: capture.KindToolFailed,
		OccurredAt: time.Now(), ToolName: "Bash", ToolCategory: capture.CategoryShell, CommandLine: "go build ./...",
		CommandOutput: hugeOutput, ExitStatus: &exitStatus}
	resolved := &projectkey.Resolved{ExternalKey: "gitlocal:" + strings.Repeat("a", 64), Title: "example-app", RepositoryRoot: "/fake/projects/example-app"}
	testRecorder := &Recorder{HomeDirectory: "/fake/home"}

	// The fastest of a few runs, so that a busy machine does not fail the test.
	var event *capture.Event
	fastest := time.Hour
	for attempt := 0; attempt < 5; attempt++ {
		started := time.Now()
		event = testRecorder.Filter(rawEvent, resolved)
		if elapsed := time.Since(started); elapsed < fastest {
			fastest = elapsed
		}
	}
	if fastest >= 200*time.Millisecond {
		t.Errorf("filtering a 5 MB output took %v, want under 200 ms", fastest)
	}

	requireDetailWithinLimit(t, event)
	encodedEvent := encodeEvent(t, event)
	if len(encodedEvent) > spool.MaximumEncodedEventBytes {
		t.Errorf("the encoded event is %d bytes, more than the queue accepts", len(encodedEvent))
	}
	requireNoPartOfSecret(t, encodedEvent, awsSecretValue, 12, "the event")
	requireNoPartOfSecret(t, encodedEvent, githubTokenValue, 8, "the event")
	if outputBytes, _ := event.Detail["output_bytes"].(int); outputBytes != len(hugeOutput) {
		t.Errorf("output_bytes = %v, want %d", event.Detail["output_bytes"], len(hugeOutput))
	}
	if errorLine, _ := event.Detail["error_line"].(string); errorLine != "main.go:12:5: undefined: retryDelaySeconds" {
		t.Errorf("error line = %q, want the diagnostic near the end of the output", errorLine)
	}
	outputExcerpt, _ := event.Detail["output_excerpt"].(string)
	if !strings.Contains(outputExcerpt, "step 0: compiled") || !strings.Contains(outputExcerpt, "FAIL") {
		t.Errorf("the excerpt does not keep the start and the end of the output:\n%s", outputExcerpt)
	}
	if excerptCharacters := utf8.RuneCountInString(outputExcerpt); excerptCharacters > capture.MaximumFailureOutputCharacters {
		t.Errorf("the excerpt is %d characters, more than %d", excerptCharacters, capture.MaximumFailureOutputCharacters)
	}
	if !sixteenHexadecimalCharacters.MatchString(event.ErrorFingerprint) {
		t.Errorf("error fingerprint = %q", event.ErrorFingerprint)
	}
}

func TestRecordOfAFiveMegabyteFailedCommandQueuesOneBoundedEvent(t *testing.T) {
	fixture := newRecorderFixture(t)
	repositoryRoot := fixture.createRepository("example-app", "")
	hugeOutput := strings.Repeat("a line of ordinary build output that goes on for a while\n", 5*1024*1024/57) +
		"password=" + passwordSecretValue + "\nmain.go:12:5: undefined: retryDelaySeconds\n"
	outcome := fixture.record(agentKindClaudeCode, failedShellPayload(t, repositoryRoot, "go build ./...", hugeOutput))
	if !outcome.Recorded {
		t.Fatalf("outcome = %+v", outcome)
	}
	event := fixture.onlyQueuedEvent()
	requireDetailWithinLimit(t, &event)
	if storeBytes := fixture.storeBytes(); strings.Contains(storeBytes, passwordSecretValue) || len(storeBytes) > 64*1024 {
		t.Errorf("the store holds the secret or far too much text (%d bytes)", len(storeBytes))
	}
}

func TestRecordOfAnEditEventStoresARepositoryRelativePathNotAnAbsoluteOne(t *testing.T) {
	testCases := []struct {
		name            string
		toolName        string
		hookFilePath    func(fixture *recorderFixture, repositoryRoot string) (workingDirectory, filePath string)
		expectedPath    string
		expectedSummary string
	}{
		{"edit of a file in the repository", "Edit", func(_ *recorderFixture, repositoryRoot string) (string, string) {
			return repositoryRoot, filepath.Join(repositoryRoot, "internal", "config.go")
		}, "internal/config.go", "edit internal/config.go"},
		{"edit recorded from a subdirectory", "Edit", func(_ *recorderFixture, repositoryRoot string) (string, string) {
			return filepath.Join(repositoryRoot, "internal"), filepath.Join(repositoryRoot, "internal", "config.go")
		}, "internal/config.go", "edit internal/config.go"},
		{"write of a new file in the repository", "Write", func(_ *recorderFixture, repositoryRoot string) (string, string) {
			return repositoryRoot, filepath.Join(repositoryRoot, "docs", "new", "notes.md")
		}, "docs/new/notes.md", "edit docs/new/notes.md"},
		{"read of a file in the repository", "Read", func(_ *recorderFixture, repositoryRoot string) (string, string) {
			return repositoryRoot, filepath.Join(repositoryRoot, "internal", "config.go")
		}, "internal/config.go", "read internal/config.go"},
		{"edit reached through a symbolic link to the repository", "Edit", func(fixture *recorderFixture, repositoryRoot string) (string, string) {
			// Agents report the path as the user typed it, for example
			// /var/… on macOS or a linked workspace folder.
			linkedRoot := filepath.Join(fixture.homeDirectory, "linked-workspace")
			if err := os.Symlink(repositoryRoot, linkedRoot); err != nil {
				fixture.t.Fatal(err)
			}
			return linkedRoot, filepath.Join(linkedRoot, "internal", "config.go")
		}, "internal/config.go", "edit internal/config.go"},
		{"write of a new file reached through a symbolic link", "Write", func(fixture *recorderFixture, repositoryRoot string) (string, string) {
			linkedRoot := filepath.Join(fixture.homeDirectory, "linked-workspace")
			if err := os.Symlink(repositoryRoot, linkedRoot); err != nil {
				fixture.t.Fatal(err)
			}
			return linkedRoot, filepath.Join(linkedRoot, "internal", "brand", "new.go")
		}, "internal/brand/new.go", "edit internal/brand/new.go"},
		{"edit of a file elsewhere under the home directory", "Edit", func(fixture *recorderFixture, repositoryRoot string) (string, string) {
			return repositoryRoot, filepath.Join(fixture.homeDirectory, "notes", "private", "diary.txt")
		}, "~/…/diary.txt", "edit ~/…/diary.txt"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newRecorderFixture(t)
			repositoryRoot := fixture.createRepository("example-app", "")
			workingDirectory, filePath := testCase.hookFilePath(fixture, repositoryRoot)
			payload := encodePayload(t, workingDirectory, "PostToolUse", map[string]any{"tool_name": testCase.toolName,
				"tool_input":    map[string]any{"file_path": filePath, "old_string": "a", "new_string": "b\nc", "content": "x\n"},
				"tool_response": map[string]any{"filePath": filePath}})

			outcome := fixture.record(agentKindClaudeCode, payload)
			if !outcome.Recorded {
				t.Fatalf("outcome = %+v", outcome)
			}
			event := fixture.onlyQueuedEvent()
			if storedPath, _ := event.Detail["file_path"].(string); storedPath != testCase.expectedPath {
				t.Errorf("detail file_path = %q, want %q", storedPath, testCase.expectedPath)
			}
			if event.Summary != testCase.expectedSummary {
				t.Errorf("summary = %q, want %q", event.Summary, testCase.expectedSummary)
			}
			encodedEvent := encodeEvent(t, &event)
			for _, absolutePath := range []string{fixture.homeDirectory, repositoryRoot, filepath.Dir(filePath)} {
				if strings.Contains(encodedEvent, absolutePath) {
					t.Errorf("the encoded event contains the absolute path %q:\n%s", absolutePath, encodedEvent)
				}
			}
		})
	}
}

func TestRecordSkipsWithAReasonAndQueuesNothing(t *testing.T) {
	type skipSetup struct {
		agentKind string
		payload   []byte
	}
	testCases := []struct {
		name           string
		expectedReason string
		setup          func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup
	}{
		{"environment PGENGRAM_CAPTURE=off", SkipCaptureDisabled, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			fixture.environment[capture.DisableCaptureEnvironmentName] = "off"
			return skipSetup{agentKindClaudeCode, shellPayload(t, repositoryRoot, "go test ./...")}
		}},
		{"environment PGENGRAM_CAPTURE=off wins over a malformed payload", SkipCaptureDisabled, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			fixture.environment[capture.DisableCaptureEnvironmentName] = "off"
			return skipSetup{agentKindClaudeCode, []byte("{not json")}
		}},
		{"capture paused", SkipPaused, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			if err := fixture.store.SaveSettings(&agentstore.Settings{Paused: true}); err != nil {
				t.Fatal(err)
			}
			return skipSetup{agentKindClaudeCode, shellPayload(t, repositoryRoot, "go test ./...")}
		}},
		{"agent not installed", SkipNotInstalled, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			// codex is a supported agent, but only claude-code is installed.
			return skipSetup{"codex", shellPayload(t, repositoryRoot, "go test ./...")}
		}},
		{"repository is the excluded prefix itself", SkipExcluded, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			if err := fixture.store.SaveSettings(&agentstore.Settings{ExcludedPathPrefixes: []string{repositoryRoot}}); err != nil {
				t.Fatal(err)
			}
			return skipSetup{agentKindClaudeCode, shellPayload(t, repositoryRoot, "go test ./...")}
		}},
		{"folder under an excluded prefix", SkipExcluded, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			if err := fixture.store.SaveSettings(&agentstore.Settings{ExcludedPathPrefixes: []string{filepath.Dir(repositoryRoot)}}); err != nil {
				t.Fatal(err)
			}
			return skipSetup{agentKindClaudeCode, shellPayload(t, filepath.Join(repositoryRoot, "internal"), "go test ./...")}
		}},
		{"folder that is not a repository under an excluded prefix", SkipExcluded, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			plainFolder := filepath.Join(fixture.homeDirectory, "private", "notes")
			if err := os.MkdirAll(plainFolder, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := fixture.store.SaveSettings(&agentstore.Settings{ExcludedPathPrefixes: []string{filepath.Dir(plainFolder)}}); err != nil {
				t.Fatal(err)
			}
			return skipSetup{agentKindClaudeCode, shellPayload(t, plainFolder, "ls")}
		}},
		{"repository remote host excluded", SkipExcluded, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			runGit(t, repositoryRoot, "remote", "add", "origin", "git@code.corp.example.invalid:org/example-app.git")
			if err := fixture.store.SaveSettings(&agentstore.Settings{ExcludedRemoteHosts: []string{"corp.example.invalid"}}); err != nil {
				t.Fatal(err)
			}
			return skipSetup{agentKindClaudeCode, shellPayload(t, filepath.Join(repositoryRoot, "internal"), "go test ./...")}
		}},
		{"linked worktree of a repository whose remote host is excluded", SkipExcluded, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			runGit(t, repositoryRoot, "remote", "add", "origin", "https://git.example.invalid/org/example-app.git")
			worktreeRoot := filepath.Join(fixture.homeDirectory, "projects", "example-app-feature")
			runGit(t, repositoryRoot, "worktree", "add", "--quiet", "-b", "feature", worktreeRoot)
			if err := fixture.store.SaveSettings(&agentstore.Settings{ExcludedRemoteHosts: []string{"git.example.invalid"}}); err != nil {
				t.Fatal(err)
			}
			return skipSetup{agentKindClaudeCode, shellPayload(t, worktreeRoot, "go test ./...")}
		}},
		{".pgengram-ignore file at the repository root", SkipIgnoreFile, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			if err := os.WriteFile(filepath.Join(repositoryRoot, capture.IgnoreFileName), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			return skipSetup{agentKindClaudeCode, shellPayload(t, filepath.Join(repositoryRoot, "internal"), "go test ./...")}
		}},
		{"shell command pgengram", SkipOwnCommand, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			return skipSetup{agentKindClaudeCode, shellPayload(t, repositoryRoot, "pgengram record --agent claude-code")}
		}},
		{"shell command pgengram with no arguments", SkipOwnCommand, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			return skipSetup{agentKindClaudeCode, shellPayload(t, repositoryRoot, "pgengram")}
		}},
		{"shell command with an absolute path to pgengram", SkipOwnCommand, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			return skipSetup{agentKindClaudeCode, shellPayload(t, repositoryRoot, "/abs/path/pgengram record --agent claude-code")}
		}},
		{"shell command pgengram after an environment assignment", SkipOwnCommand, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			return skipSetup{agentKindClaudeCode, shellPayload(t, repositoryRoot, "FOO=1 pgengram flush")}
		}},
		{"shell command pgengram after two environment assignments and spaces", SkipOwnCommand, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			return skipSetup{agentKindClaudeCode, shellPayload(t, repositoryRoot, "  FOO=1 BAR=/x/y ./bin/pgengram flush --background")}
		}},
		{"failed shell command pgengram", SkipOwnCommand, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			return skipSetup{agentKindClaudeCode, failedShellPayload(t, repositoryRoot, "pgengram doctor", "Exit code 1\nnot connected")}
		}},
		{"pgengram MCP tool", SkipOwnCommand, func(t *testing.T, fixture *recorderFixture, repositoryRoot string) skipSetup {
			return skipSetup{agentKindClaudeCode, encodePayload(t, repositoryRoot, "PostToolUse", map[string]any{
				"tool_name": "mcp__pgengram__search_memory", "tool_input": map[string]any{"query": "retry limit"},
				"tool_response": []map[string]any{{"type": "text", "text": "nothing found"}}})}
		}},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newRecorderFixture(t)
			repositoryRoot := fixture.createRepository("example-app", "")
			setup := testCase.setup(t, fixture, repositoryRoot)
			outcome, err := fixture.recorder.Record(context.Background(), setup.agentKind, setup.payload)
			if err != nil {
				t.Fatalf("Record returned an error instead of skipping: %v", err)
			}
			if outcome.SkipReason != testCase.expectedReason {
				t.Errorf("skip reason = %q, want %q", outcome.SkipReason, testCase.expectedReason)
			}
			if outcome.Recorded || outcome.ShouldSend || outcome.ClientSequence != 0 {
				t.Errorf("outcome = %+v, want nothing recorded and no send", outcome)
			}
			fixture.requireNothingQueued()
		})
	}
}

func TestRecordStillRecordsCommandsThatOnlyMentionPgengram(t *testing.T) {
	commandLines := []string{
		"grep pgengram file",
		"cat pgengram.md",
		"grep -rn pgengram .",
		"ls /usr/local/bin/pgengram",
		"go test ./internal/pgengram/...",
		"cd pgengram && go build ./...",
		"PGENGRAM_CAPTURE=on go test ./...",
		"vim docs/pgengram",
	}
	fixture := newRecorderFixture(t)
	repositoryRoot := fixture.createRepository("example-app", "")
	for _, commandLine := range commandLines {
		outcome := fixture.record(agentKindClaudeCode, shellPayload(t, repositoryRoot, commandLine))
		if !outcome.Recorded || outcome.SkipReason != "" {
			t.Errorf("command %q: outcome = %+v, want it recorded", commandLine, outcome)
		}
	}
	// A tool of another MCP server, and a prompt that talks about pgengram.
	for _, payload := range [][]byte{
		fixturePayload(t, "mcp_tool.json", repositoryRoot),
		encodePayload(t, repositoryRoot, "UserPromptSubmit", map[string]any{"prompt": "pgengram record is slow, please look at it"}),
	} {
		if outcome := fixture.record(agentKindClaudeCode, payload); !outcome.Recorded {
			t.Errorf("outcome = %+v, want it recorded", outcome)
		}
	}
	events := fixture.queuedEvents()
	if len(events) != len(commandLines)+2 {
		t.Fatalf("%d events queued, want %d", len(events), len(commandLines)+2)
	}
	for index, commandLine := range commandLines {
		if events[index].Summary != commandLine {
			t.Errorf("event %d summary = %q, want %q", index, events[index].Summary, commandLine)
		}
	}
}

func TestRecordGivesConsecutiveEventsOfOneSessionClientSequencesOneTwoThree(t *testing.T) {
	fixture := newRecorderFixture(t)
	repositoryRoot := fixture.createRepository("example-app", "")
	payloads := [][]byte{
		fixturePayload(t, "session_start.json", repositoryRoot),
		fixturePayload(t, "prompt.json", repositoryRoot),
		fixturePayload(t, "shell_success.json", repositoryRoot),
	}
	for index, payload := range payloads {
		outcome := fixture.record(agentKindClaudeCode, payload)
		if outcome.ClientSequence != int64(index+1) {
			t.Errorf("event %d got client sequence %d, want %d", index, outcome.ClientSequence, index+1)
		}
	}
	// Another session starts again at 1.
	otherSessionOutcome := fixture.record(agentKindClaudeCode, encodePayload(t, repositoryRoot, "SessionStart", map[string]any{"session_id": "claude-session-0002"}))
	if otherSessionOutcome.ClientSequence != 1 {
		t.Errorf("the first event of another session got sequence %d, want 1", otherSessionOutcome.ClientSequence)
	}

	var sequencesOfFirstSession []int64
	var kindsOfFirstSession []string
	for _, event := range fixture.queuedEvents() {
		if event.AgentSessionID == testSessionID {
			sequencesOfFirstSession = append(sequencesOfFirstSession, event.ClientSequence)
			kindsOfFirstSession = append(kindsOfFirstSession, event.EventKind)
		}
	}
	if fmt.Sprint(sequencesOfFirstSession) != "[1 2 3]" {
		t.Errorf("queued sequences = %v, want [1 2 3]", sequencesOfFirstSession)
	}
	if fmt.Sprint(kindsOfFirstSession) != fmt.Sprint([]string{capture.KindSessionStarted, capture.KindPrompt, capture.KindToolSucceeded}) {
		t.Errorf("queued kinds = %v", kindsOfFirstSession)
	}
}

func TestRecordAsksToSendForSessionStartTurnEndAndSessionEndAndForAToolEventOnlyWhenNoAttemptWasMarkedInTheLastFiveSeconds(t *testing.T) {
	fixture := newRecorderFixture(t)
	repositoryRoot := fixture.createRepository("example-app", "")
	recordShouldSend := func(fixtureName string) bool {
		t.Helper()
		outcome := fixture.record(agentKindClaudeCode, fixturePayload(t, fixtureName, repositoryRoot))
		if !outcome.Recorded {
			t.Fatalf("%s: outcome = %+v", fixtureName, outcome)
		}
		return outcome.ShouldSend
	}
	markSendAttempt := func(at time.Time) {
		t.Helper()
		if err := fixture.queue().MarkSendAttempt(at); err != nil {
			t.Fatalf("MarkSendAttempt: %v", err)
		}
	}

	// No send attempt was ever marked.
	if !recordShouldSend("shell_success.json") {
		t.Errorf("a tool event with no send attempt ever marked did not ask to send")
	}

	// An attempt was marked just now.
	markSendAttempt(fixture.now)
	for _, fixtureName := range []string{"shell_success.json", "file_edit.json", "prompt.json", "shell_failure.json"} {
		if recordShouldSend(fixtureName) {
			t.Errorf("%s asked to send although an attempt was marked just now", fixtureName)
		}
	}
	for _, fixtureName := range []string{"session_start.json", "turn_end.json", "session_end.json"} {
		if !recordShouldSend(fixtureName) {
			t.Errorf("%s did not ask to send", fixtureName)
		}
	}

	// 4.9 seconds after the attempt: still too soon. From 5 seconds: send.
	markSendAttempt(fixture.now.Add(-4900 * time.Millisecond))
	if recordShouldSend("shell_success.json") {
		t.Errorf("a tool event asked to send 4.9 s after the last attempt")
	}
	markSendAttempt(fixture.now.Add(-5 * time.Second))
	if !recordShouldSend("shell_success.json") {
		t.Errorf("a tool event did not ask to send 5 s after the last attempt")
	}
	markSendAttempt(fixture.now.Add(-time.Hour))
	if !recordShouldSend("shell_success.json") {
		t.Errorf("a tool event did not ask to send an hour after the last attempt")
	}
}

func TestRecordOfAnUnknownAgentKindReturnsAnErrorAndQueuesNothing(t *testing.T) {
	fixture := newRecorderFixture(t)
	repositoryRoot := fixture.createRepository("example-app", "")
	payload := shellPayload(t, repositoryRoot, "go test ./...")

	t.Run("a kind no adapter supports", func(t *testing.T) {
		outcome, err := fixture.recorder.Record(context.Background(), "not-a-real-agent", payload)
		if err == nil {
			t.Errorf("Record of an unknown agent kind = %+v, want an error", outcome)
		}
		if outcome.Recorded {
			t.Errorf("an event of an unknown agent kind was recorded")
		}
	})
	t.Run("a kind no adapter supports that has a profile", func(t *testing.T) {
		fixture.installAgent("not-a-real-agent")
		outcome, err := fixture.recorder.Record(context.Background(), "not-a-real-agent", payload)
		if err == nil {
			t.Errorf("Record of an unknown agent kind = %+v, want an error", outcome)
		}
	})
	t.Run("a kind that is not a valid name", func(t *testing.T) {
		for _, invalidAgentKind := range []string{"../x", "Claude-Code", ""} {
			if outcome, err := fixture.recorder.Record(context.Background(), invalidAgentKind, payload); err == nil {
				t.Errorf("Record of agent kind %q = %+v, want an error", invalidAgentKind, outcome)
			}
		}
	})
	fixture.requireNothingQueued()
}

func TestRecordOfMalformedJSONReturnsAnErrorAndQueuesNothing(t *testing.T) {
	fixture := newRecorderFixture(t)
	repositoryRoot := fixture.createRepository("example-app", "")
	malformedPayloads := map[string][]byte{
		"truncated object":      []byte(`{"session_id":"claude-session-0001","cwd":"` + repositoryRoot + `","hook_event_name":"PostToolUse"`),
		"not json at all":       []byte("this is not json"),
		"empty payload":         nil,
		"a JSON array":          []byte(`[1,2,3]`),
		"no session identifier": encodePayload(t, repositoryRoot, "SessionStart", map[string]any{"session_id": ""}),
	}
	for name, payload := range malformedPayloads {
		t.Run(name, func(t *testing.T) {
			outcome, err := fixture.recorder.Record(context.Background(), agentKindClaudeCode, payload)
			if err == nil {
				t.Errorf("Record = %+v, want an error", outcome)
			}
			if outcome.Recorded || outcome.ShouldSend {
				t.Errorf("outcome = %+v, want nothing recorded", outcome)
			}
		})
	}
	fixture.requireNothingQueued()
}

func TestRecordUsesTheProcessWorkingDirectoryWhenThePayloadNamesNone(t *testing.T) {
	fixture := newRecorderFixture(t)
	repositoryRoot := fixture.createRepository("example-app", "")
	fixture.recorder.WorkingDirectory = func() (string, error) { return repositoryRoot, nil }
	outcome := fixture.record(agentKindClaudeCode, encodePayload(t, "", "UserPromptSubmit", map[string]any{"prompt": "hello"}))
	if !outcome.Recorded {
		t.Fatalf("outcome = %+v", outcome)
	}
	if event := fixture.onlyQueuedEvent(); !strings.HasPrefix(event.ProjectKey, "gitlocal:") || event.ProjectTitle != "example-app" {
		t.Errorf("project = %q %q, want the repository of the process working directory", event.ProjectKey, event.ProjectTitle)
	}
}

func TestRecordOfAFolderThatIsNotARepositoryUsesADirectoryProjectKey(t *testing.T) {
	fixture := newRecorderFixture(t)
	plainFolder := filepath.Join(fixture.homeDirectory, "scratch")
	if err := os.Mkdir(plainFolder, 0o755); err != nil {
		t.Fatal(err)
	}
	outcome := fixture.record(agentKindClaudeCode, shellPayload(t, plainFolder, "ls"))
	if !outcome.Recorded {
		t.Fatalf("outcome = %+v", outcome)
	}
	event := fixture.onlyQueuedEvent()
	if !strings.HasPrefix(event.ProjectKey, "dir:") {
		t.Errorf("project key = %q, want prefix dir:", event.ProjectKey)
	}
	if strings.Contains(encodeEvent(t, &event), fixture.homeDirectory) {
		t.Errorf("the encoded event contains the absolute home path")
	}
}

func TestRecordKeepsTheEndOfALongClosingMessage(t *testing.T) {
	fixture := newRecorderFixture(t)
	repositoryRoot := fixture.createRepository("example-app", "")
	message := "The first words. " + wordFiller(9000) + " Shall I release it?"
	fixture.record(agentKindClaudeCode, encodePayload(t, repositoryRoot, "Stop", map[string]any{"last_assistant_message": message}))
	event := fixture.onlyQueuedEvent()
	detailMessage, _ := event.Detail["last_message"].(string)
	for name, stored := range map[string]string{"summary": event.Summary, "detail": detailMessage} {
		if !strings.HasPrefix(stored, "The first words.") || !strings.HasSuffix(stored, "Shall I release it?") {
			t.Errorf("%s lost its start or end: %q ... %q", name, stored[:min(len(stored), 40)], stored[max(0, len(stored)-40):])
		}
	}
	if utf8.RuneCountInString(event.Summary) > capture.MaximumSummaryCharacters || utf8.RuneCountInString(detailMessage) > capture.MaximumLastMessageCharacters {
		t.Errorf("over the limit: %d and %d characters", utf8.RuneCountInString(event.Summary), utf8.RuneCountInString(detailMessage))
	}
}

func TestRecordNotesUncommittedAndUnpushedWorkWhenATurnEnds(t *testing.T) {
	fixture := newRecorderFixture(t)
	repositoryRoot := fixture.createRepository("example-app", "")
	if err := os.WriteFile(filepath.Join(repositoryRoot, "new-file.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.record(agentKindClaudeCode, encodePayload(t, repositoryRoot, "Stop", map[string]any{"last_assistant_message": "Done."}))
	event := fixture.onlyQueuedEvent()
	if count, _ := event.Detail["uncommitted_files"].(float64); count != 1 {
		t.Errorf("uncommitted_files = %v, want 1", event.Detail["uncommitted_files"])
	}
	if _, isPresent := event.Detail["unpushed_commits"]; isPresent {
		t.Errorf("a branch without an upstream has no unpushed count: %v", event.Detail)
	}
}
