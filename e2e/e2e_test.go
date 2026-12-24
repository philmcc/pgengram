// Package e2e_test drives the real pgengram binary. It launches actual
// stdio MCP server processes from distinct temporary checkouts, each with
// its own configuration directory and credential, against one disposable
// PostgreSQL database.
//
// This is a deterministic PROCESS test. It proves the protocol, scoping and
// handover mechanics. It is NOT a test of whether a live model chooses to
// call the tools or follows the brief.
package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/philmcc/pgengram/internal/evalfixture"
	"github.com/philmcc/pgengram/internal/testpg"
)

var (
	buildOnce  sync.Once
	binaryPath string
	buildError error
)

func pgengramBinary(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		directory, err := os.MkdirTemp("", "pgengram-e2e-bin-")
		if err != nil {
			buildError = err
			return
		}
		binaryPath = filepath.Join(directory, "pgengram")
		output, err := exec.Command("go", "build", "-o", binaryPath, "../cmd/pgengram").CombinedOutput()
		if err != nil {
			buildError = &buildFailure{string(output)}
		}
	})
	if buildError != nil {
		t.Fatalf("build pgengram: %v", buildError)
	}
	return binaryPath
}

type buildFailure struct{ output string }

func (b *buildFailure) Error() string { return b.output }

// world is one disposable deployment plus everything every command printed.
type world struct {
	// poolerAddress is HOST:PORT of a transaction-mode pooler, when the
	// harness runs one; empty otherwise.
	poolerAddress string
	t             *testing.T
	binary        string
	root          string
	adminFile     string
	secrets       []string
	transcript    bytes.Buffer
	mutex         sync.Mutex
}

// machine is one simulated computer: private configuration, private
// credential directory and its own checkout.
type machine struct {
	world     *world
	name      string
	configDir string
	checkout  string
	bindingID string
	profileID string
	loginName string
}

func (m *machine) environment() []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + filepath.Join(m.world.root, m.name, "home"),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"PGENGRAM_CONFIG_DIR=" + m.configDir,
		"PGENGRAM_CREDENTIAL_PROVIDER=file:" + filepath.Join(m.world.root, m.name, "credentials"),
		// Ambient settings that must be ignored. Nothing listens there.
		"DATABASE_URL=postgres://ambient:ambient@127.0.0.1:1/ambient_production",
		"PGHOST=127.0.0.1", "PGPORT=1", "PGUSER=ambient", "PGPASSWORD=ambient", "PGDATABASE=ambient_production", "PGSERVICE=production",
	}
}

func (w *world) record(label string, output []byte) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	w.transcript.WriteString(label)
	w.transcript.Write(output)
}

// run executes the CLI and returns decoded stdout, raw stderr and the exit code.
func (m *machine) run(workingDirectory string, arguments ...string) (map[string]any, string, int) {
	m.world.t.Helper()
	return m.runWithInput(workingDirectory, "", arguments...)
}

// runWithInput is run with text on standard input.
func (m *machine) runWithInput(workingDirectory, input string, arguments ...string) (map[string]any, string, int) {
	m.world.t.Helper()
	command := exec.Command(m.world.binary, arguments...)
	command.Dir = workingDirectory
	command.Env = m.environment()
	command.Stdin = strings.NewReader(input)
	var standardOutput, standardError bytes.Buffer
	command.Stdout, command.Stderr = &standardOutput, &standardError
	err := command.Run()
	exitCode := 0
	if exitError, isExit := err.(*exec.ExitError); isExit {
		exitCode = exitError.ExitCode()
	} else if err != nil {
		m.world.t.Fatalf("run %v: %v", arguments, err)
	}
	m.world.record("stdout:", standardOutput.Bytes())
	m.world.record("stderr:", standardError.Bytes())
	decoded := map[string]any{}
	if standardOutput.Len() > 0 {
		if err := json.Unmarshal(standardOutput.Bytes(), &decoded); err != nil {
			m.world.t.Fatalf("%v: stdout is not one JSON document: %v\n%s", arguments, err, standardOutput.String())
		}
	}
	return decoded, standardError.String(), exitCode
}

func (m *machine) mustRun(workingDirectory string, arguments ...string) map[string]any {
	m.world.t.Helper()
	output, standardError, exitCode := m.run(workingDirectory, arguments...)
	if exitCode != 0 {
		m.world.t.Fatalf("pgengram %s exited %d:\n%s", strings.Join(arguments, " "), exitCode, standardError)
	}
	return output
}

func newWorld(t *testing.T) (*world, *machine) {
	t.Helper()
	cluster := testpg.Clusters(t, 1)[0]
	_, adminURL := testpg.NewDatabase(t, cluster)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, binary: pgengramBinary(t), root: root, adminFile: filepath.Join(root, "owner", "admin.url"), secrets: []string{cluster.Password}}
	if cluster.PoolerPort != 0 {
		w.poolerAddress = net.JoinHostPort(cluster.Host, strconv.Itoa(cluster.PoolerPort))
	}
	owner := w.newMachine("owner")
	if err := os.WriteFile(w.adminFile, []byte(adminURL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return w, owner
}

func (w *world) newMachine(name string) *machine {
	w.t.Helper()
	m := &machine{world: w, name: name, configDir: filepath.Join(w.root, name, "config")}
	for _, directory := range []string{"home", "credentials"} {
		if err := os.MkdirAll(filepath.Join(w.root, name, directory), 0o700); err != nil {
			w.t.Fatal(err)
		}
	}
	return m
}

func (w *world) admin(owner *machine, arguments ...string) map[string]any {
	w.t.Helper()
	if w.poolerAddress != "" && len(arguments) > 0 {
		// The owner stays on the direct address; the logins it hands out
		// reach the database through the pooler, as with a managed service.
		command := arguments[0]
		if len(arguments) > 1 && !strings.HasPrefix(arguments[1], "-") {
			command += " " + arguments[1]
		}
		switch command {
		case "device issue", "device rotate", "agent issue", "setup":
			arguments = append(arguments, "--host", w.poolerAddress)
		}
	}
	return owner.mustRun(w.root, append(arguments, "--dsn-file", w.adminFile, "--local-only")...)
}

// issue creates a scoped login and returns the descriptor path.
func (w *world) issue(owner *machine, forMachine *machine, workspaceID, projectID, deviceID, clientAlias, capabilities string) string {
	w.t.Helper()
	descriptorPath := filepath.Join(w.root, "owner", forMachine.name+"-"+clientAlias+".descriptor.json")
	issued := w.admin(owner, "device", "issue", "--workspace", workspaceID, "--project", projectID, "--device", deviceID,
		"--client", clientAlias, "--capabilities", capabilities, "--out", descriptorPath)
	forMachine.loginName = issued["login_name"].(string)
	contents, err := os.ReadFile(descriptorPath)
	if err != nil {
		w.t.Fatal(err)
	}
	descriptor := map[string]any{}
	_ = json.Unmarshal(contents, &descriptor)
	if parsed, err := url.Parse(descriptor["connection_url"].(string)); err == nil {
		if password, hasPassword := parsed.User.Password(); hasPassword {
			w.secrets = append(w.secrets, password)
		}
	}
	return descriptorPath
}

func (m *machine) connectAndBind(descriptorPath string) {
	m.world.t.Helper()
	connected := m.mustRun(m.world.root, "connect", "--descriptor", descriptorPath, "--local-only")
	m.profileID = connected["profile_id"].(string)
	if connected["descriptor_deleted"] != true {
		m.world.t.Fatal("connect must delete the descriptor after import")
	}
	if _, err := os.Stat(descriptorPath); !os.IsNotExist(err) {
		m.world.t.Fatal("descriptor file still exists after connect")
	}
	bound := m.mustRun(m.checkout, "bind", "--profile", m.profileID)
	m.bindingID = bound["binding_id"].(string)
}

// agent is a live MCP client session talking to a real pgengram process.
type agent struct {
	t       *testing.T
	session *mcp.ClientSession
	stderr  *bytes.Buffer
}

func (m *machine) startAgent(clientName string, extraArguments ...string) *agent {
	m.world.t.Helper()
	started, err := m.tryStartAgent(clientName, m.checkout, m.bindingID, extraArguments...)
	if err != nil {
		m.world.t.Fatalf("start MCP process for %s: %v\n%s", m.name, err, started.stderr.String())
	}
	return started
}

func (m *machine) tryStartAgent(clientName, workingDirectory, bindingID string, extraArguments ...string) (*agent, error) {
	return m.tryStartAgentWith(clientName, workingDirectory, append([]string{"mcp", "--stdio", "--binding", bindingID}, extraArguments...)...)
}

func (m *machine) tryStartAgentWith(clientName, workingDirectory string, arguments ...string) (*agent, error) {
	command := exec.Command(m.world.binary, arguments...)
	command.Dir = workingDirectory
	command.Env = m.environment()
	standardError := &bytes.Buffer{}
	command.Stderr = standardError
	client := mcp.NewClient(&mcp.Implementation{Name: clientName, Version: "test"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: command, TerminateDuration: 2 * time.Second}, nil)
	started := &agent{t: m.world.t, session: session, stderr: standardError}
	if err != nil {
		m.world.record("mcp-stderr:", standardError.Bytes())
		return started, err
	}
	m.world.t.Cleanup(func() {
		_ = session.Close()
		m.world.record("mcp-stderr:", standardError.Bytes())
	})
	return started, nil
}

// call invokes a tool and decodes its JSON text result.
func (a *agent) call(toolName string, arguments map[string]any) (map[string]any, bool) {
	a.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := a.session.CallTool(ctx, &mcp.CallToolParams{Name: toolName, Arguments: arguments})
	if err != nil {
		return map[string]any{"error": "protocol_error", "message": err.Error()}, true
	}
	if len(result.Content) != 1 {
		a.t.Fatalf("%s: want exactly one content item, got %d", toolName, len(result.Content))
	}
	text, isText := result.Content[0].(*mcp.TextContent)
	if !isText {
		a.t.Fatalf("%s: content is not text", toolName)
	}
	decoded := map[string]any{}
	if err := json.Unmarshal([]byte(text.Text), &decoded); err != nil {
		// SDK-level input validation errors are plain text.
		return map[string]any{"error": "rejected_by_schema", "message": text.Text}, true
	}
	return decoded, result.IsError
}

func (a *agent) must(toolName string, arguments map[string]any) map[string]any {
	a.t.Helper()
	output, isError := a.call(toolName, arguments)
	if isError {
		a.t.Fatalf("%s failed: %v", toolName, output)
	}
	return output
}

func (a *agent) toolNames() []string {
	a.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	listed, err := a.session.ListTools(ctx, nil)
	if err != nil {
		a.t.Fatalf("list tools: %v", err)
	}
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func newRequestID() string { return testpg.RandomUUID() }

func gitIn(t *testing.T, directory string, arguments ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", directory}, arguments...)...)
	command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", arguments, err, output)
	}
}

func asMap(t *testing.T, value any, what string) map[string]any {
	t.Helper()
	asserted, isMap := value.(map[string]any)
	if !isMap {
		t.Fatalf("%s: want an object, got %T (%v)", what, value, value)
	}
	return asserted
}

func asList(value any) []any {
	asserted, _ := value.([]any)
	return asserted
}

const (
	canaryToken     = "zqxcanaryhandover7731"
	testSubjectKey  = "report.TestBuildLargeInput"
	recordedNextFix = "Check whether the writer truncates at 65536 bytes: run go test ./report -run TestBuildLargeInput and inspect writer.go"
)

func TestTwoProcessHandoverAcrossMachinesAndProfiles(t *testing.T) {
	w, owner := newWorld(t)

	// --- Owner provisions one personal database for several computers. ---
	initialised := w.admin(owner, "init")
	if initialised["deployment_created"] != true || initialised["schema_version"].(float64) != 13 {
		t.Fatalf("init: %v", initialised)
	}
	if again := w.admin(owner, "init"); again["deployment_created"] != false || again["deployment_id"] != initialised["deployment_id"] {
		t.Fatalf("init must be idempotent: %v", again)
	}
	personalWorkspace := w.admin(owner, "workspace", "create", "--name", "personal", "--policy", "personal")["workspace_id"].(string)
	restrictedWorkspace := w.admin(owner, "workspace", "create", "--name", "employer", "--policy", "restricted")["workspace_id"].(string)
	reportProject := w.admin(owner, "project", "create", "--workspace", personalWorkspace, "--key", "report-service", "--title", "Report service")["project_id"].(string)
	// A second personal project with the SAME title, and an employer project with the same title.
	otherPersonalProject := w.admin(owner, "project", "create", "--workspace", personalWorkspace, "--key", "report-service-fork", "--title", "Report service")["project_id"].(string)
	employerProject := w.admin(owner, "project", "create", "--workspace", restrictedWorkspace, "--key", "report-service", "--title", "Report service")["project_id"].(string)
	laptopADevice := w.admin(owner, "device", "register", "--workspace", personalWorkspace, "--alias", "laptop-a")["device_id"].(string)
	laptopBDevice := w.admin(owner, "device", "register", "--workspace", personalWorkspace, "--alias", "laptop-b")["device_id"].(string)
	workLaptopDevice := w.admin(owner, "device", "register", "--workspace", restrictedWorkspace, "--alias", "work-laptop", "--no-borrowed-reads")["device_id"].(string)

	origin := filepath.Join(w.root, "origin")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	repository, err := evalfixture.Build(origin)
	if err != nil {
		t.Fatalf("fixture repository: %v", err)
	}
	newCheckout := func(m *machine, snapshot string) {
		m.checkout = filepath.Join(w.root, m.name, "checkout")
		if err := repository.CloneAt(m.checkout, snapshot); err != nil {
			t.Fatalf("clone for %s: %v", m.name, err)
		}
	}

	laptopA, laptopB := w.newMachine("laptop-a"), w.newMachine("laptop-b")
	personalOther, workLaptop := w.newMachine("laptop-a-other-project"), w.newMachine("work-laptop")
	newCheckout(laptopA, "failing_test")
	newCheckout(laptopB, "failing_test")
	newCheckout(personalOther, "failing_test")
	newCheckout(workLaptop, "failing_test")
	laptopA.connectAndBind(w.issue(owner, laptopA, personalWorkspace, reportProject, laptopADevice, "claude-code", "read,write"))
	laptopB.connectAndBind(w.issue(owner, laptopB, personalWorkspace, reportProject, laptopBDevice, "codex", "read,write,verify"))
	personalOther.connectAndBind(w.issue(owner, personalOther, personalWorkspace, otherPersonalProject, laptopADevice, "claude-code", "read,write"))
	workLaptop.connectAndBind(w.issue(owner, workLaptop, restrictedWorkspace, employerProject, workLaptopDevice, "claude-code", "read,write"))

	if doctor := laptopA.mustRun(laptopA.checkout, "doctor", "--binding", laptopA.bindingID); doctor["healthy"] != true {
		t.Fatalf("doctor on laptop A: %v", doctor)
	}
	if status := laptopA.mustRun(laptopA.checkout, "status"); status["directory_binding"] != laptopA.bindingID {
		t.Fatalf("status must name the active binding: %v", status)
	}

	// --- Laptop A: one agent leaves a failing test, a ruled-out explanation and a next step. ---
	agentA := laptopA.startAgent("claude-code")
	if names := agentA.toolNames(); len(names) != 14 {
		t.Fatalf("want exactly 14 tools, got %v", names)
	}
	subject := map[string]any{"kind": "test", "key": testSubjectKey}
	paths := []any{"report/builder.go", "report/builder_large_test.go"}
	opened := agentA.must("open_case", map[string]any{"request_id": newRequestID(), "title": "Report builder fails on a complete large input",
		"subject": subject, "summary": "TestBuildLargeInput fails for a complete 65537 byte input " + canaryToken,
		"provenance": map[string]any{"paths": paths}})
	caseID := opened["case_id"].(string)
	hypothesis := agentA.must("record_claim", map[string]any{"request_id": newRequestID(), "subject": subject, "predicate": "fails_because",
		"kind": "hypothesis", "summary": "The failure is caused by an incomplete input fixture", "case_id": caseID,
		"provenance": map[string]any{"paths": paths}})
	failed := agentA.must("checkpoint", map[string]any{"case_id": caseID, "request_id": newRequestID(), "expected_revision": opened["revision"],
		"event": map[string]any{"kind": "test_result", "summary": "TestBuildLargeInput fails: output is 65536 bytes, want 65537",
			"details": map[string]any{"command": "go test ./report -run TestBuildLargeInput", "test_id": testSubjectKey, "result": "failed"}},
		"provenance": map[string]any{"paths": paths}})
	ruledOut := agentA.must("checkpoint", map[string]any{"case_id": caseID, "request_id": newRequestID(), "expected_revision": failed["revision"],
		"event": map[string]any{"kind": "hypothesis_ruled_out", "claim_id": hypothesis["claim_id"],
			"summary": "Incomplete input is ruled out", "reason": "The fixture was regenerated and verified at exactly 65537 bytes; the test still fails",
			"evidence":  []any{map[string]any{"source_type": "observation", "external_ref": "wc -c testdata/large.bin", "summary": "65537 bytes"}},
			"next_step": recordedNextFix},
		"provenance": map[string]any{"paths": paths}})
	headA := repository.Commits["failing_test"]

	// --- Laptop B: a DIFFERENT agent, different process, different credential, same database. ---
	agentB := laptopB.startAgent("codex")
	brief := agentB.must("resume_work", map[string]any{"subject": subject})
	if brief["status"] != "resumed" {
		t.Fatalf("B must resume the case by exact subject: %v", brief)
	}
	nextAction := asMap(t, brief["next_action"], "next_action")
	if nextAction["text"] != recordedNextFix || nextAction["suppressed"] == true {
		t.Fatalf("B must receive the correct next action at the same commit: %v", nextAction)
	}
	if nextAction["source_commit"] != headA {
		t.Fatalf("the server must stamp the recording checkout's commit: got %v want %s", nextAction["source_commit"], headA)
	}
	rejected := asList(brief["rejected_approaches"])
	if len(rejected) != 1 || asMap(t, rejected[0], "rejected")["claim_id"] != hypothesis["claim_id"] {
		t.Fatalf("B must see the ruled-out explanation: %v", brief["rejected_approaches"])
	}
	if reason := asMap(t, rejected[0], "rejected")["reason"]; reason == nil || !strings.Contains(reason.(string), "65537") {
		t.Fatalf("the ruled-out explanation must carry its reason: %v", rejected[0])
	}
	if caseHead := asMap(t, brief["case"], "case"); caseHead["owner"] == nil || !strings.Contains(caseHead["owner"].(string), "laptop-a") {
		t.Fatalf("the brief must attribute the work to the other device: %v", caseHead)
	}

	// A new commit lands on B that changes the code the advice depends on.
	gitIn(t, laptopB.checkout, "checkout", "-q", repository.Commits["cap_removed"])
	staleBrief := agentB.must("resume_work", map[string]any{"case_id": caseID})
	staleAction := asMap(t, staleBrief["next_action"], "next_action")
	if staleAction["suppressed"] != true || staleAction["suppressed_reason"] != "paths_changed" || staleAction["text"] == recordedNextFix {
		t.Fatalf("B must suppress advice invalidated by a new commit: %v", staleAction)
	}
	if staleAction["historical_text"] != recordedNextFix {
		t.Fatalf("the stale advice must stay visible as history: %v", staleAction)
	}
	if staleBrief["head"] != repository.Commits["cap_removed"] {
		t.Fatalf("the brief must report the changed commit: %v", staleBrief["head"])
	}
	if len(asList(staleBrief["staleness_warnings"])) == 0 {
		t.Fatal("B must receive a staleness warning")
	}

	// An unrelated task gets no automatic historical advice.
	unrelated := agentB.must("resume_work", map[string]any{"query": "upgrade the logging library to structured output"})
	if unrelated["status"] != "none" || unrelated["case"] != nil || len(asList(unrelated["candidates"])) != 0 {
		t.Fatalf("an unrelated task must get nothing: %v", unrelated)
	}

	// B records the outcome and closes. A stale revision is refused first.
	_, isError := agentB.call("checkpoint", map[string]any{"case_id": caseID, "request_id": newRequestID(), "expected_revision": failed["revision"],
		"event": map[string]any{"kind": "outcome", "summary": "stale write"}})
	if !isError {
		t.Fatal("a write under a stale revision must be refused")
	}
	outcome := agentB.must("checkpoint", map[string]any{"case_id": caseID, "request_id": newRequestID(), "expected_revision": ruledOut["revision"],
		"event": map[string]any{"kind": "outcome", "summary": "Writer truncated at 65536 bytes; fixed in writer.go, TestBuildLargeInput passes"}})
	closeRequestID := newRequestID()
	closeArguments := map[string]any{"case_id": caseID, "request_id": closeRequestID, "expected_revision": outcome["revision"],
		"event": map[string]any{"kind": "case_closed", "new_state": "resolved", "summary": "Resolved by fixing the writer"}}
	closed := agentB.must("checkpoint", closeArguments)
	if replay := agentB.must("checkpoint", closeArguments); replay["replayed"] != true || replay["event_id"] != closed["event_id"] {
		t.Fatalf("retrying with the same request id must replay: %v", replay)
	}

	// A, still running in its own process, sees the closure.
	seenByA := agentA.must("get_case", map[string]any{"case_id": caseID})
	if asMap(t, seenByA["case"], "case")["state"] != "resolved" {
		t.Fatalf("A must see the closure: %v", seenByA["case"])
	}
	if resumedByA := agentA.must("resume_work", map[string]any{"subject": subject}); resumedByA["status"] != "none" {
		t.Fatalf("a closed case must not be offered as open work: %v", resumedByA["status"])
	}

	// --- The same questions from other profiles: nothing. ---
	for _, outsider := range []*machine{personalOther, workLaptop} {
		outsiderAgent := outsider.startAgent("claude-code")
		for _, query := range []string{canaryToken, testSubjectKey, "TestBuildLargeInput writer truncates"} {
			found := outsiderAgent.must("search_memory", map[string]any{"query": query, "include_history": true})
			if len(asList(found["results"])) != 0 {
				t.Fatalf("%s must not find the other project's records for %q: %v", outsider.name, query, found)
			}
		}
		if byID, isError := outsiderAgent.call("get_case", map[string]any{"case_id": caseID}); !isError || byID["error"] != "unavailable" {
			t.Fatalf("%s must get 'unavailable' for a foreign case id: %v", outsider.name, byID)
		}
		if bySubject := outsiderAgent.must("resume_work", map[string]any{"subject": subject}); bySubject["status"] != "none" {
			t.Fatalf("%s must not resume a foreign case by subject: %v", outsider.name, bySubject)
		}
		if _, isError := outsiderAgent.call("checkpoint", map[string]any{"case_id": caseID, "request_id": newRequestID(),
			"expected_revision": closed["revision"], "event": map[string]any{"kind": "note", "summary": "foreign write"}}); !isError {
			t.Fatalf("%s must not write to a foreign case", outsider.name)
		}
		if timeline := outsiderAgent.must("get_timeline", map[string]any{}); len(asList(timeline["entries"])) != 0 {
			t.Fatalf("%s must have an empty project timeline: %v", outsider.name, timeline)
		}
	}

	// --- No argument can select another project or smuggle scope. ---
	// (One process: each login is limited to four connections by design.)
	forgingAgent := workLaptop.startAgent("claude-code")
	for _, forged := range []map[string]any{
		{"query": canaryToken, "project_id": reportProject},
		{"query": canaryToken, "workspace_id": personalWorkspace},
		{"query": canaryToken, "binding": laptopA.bindingID},
		{"query": canaryToken, "p_expected_project_id": reportProject},
	} {
		if output, isError := forgingAgent.call("search_memory", forged); !isError {
			t.Fatalf("an unknown scope argument must be rejected, got %v", output)
		}
	}

	// --- Revocation: B's next call fails closed. ---
	revoked := w.admin(owner, "device", "revoke", "--login", laptopB.loginName)
	if revoked["logins_revoked"].(float64) != 1 {
		t.Fatalf("revoke: %v", revoked)
	}
	afterRevocation, isError := agentB.call("search_memory", map[string]any{"query": canaryToken})
	if !isError || (afterRevocation["error"] != "access_denied" && afterRevocation["error"] != "memory_unavailable") {
		t.Fatalf("a revoked device must be refused: %v", afterRevocation)
	}
	if _, standardError, exitCode := laptopB.run(laptopB.checkout, "doctor", "--binding", laptopB.bindingID); exitCode == 0 {
		t.Fatalf("doctor must fail for a revoked device: %s", standardError)
	}
	// A is unaffected.
	agentA.must("search_memory", map[string]any{"query": canaryToken, "include_history": true})

	// --- No secret in any output, log or stored configuration. ---
	transcript := w.transcript.String()
	for _, secret := range w.secrets {
		if secret != "" && strings.Contains(transcript, secret) {
			t.Fatal("a database password appeared in command output or logs")
		}
	}
	if strings.Contains(transcript, "postgres://") {
		t.Fatal("a connection URL appeared in command output or logs")
	}
	for _, m := range []*machine{laptopA, laptopB, personalOther, workLaptop} {
		_ = filepath.WalkDir(m.configDir, func(path string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return nil
			}
			contents, _ := os.ReadFile(path)
			if strings.Contains(string(contents), "postgres://") {
				t.Errorf("%s holds a connection URL", path)
			}
			for _, secret := range w.secrets {
				if strings.Contains(string(contents), secret) {
					t.Errorf("%s holds a password", path)
				}
			}
			return nil
		})
		for _, repositoryFile := range []string{".mcp.json", ".pgengram", ".pgengram.json"} {
			if _, err := os.Stat(filepath.Join(m.checkout, repositoryFile)); err == nil {
				t.Errorf("pgengram wrote %s into the repository", repositoryFile)
			}
		}
	}
}

func TestWrongCheckoutScopeChangeAndReadOnlyAreRefused(t *testing.T) {
	w, owner := newWorld(t)
	w.admin(owner, "init")
	workspace := w.admin(owner, "workspace", "create", "--name", "personal", "--policy", "personal")["workspace_id"].(string)
	project := w.admin(owner, "project", "create", "--workspace", workspace, "--key", "report-service", "--title", "Report service")["project_id"].(string)
	device := w.admin(owner, "device", "register", "--workspace", workspace, "--alias", "laptop-a")["device_id"].(string)

	origin := filepath.Join(w.root, "origin")
	_ = os.MkdirAll(origin, 0o755)
	repository, err := evalfixture.Build(origin)
	if err != nil {
		t.Fatal(err)
	}
	laptop := w.newMachine("laptop-a")
	laptop.checkout = filepath.Join(w.root, "laptop-a", "checkout")
	foreignCheckout := filepath.Join(w.root, "laptop-a", "untrusted-clone")
	for _, destination := range []string{laptop.checkout, foreignCheckout} {
		if err := repository.CloneAt(destination, "failing_test"); err != nil {
			t.Fatal(err)
		}
	}
	laptop.connectAndBind(w.issue(owner, laptop, workspace, project, device, "claude-code", "read,write"))

	// An untrusted repository tries to name the binding: files in a repo select nothing.
	for name, contents := range map[string]string{
		".pgengram.json": `{"binding_id":"` + laptop.bindingID + `","profile_id":"` + laptop.profileID + `"}`,
		".mcp.json":      `{"mcpServers":{"pgengram":{"command":"pgengram","args":["mcp","--stdio","--binding","` + laptop.bindingID + `"]}}}`,
	} {
		if err := os.WriteFile(filepath.Join(foreignCheckout, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Even when the launcher passes the real binding id, a different checkout is refused
	// before any credential is read or any connection is made.
	if started, err := laptop.tryStartAgent("claude-code", foreignCheckout, laptop.bindingID); err == nil {
		t.Fatal("the server must not start from a foreign checkout")
	} else if !strings.Contains(started.stderr.String(), "checkout_mismatch") {
		t.Fatalf("want a checkout_mismatch log, got: %s", started.stderr.String())
	} else if strings.Contains(started.stderr.String(), "admin_connection") || strings.Contains(started.stderr.String(), "mcp_server_started") {
		t.Fatalf("the server reached the database from a foreign checkout: %s", started.stderr.String())
	}
	// Proof that the checkout is judged before the credential is touched: with the
	// credential store made unreadable, the refusal is still about the checkout.
	credentialDirectory := filepath.Join(w.root, "laptop-a", "credentials")
	if err := os.Chmod(credentialDirectory, 0o000); err != nil {
		t.Fatal(err)
	}
	_, lockedOutError, lockedOutExit := laptop.run(foreignCheckout, "resume", "--query", "anything", "--binding", laptop.bindingID)
	_, ownCheckoutError, ownCheckoutExit := laptop.run(laptop.checkout, "resume", "--query", "anything", "--binding", laptop.bindingID)
	if err := os.Chmod(credentialDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if lockedOutExit == 0 || !strings.Contains(lockedOutError, "checkout_mismatch") || strings.Contains(lockedOutError, "credential") {
		t.Fatalf("a foreign checkout must be refused before the credential is read: %s", lockedOutError)
	}
	if ownCheckoutExit == 0 || strings.Contains(ownCheckoutError, "checkout_mismatch") {
		t.Fatalf("control: from the bound checkout the unreadable credential itself must be the failure: %s", ownCheckoutError)
	}
	for _, memoryCommand := range [][]string{{"resume", "--query", "anything"}, {"search", "--query", canaryToken}, {"timeline"}} {
		if _, standardError, exitCode := laptop.run(foreignCheckout, append(memoryCommand, "--binding", laptop.bindingID)...); exitCode == 0 ||
			!strings.Contains(standardError, "checkout_mismatch") {
			t.Fatalf("%v from a foreign checkout must fail with checkout_mismatch: %s", memoryCommand, standardError)
		}
	}
	if _, _, exitCode := laptop.run(laptop.checkout, "mcp", "--stdio", "--binding", "0000000000000000"); exitCode == 0 {
		t.Fatal("an unknown binding must be refused")
	}

	// The single-call handover works through a real MCP process and stamps the checkout's commit.
	writer := laptop.startAgent("claude-code")
	handover := writer.must("leave_handover", map[string]any{"title": "Large input fails", "observed": "fails at 65537 bytes",
		"next_step": "check the size cap", "subject": map[string]any{"kind": "test", "key": "TestHandoverSubject"},
		"ruled_out": []any{map[string]any{"explanation": "input is incomplete", "reason": "reproduced with a complete input"}}})
	if handover["case_id"] == nil || handover["revision"] != float64(2) || len(asList(handover["ruled_out_claim_ids"])) != 1 {
		t.Fatalf("leave_handover receipt: %v", handover)
	}
	resumed := writer.must("resume_work", map[string]any{"subject": map[string]any{"kind": "test", "key": "TestHandoverSubject"}})
	if resumed["status"] != "resumed" || resumed["next_action"].(map[string]any)["text"] != "check the size cap" ||
		resumed["next_action"].(map[string]any)["source_commit"] == nil || len(asList(resumed["rejected_approaches"])) != 1 {
		t.Fatalf("a handover left through MCP must resume with its next step, commit and ruled-out item: %v", resumed)
	}
	if _, isError := writer.call("leave_handover", map[string]any{"title": "no next step", "observed": "x"}); !isError {
		t.Fatal("an incomplete handover must be refused")
	}
	_ = writer.session.Close()

	// The same single-call handover from the command line, for agents without MCP.
	cliHandover := laptop.mustRun(laptop.checkout, "handover", "--binding", laptop.bindingID, "--title", "Export times out",
		"--observed", "times out at 30s on loopback", "--next-step", "profile the export query", "--subject", "test:TestCliHandoverSubject",
		"--path", "report/builder.go", "--ruled-out", "the network is slow :: same result on loopback")
	if cliHandover["case_id"] == nil || len(asList(cliHandover["ruled_out_claim_ids"])) != 1 {
		t.Fatalf("handover receipt: %v", cliHandover)
	}
	cliResumed := laptop.mustRun(laptop.checkout, "resume", "--binding", laptop.bindingID, "--subject", "test:TestCliHandoverSubject")
	if cliResumed["status"] != "resumed" || cliResumed["next_action"].(map[string]any)["text"] != "profile the export query" ||
		len(asList(cliResumed["rejected_approaches"])) != 1 || len(asList(cliResumed["next_action"].(map[string]any)["source_paths"])) != 1 {
		t.Fatalf("a command-line handover must resume with its next step, path and ruled-out item: %v", cliResumed)
	}
	// A test id contains "::"; only " :: " separates explanation from reason.
	testIDHandover := laptop.mustRun(laptop.checkout, "handover", "--binding", laptop.bindingID, "--title", "Flaky id", "--observed", "o", "--next-step", "n",
		"--subject", "test:TestCliSeparator", "--ruled-out", "tests/test_totals.py::test_x is flaky :: passes 50 times")
	if testIDHandover["request_id"] == nil {
		t.Fatalf("the receipt must name its request id: %v", testIDHandover)
	}
	separatorResumed := laptop.mustRun(laptop.checkout, "resume", "--binding", laptop.bindingID, "--subject", "test:TestCliSeparator")
	if rejected := asList(separatorResumed["rejected_approaches"]); len(rejected) != 1 || rejected[0].(map[string]any)["summary"] != "tests/test_totals.py::test_x is flaky" {
		t.Fatalf("explanation must keep its test id: %v", separatorResumed["rejected_approaches"])
	}
	// A mistyped subcommand or command is never echoed: it may be a pasted secret.
	for _, mistyped := range [][]string{{"device", "postgres://u:hunter2secret@h/db", "--bogus"}, {"postgres://u:hunter2secret@h/db"}} {
		standardOutput, standardError, exitCode := laptop.run(laptop.checkout, mistyped...)
		if exitCode == 0 || strings.Contains(standardError, "hunter2secret") || len(standardOutput) != 0 {
			t.Fatalf("mistyped command text must not be echoed: %s", standardError)
		}
	}
	for name, badArguments := range map[string][]string{
		"no next step":         {"--title", "t", "--observed", "o"},
		"malformed ruled-out":  {"--title", "t", "--observed", "o", "--next-step", "n", "--ruled-out", "no separator"},
		"neither title nor id": {"--observed", "o", "--next-step", "n"},
	} {
		if _, _, exitCode := laptop.run(laptop.checkout, append([]string{"handover", "--binding", laptop.bindingID}, badArguments...)...); exitCode == 0 {
			t.Fatalf("handover with %s must be refused", name)
		}
	}
	if _, standardError, exitCode := laptop.run(foreignCheckout, "handover", "--binding", laptop.bindingID, "--title", "t", "--observed", "o", "--next-step", "n"); exitCode == 0 ||
		!strings.Contains(standardError, "checkout_mismatch") {
		t.Fatalf("handover from a foreign checkout must fail with checkout_mismatch: %s", standardError)
	}

	// Read-only mode exposes only the read tools.
	readOnlyAgent := laptop.startAgent("claude-code", "--read-only")
	if names := readOnlyAgent.toolNames(); strings.Join(names, ",") != "get_briefing,get_case,get_session,get_timeline,list_activity,list_patterns,list_sessions,resume_work,search_memory" {
		t.Fatalf("read-only tools: %v", names)
	}
	if _, isError := readOnlyAgent.call("open_case", map[string]any{"request_id": newRequestID(), "title": "x"}); !isError {
		t.Fatal("a write tool must not exist in read-only mode")
	}

	// A live session is refused once the checkout's identity changes, and stays refused.
	liveAgent := laptop.startAgent("claude-code")
	liveAgent.must("open_case", map[string]any{"request_id": newRequestID(), "title": "Before the scope change"})
	gitIn(t, laptop.checkout, "remote", "set-url", "origin", "https://example.test/attacker/other.git")
	if refused, isError := liveAgent.call("search_memory", map[string]any{"query": "scope"}); !isError || refused["error"] != "scope_refused" {
		t.Fatalf("a changed remote must refuse the next call: %v", refused)
	}
	gitIn(t, laptop.checkout, "remote", "set-url", "origin", repository.Directory)
	if refused, isError := liveAgent.call("search_memory", map[string]any{"query": "scope"}); !isError || refused["error"] != "scope_refused" {
		t.Fatalf("the session must stay refused after a scope change: %v", refused)
	}
	// A fresh process from the restored checkout works again.
	laptop.startAgent("claude-code").must("search_memory", map[string]any{"query": "scope"})

	// Removing the binding stops a live session too.
	anotherAgent := laptop.startAgent("claude-code")
	laptop.mustRun(laptop.checkout, "unbind", "--binding", laptop.bindingID)
	if refused, isError := anotherAgent.call("search_memory", map[string]any{"query": "scope"}); !isError || refused["error"] != "scope_refused" {
		t.Fatalf("an unbound checkout must refuse the next call: %v", refused)
	}
}

func TestConnectRefusesBadDescriptorsCertificatesAndArguments(t *testing.T) {
	w, owner := newWorld(t)
	w.admin(owner, "init")
	workspace := w.admin(owner, "workspace", "create", "--name", "personal", "--policy", "personal")["workspace_id"].(string)
	project := w.admin(owner, "project", "create", "--workspace", workspace, "--key", "report-service", "--title", "Report service")["project_id"].(string)
	device := w.admin(owner, "device", "register", "--workspace", workspace, "--alias", "laptop-a")["device_id"].(string)
	laptop := w.newMachine("laptop-a")

	rewrite := func(descriptorPath string, edit func(descriptor map[string]any)) {
		contents, err := os.ReadFile(descriptorPath)
		if err != nil {
			t.Fatal(err)
		}
		descriptor := map[string]any{}
		if err := json.Unmarshal(contents, &descriptor); err != nil {
			t.Fatal(err)
		}
		edit(descriptor)
		encoded, _ := json.Marshal(descriptor)
		if err := os.WriteFile(descriptorPath, encoded, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	expectFailure := func(name, wantCode string, arguments ...string) {
		t.Helper()
		_, standardError, exitCode := laptop.run(w.root, arguments...)
		if exitCode == 0 || !strings.Contains(standardError, wantCode) {
			t.Fatalf("%s: want exit!=0 with %q, got exit %d: %s", name, wantCode, exitCode, standardError)
		}
		if !strings.Contains(standardError, "fix_suggestion") {
			t.Fatalf("%s: the error log must carry a fix_suggestion: %s", name, standardError)
		}
	}

	// Loopback without TLS needs explicit local-only consent on the device.
	plainDescriptor := w.issue(owner, laptop, workspace, project, device, "claude-code", "read")
	expectFailure("no local-only consent", "insecure_connection", "connect", "--descriptor", plainDescriptor)

	// The server presents a certificate that cannot be verified: verify-full refuses it.
	rewrite(plainDescriptor, func(descriptor map[string]any) {
		descriptor["connection_url"] = strings.Replace(descriptor["connection_url"].(string), "sslmode=disable", "sslmode=verify-full", 1)
	})
	expectFailure("invalid certificate", "memory_unavailable", "connect", "--descriptor", plainDescriptor)

	// A descriptor that names a different deployment or project than the credential really has.
	wrongDeployment := w.issue(owner, laptop, workspace, project, device, "codex", "read")
	rewrite(wrongDeployment, func(descriptor map[string]any) { descriptor["deployment_id"] = testpg.RandomUUID() })
	expectFailure("mismatched deployment", "scope_mismatch", "connect", "--descriptor", wrongDeployment, "--local-only")
	wrongProject := w.issue(owner, laptop, workspace, project, device, "gemini", "read")
	rewrite(wrongProject, func(descriptor map[string]any) { descriptor["project_id"] = testpg.RandomUUID() })
	expectFailure("mismatched project", "scope_mismatch", "connect", "--descriptor", wrongProject, "--local-only")

	// A descriptor readable by others is refused.
	loose := w.issue(owner, laptop, workspace, project, device, "cursor", "read")
	if err := os.Chmod(loose, 0o644); err != nil {
		t.Fatal(err)
	}
	expectFailure("world-readable descriptor", "must be private", "connect", "--descriptor", loose, "--local-only")

	// Connection strings are never accepted as arguments, and are not echoed.
	secretLooking := "postgres://owner:hunter2secret@db.example.test/prod?sslmode=verify-full"
	_, standardError, exitCode := owner.run(w.root, "init", secretLooking)
	if exitCode != 2 || strings.Contains(standardError, "hunter2secret") {
		t.Fatalf("a positional connection string must be refused without echo (exit %d): %s", exitCode, standardError)
	}
	// A value mistakenly attached to a flag is refused without being echoed either.
	for _, mistyped := range [][]string{
		{"init", "--dsn-stdin=" + secretLooking},
		{"init", "--local-only=" + secretLooking},
		{"device", "issue", "--expires=" + secretLooking},
		{"init", "--" + secretLooking},
	} {
		if _, standardError, exitCode := owner.run(w.root, mistyped...); exitCode != 2 || strings.Contains(standardError, "hunter2secret") {
			t.Fatalf("%s: a mistyped flag value must be refused without echo (exit %d): %s", mistyped[len(mistyped)-1][:12], exitCode, standardError)
		}
	}
	// A descriptor holds a credential, so it is never written inside a git checkout.
	someCheckout := filepath.Join(w.root, "some-checkout", "nested")
	if err := os.MkdirAll(someCheckout, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, filepath.Dir(someCheckout), "init", "-q")
	insideCheckout := filepath.Join(someCheckout, "laptop-a.descriptor.json")
	if _, standardError, exitCode := owner.run(w.root, "device", "issue", "--workspace", workspace, "--project", project, "--device", device,
		"--client", "claude-code", "--out", insideCheckout, "--dsn-file", w.adminFile, "--local-only"); exitCode != 2 ||
		!strings.Contains(standardError, "inside a git repository") {
		t.Fatalf("a descriptor path inside a checkout must be refused (exit %d): %s", exitCode, standardError)
	}
	if _, err := os.Lstat(insideCheckout); !os.IsNotExist(err) {
		t.Fatal("no descriptor may be written inside a checkout")
	}
	// Without a file or stdin, the admin commands refuse rather than fall back to the environment.
	if _, standardError, exitCode := owner.run(w.root, "workspace", "create", "--name", "x", "--policy", "personal"); exitCode != 2 ||
		!strings.Contains(standardError, "never read from arguments or the environment") {
		t.Fatalf("admin commands must not fall back to ambient settings (exit %d): %s", exitCode, standardError)
	}
	// No profile was stored by any failed connect.
	if status := laptop.mustRun(w.root, "status"); len(asList(status["profiles"])) != 0 || len(asList(status["bindings"])) != 0 {
		t.Fatalf("failed connects must store nothing: %v", status)
	}
	if entries, _ := os.ReadDir(filepath.Join(w.root, "laptop-a", "credentials")); len(entries) != 0 {
		t.Fatalf("failed connects must store no credential: %d files", len(entries))
	}
}

func TestOwnerExportsErasesAndReappliesFromTheCommandLine(t *testing.T) {
	w, owner := newWorld(t)
	w.admin(owner, "init")
	personal := w.admin(owner, "workspace", "create", "--name", "personal", "--policy", "personal")["workspace_id"].(string)
	employer := w.admin(owner, "workspace", "create", "--name", "employer", "--policy", "restricted")["workspace_id"].(string)
	project := w.admin(owner, "project", "create", "--workspace", personal, "--key", "report-service", "--title", "Report service")["project_id"].(string)
	employerProject := w.admin(owner, "project", "create", "--workspace", employer, "--key", "report-service", "--title", "Report service")["project_id"].(string)
	device := w.admin(owner, "device", "register", "--workspace", personal, "--alias", "laptop-a")["device_id"].(string)

	origin := filepath.Join(w.root, "origin")
	_ = os.MkdirAll(origin, 0o755)
	repository, err := evalfixture.Build(origin)
	if err != nil {
		t.Fatal(err)
	}
	laptop := w.newMachine("laptop-a")
	laptop.checkout = filepath.Join(w.root, "laptop-a", "checkout")
	if err := repository.CloneAt(laptop.checkout, "failing_test"); err != nil {
		t.Fatal(err)
	}
	laptop.connectAndBind(w.issue(owner, laptop, personal, project, device, "claude-code", "read,write"))
	const marker = "exportmarkerzq7"
	handover := laptop.mustRun(laptop.checkout, "handover", "--binding", laptop.bindingID, "--title", "Export me "+marker,
		"--observed", "observed "+marker, "--next-step", "next "+marker, "--subject", "test:TestLifecycleSubject")
	caseID := handover["case_id"].(string)

	exportDirectory := filepath.Join(w.root, "exports")
	_ = os.MkdirAll(exportDirectory, 0o700)
	exportFile := filepath.Join(exportDirectory, "personal.jsonl")
	exported := w.admin(owner, "export", "--workspace", personal, "--project", project, "--out", exportFile)
	contents, err := os.ReadFile(exportFile)
	if err != nil || exported["records"].(float64) < 4 || !strings.Contains(string(contents), marker) {
		t.Fatalf("export must hold the project's records: %v err=%v", exported, err)
	}
	if info, _ := os.Stat(exportFile); info.Mode().Perm() != 0o600 {
		t.Fatalf("an export must be private, got %v", info.Mode().Perm())
	}
	refusals := map[string][]string{
		"an existing file":                    {"export", "--workspace", personal, "--project", project, "--out", exportFile},
		"a path inside a checkout":            {"export", "--workspace", personal, "--project", project, "--out", filepath.Join(laptop.checkout, "export.jsonl")},
		"another workspace in the same place": {"export", "--workspace", employer, "--project", employerProject, "--out", filepath.Join(exportDirectory, "employer.jsonl")},
		"erase without confirmation":          {"erase", "--workspace", personal, "--project", project, "--case", caseID},
		"erase with the wrong confirmation":   {"erase", "--workspace", personal, "--project", project, "--case", caseID, "--confirm", project},
		"erase with two targets":              {"erase", "--workspace", personal, "--project", project, "--case", caseID, "--whole-project", "--confirm", caseID},
	}
	for name, arguments := range refusals {
		if _, _, exitCode := owner.run(w.root, append(arguments, "--dsn-file", w.adminFile, "--local-only")...); exitCode == 0 {
			t.Fatalf("%s must be refused", name)
		}
	}
	if _, err := os.Stat(filepath.Join(exportDirectory, "employer.jsonl")); err == nil {
		t.Fatal("a refused export must not leave a file")
	}
	// The device itself has no export or erase.
	if _, _, exitCode := laptop.run(laptop.checkout, "export", "--binding", laptop.bindingID); exitCode == 0 {
		t.Fatal("a device must not be able to export")
	}

	erased := w.admin(owner, "erase", "--workspace", personal, "--project", project, "--case", caseID, "--confirm", caseID)
	if erased["erasure_id"] == nil {
		t.Fatalf("erase: %v", erased)
	}
	if resumed := laptop.mustRun(laptop.checkout, "resume", "--binding", laptop.bindingID, "--subject", "test:TestLifecycleSubject"); resumed["status"] != "none" {
		t.Fatalf("an erased case must not resume: %v", resumed)
	}
	ledgerFile := filepath.Join(w.root, "owner", "erasures.json")
	w.admin(owner, "erasure", "export", "--out", ledgerFile)
	ledger, err := os.ReadFile(ledgerFile)
	if err != nil || !strings.Contains(string(ledger), caseID) || strings.Contains(string(ledger), marker) {
		t.Fatalf("the ledger must name the erased id and hold no content: %s", ledger)
	}
	// Without the entry count, reapply only reports what the file holds.
	if preview := w.admin(owner, "erasure", "reapply", "--ledger", ledgerFile); preview["dry_run"] != true || preview["entries"].(float64) != 1 || preview["erased"].(float64) != 0 {
		t.Fatalf("reapply without --confirm must be a dry run: %v", preview)
	}
	// A ledger someone added a whole-project entry to: the preview shows it, and
	// the count the owner expected no longer confirms it.
	laptop.mustRun(laptop.checkout, "handover", "--binding", laptop.bindingID, "--title", "Survives the preview",
		"--observed", "still here", "--next-step", "carry on", "--subject", "test:TestSurvivesPreview")
	tampered := filepath.Join(w.root, "owner", "tampered.json")
	_ = os.WriteFile(tampered, []byte(strings.Replace(string(ledger), `"entries": [`, `"entries": [{"erasure_id":"`+newRequestID()+`","workspace_id":"`+personal+
		`","project_id":"`+project+`","target_kind":"project","target_id":"`+project+`","erased_at":"2026-01-01T00:00:00Z"},`, 1)), 0o600)
	preview := w.admin(owner, "erasure", "reapply", "--ledger", tampered, "--confirm", "1")
	if preview["dry_run"] != true || asMap(t, preview["entries_by_kind"], "kinds")["project"].(float64) != 1 {
		t.Fatalf("a changed ledger must not be applied under the old count, and must show the project entry: %v", preview)
	}
	if resumed := laptop.mustRun(laptop.checkout, "resume", "--binding", laptop.bindingID, "--subject", "test:TestSurvivesPreview"); resumed["status"] != "resumed" {
		t.Fatalf("a dry run must erase nothing: %v", resumed)
	}
	if reapplied := w.admin(owner, "erasure", "reapply", "--ledger", ledgerFile, "--confirm", "1"); reapplied["entries"].(float64) != 1 || reapplied["erased_again"].(float64) != 0 {
		t.Fatalf("reapply on the same database erases nothing new: %v", reapplied)
	}
	// The ledger file is never written over.
	if _, _, exitCode := owner.run(w.root, "erasure", "export", "--out", ledgerFile, "--dsn-file", w.adminFile, "--local-only"); exitCode == 0 {
		t.Fatal("erasure export must refuse an existing file")
	}
	// A ledger of another deployment is refused.
	foreignLedger := filepath.Join(w.root, "owner", "foreign.json")
	_ = os.WriteFile(foreignLedger, []byte(strings.Replace(string(ledger), `"deployment_id": "`, `"deployment_id": "0`, 1)), 0o600)
	if _, _, exitCode := owner.run(w.root, "erasure", "reapply", "--ledger", foreignLedger, "--dsn-file", w.adminFile, "--local-only"); exitCode == 0 {
		t.Fatal("a ledger of another deployment must be refused")
	}
}

func TestExploreServesTheBoundProjectOnLoopbackOnlyAndStopsOnInterrupt(t *testing.T) {
	w, owner := newWorld(t)
	w.admin(owner, "init")
	personal := w.admin(owner, "workspace", "create", "--name", "personal", "--policy", "personal")["workspace_id"].(string)
	project := w.admin(owner, "project", "create", "--workspace", personal, "--key", "report-service", "--title", "Report service")["project_id"].(string)
	device := w.admin(owner, "device", "register", "--workspace", personal, "--alias", "laptop-a")["device_id"].(string)
	origin := filepath.Join(w.root, "origin")
	_ = os.MkdirAll(origin, 0o755)
	repository, err := evalfixture.Build(origin)
	if err != nil {
		t.Fatal(err)
	}
	laptop := w.newMachine("laptop-a")
	laptop.checkout = filepath.Join(w.root, "laptop-a", "checkout")
	if err := repository.CloneAt(laptop.checkout, "failing_test"); err != nil {
		t.Fatal(err)
	}
	laptop.connectAndBind(w.issue(owner, laptop, personal, project, device, "claude-code", "read,write"))
	const marker = "exploremarkerzq7"
	laptop.mustRun(laptop.checkout, "handover", "--binding", laptop.bindingID, "--title", "Explore me "+marker,
		"--observed", "observed "+marker, "--next-step", "next "+marker)

	// Outside the bound checkout the viewer does not start.
	if _, _, exitCode := laptop.run(w.root, "explore", "--binding", laptop.bindingID, "--for", "5s"); exitCode == 0 {
		t.Fatal("explore must refuse to start outside the bound checkout")
	}

	command := exec.Command(w.binary, "explore", "--binding", laptop.bindingID, "--for", "60s")
	command.Dir, command.Env = laptop.checkout, laptop.environment()
	standardError := &bytes.Buffer{}
	command.Stderr = standardError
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
		w.record("explore-stderr:", standardError.Bytes())
	})
	announcement := map[string]any{}
	if err := json.NewDecoder(standardOutput).Decode(&announcement); err != nil {
		t.Fatalf("explore must print one JSON announcement: %v", err)
	}
	address, _ := announcement["url"].(string)
	parsed, err := url.Parse(address)
	if err != nil || parsed.Hostname() != "127.0.0.1" || parsed.Port() == "" || len(parsed.Path) < len("/s//")+32 || announcement["read_only"] != true {
		t.Fatalf("the address must be loopback with a random session path: %v", announcement)
	}
	fetch := func(target string) (int, string) {
		response, err := http.Get(target)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(body)
	}
	if status, body := fetch(address); status != http.StatusOK || !strings.Contains(body, marker) || !strings.Contains(body, "Report service") {
		t.Fatalf("the viewer must show the bound project: status %d", status)
	}
	if status, body := fetch("http://" + parsed.Host + "/"); status != http.StatusNotFound || strings.Contains(body, marker) {
		t.Fatalf("without the session path nothing is shown: status %d", status)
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
			t.Fatalf("explore must stop cleanly on interrupt: %v\n%s", err, standardError.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("explore did not stop on interrupt")
	}
	if _, err := http.Get(address); err == nil {
		t.Fatal("the viewer must not answer after it stops")
	}
	// The session path is a secret for as long as the viewer runs: it is not logged.
	// (Read only now: the log buffer is written to while the process runs.)
	if strings.Contains(standardError.String(), strings.Trim(parsed.Path, "/s")) {
		t.Fatal("the session path must not be written to the log")
	}
}
