package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/admin"
	"github.com/philmcc/pgengram/internal/agentruntime"
	"github.com/philmcc/pgengram/internal/agentstore"
	"github.com/philmcc/pgengram/internal/binding"
	"github.com/philmcc/pgengram/internal/briefing"
	"github.com/philmcc/pgengram/internal/capture"
	"github.com/philmcc/pgengram/internal/capture/adapter"
	"github.com/philmcc/pgengram/internal/capture/projectkey"
	"github.com/philmcc/pgengram/internal/capture/recorder"
	"github.com/philmcc/pgengram/internal/capture/sender"
	"github.com/philmcc/pgengram/internal/coordinate"
	"github.com/philmcc/pgengram/internal/openfolder"
	"github.com/philmcc/pgengram/mcpserver"
)

// AgentDescriptor is the one-time hand-over of agent credentials from the
// owner to a computer: one login per coding agent. It contains secrets: keep
// it private and let `pgengram install` delete it.
type AgentDescriptor struct {
	DescriptorVersion int                    `json:"descriptor_version"`
	DeploymentID      string                 `json:"deployment_id"`
	WorkspaceID       string                 `json:"workspace_id"`
	DeviceID          string                 `json:"device_id"`
	Agents            []AgentDescriptorEntry `json:"agents"`
	ExpiresAt         *time.Time             `json:"expires_at,omitempty"`
}

// AgentDescriptorEntry is the credential of one agent.
type AgentDescriptorEntry struct {
	AgentKind     string `json:"agent_kind"`
	LoginName     string `json:"login_name"`
	ConnectionURL string `json:"connection_url"`
}

// agentDescriptorVersion distinguishes agent descriptors from per-project
// device descriptors (version 1).
const agentDescriptorVersion = 2

// briefBudget is how long the session-start briefing may take in all.
const briefBudget = 2 * time.Second

// briefNoteMargin is what is kept of that time to print the briefing.
const briefNoteMargin = 200 * time.Millisecond

// maximumHookPayloadBytes bounds what a hook may hand to `record`.
const maximumHookPayloadBytes = 8 * 1024 * 1024

func (c *invocation) openAgentStore() (*agentstore.Store, error) {
	directory, err := binding.DefaultDirectory()
	if err != nil {
		return nil, err
	}
	return agentstore.Open(directory)
}

// ---------------------------------------------------------------------------
// Owner commands
// ---------------------------------------------------------------------------

// knownCaptureAdminCommands lists the owner commands of automatic capture.
var knownCaptureAdminCommands = map[string]bool{
	"agent issue":             true,
	"agent revoke":            true,
	"project adopt":           true,
	"events prune":            true,
	"events retention":        true,
	"workspace cross-project": true,
}

func (c *invocation) runCaptureAdmin(name string, arguments []string) error {
	flags := c.flagSet(name)
	source := &secretSource{}
	source.register(flags)
	workspaceID := flags.String("workspace", "", "workspace id")
	deviceID := flags.String("device", "", "device id")
	projectID := flags.String("project", "", "project id")
	agentKinds := flags.String("agent", "", "comma-separated agent kinds, e.g. claude-code,codex")
	capabilities := flags.String("capabilities", "read,write", "comma-separated: read, write, verify")
	expires := flags.String("expires", "", "lifetime such as 720h")
	outputPath := flags.String("out", "", "descriptor file to create (0600)")
	hostOverride := flags.String("host", "", "HOST:PORT this computer uses to reach the database, if different")
	loginName := flags.String("login", "", "agent login name")
	checkoutPath := flags.String("path", "", "the project's checkout on this computer")
	retentionDays := flags.Int("days", 0, "days to keep recorded events (1 to 3650)")
	turnOn := flags.Bool("on", false, "agents may list and search every automatic project of this personal workspace")
	turnOff := flags.Bool("off", false, "agents see only the project they work in")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	switch name {
	case "workspace cross-project":
		if *workspaceID == "" || *turnOn == *turnOff {
			return usagef("workspace cross-project: --workspace and one of --on or --off are required")
		}
	case "agent issue":
		if *workspaceID == "" || *deviceID == "" || *agentKinds == "" || *outputPath == "" {
			return usagef("agent issue: --workspace, --device, --agent and --out are required")
		}
	case "agent revoke":
		if *loginName == "" {
			return usagef("agent revoke: --login is required")
		}
	case "project adopt":
		if *workspaceID == "" || *projectID == "" {
			return usagef("project adopt: --workspace and --project are required")
		}
	case "events prune":
		if *workspaceID == "" {
			return usagef("events prune: --workspace is required")
		}
	case "events retention":
		if *workspaceID == "" || *retentionDays < 1 {
			return usagef("events retention: --workspace and --days are required")
		}
	}
	expiresAt, err := parseExpiry(*expires)
	if err != nil {
		return err
	}
	var adoptKey string
	if name == "project adopt" {
		directory, err := workingDirectory(*checkoutPath)
		if err != nil {
			return err
		}
		keyDeviceID := *deviceID
		if keyDeviceID == "" {
			keyDeviceID = "unused"
		}
		resolved, err := projectkey.Resolve(c.ctx, directory, keyDeviceID)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(resolved.ExternalKey, projectkey.KeyPrefixGitRemote) && *deviceID == "" {
			return usagef("project adopt: this checkout has no remote, so its key depends on the computer; give --device")
		}
		adoptKey = resolved.ExternalKey
	}
	connection, adminURL, err := c.openAdmin(source)
	if err != nil {
		return err
	}
	defer connection.Close(c.ctx)
	administrator := admin.New(connection)
	c.Logger.Info("admin_command_started", "admin_command", name)
	switch name {
	case "agent issue":
		kinds := splitList(*agentKinds)
		for _, kind := range kinds {
			if _, known := adapter.For(kind); !known {
				return usagef("agent issue: unsupported agent kind; supported: %s", strings.Join(adapter.Kinds(), ", "))
			}
		}
		if _, err := os.Lstat(*outputPath); err == nil {
			return usagef("%s already exists; choose a new descriptor path", *outputPath)
		}
		if binding.InsideRepository(c.ctx, filepath.Dir(*outputPath)) {
			return usagef("the descriptor holds credentials and its path is inside a git repository; choose a path outside every checkout")
		}
		descriptor, err := issueAgentDescriptor(c.ctx, administrator, adminURL, *workspaceID, *deviceID, kinds, splitList(*capabilities), expiresAt, *hostOverride)
		if err != nil {
			return err
		}
		encoded, err := json.MarshalIndent(descriptor, "", "  ")
		if err == nil {
			err = os.WriteFile(*outputPath, append(encoded, '\n'), 0o600)
		}
		if err != nil {
			revokeDescriptorLogins(c.ctx, administrator, descriptor)
			return fmt.Errorf("could not write the descriptor; the new logins were revoked: %w", err)
		}
		logins := make([]string, 0, len(descriptor.Agents))
		for _, entry := range descriptor.Agents {
			logins = append(logins, entry.LoginName)
		}
		return c.emit(map[string]any{"login_names": logins, "descriptor_file": *outputPath, "expires_at": expiresAt,
			"next_step": "On the computer run: pgengram install --all --descriptor FILE"})
	case "agent revoke":
		result, err := administrator.RevokeAgentLogin(c.ctx, *loginName)
		if err != nil {
			return err
		}
		return c.emit(map[string]any{"logins_revoked": result.LoginsRevoked, "sessions_terminated": result.SessionsTerminated})
	case "project adopt":
		adopted, err := administrator.AdoptProject(c.ctx, *workspaceID, *projectID, adoptKey)
		if err != nil {
			return err
		}
		return c.emit(adopted)
	case "events prune":
		result, err := administrator.PruneSessionEvents(c.ctx, *workspaceID)
		if err != nil {
			return err
		}
		return c.emit(result)
	case "workspace cross-project":
		stored, err := administrator.SetCrossProjectReads(c.ctx, *workspaceID, *turnOn)
		if err != nil {
			return fmt.Errorf("not changed; the workspace must exist and be personal: %w", err)
		}
		return c.emit(map[string]any{"cross_project_reads": stored})
	default: // events retention
		stored, err := administrator.SetEventRetention(c.ctx, *workspaceID, *retentionDays)
		if err != nil {
			return err
		}
		return c.emit(map[string]any{"raw_event_retention_days": stored})
	}
}

// issueAgentDescriptor creates one login per agent kind. If any fails, the
// ones already made are revoked.
func issueAgentDescriptor(ctx context.Context, administrator *admin.Administrator, adminURL, workspaceID, deviceID string,
	agentKinds, capabilities []string, expiresAt *time.Time, hostOverride string) (*AgentDescriptor, error) {
	deploymentID, err := administrator.DeploymentID(ctx)
	if err != nil {
		return nil, fmt.Errorf("read deployment: %w", err)
	}
	descriptor := &AgentDescriptor{DescriptorVersion: agentDescriptorVersion, DeploymentID: deploymentID, WorkspaceID: workspaceID,
		DeviceID: deviceID, ExpiresAt: expiresAt}
	for _, agentKind := range agentKinds {
		issued, err := administrator.IssueAgentLogin(ctx, admin.IssueAgentLoginParams{WorkspaceID: workspaceID, DeviceID: deviceID,
			AgentKind: agentKind, Capabilities: capabilities, ExpiresAt: expiresAt})
		var connectionURL string
		if err == nil {
			warnIfPasswordSentInClearText(issued)
			connectionURL, err = runtimeURL(adminURL, issued.LoginName, issued.Password, hostOverride)
			if err != nil {
				_, _ = administrator.RevokeAgentLogin(ctx, issued.LoginName)
			}
		}
		if err != nil {
			revokeDescriptorLogins(ctx, administrator, descriptor)
			return nil, err
		}
		descriptor.Agents = append(descriptor.Agents, AgentDescriptorEntry{AgentKind: agentKind, LoginName: issued.LoginName, ConnectionURL: connectionURL})
	}
	return descriptor, nil
}

func revokeDescriptorLogins(ctx context.Context, administrator *admin.Administrator, descriptor *AgentDescriptor) {
	for _, entry := range descriptor.Agents {
		_, _ = administrator.RevokeAgentLogin(ctx, entry.LoginName)
	}
}

// ---------------------------------------------------------------------------
// Hook commands: record, flush, brief
// ---------------------------------------------------------------------------

// appendCaptureLog writes one line to the private capture log. Hook commands
// never write to the agent's terminal, so this is where their problems go.
func appendCaptureLog(store *agentstore.Store, eventName string, attributes map[string]any) {
	if store == nil {
		return
	}
	path := filepath.Join(store.Directory(), "capture", "capture.log")
	if info, err := os.Stat(path); err == nil && info.Size() > 1<<20 {
		_ = os.Rename(path, path+".1")
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer file.Close()
	record := map[string]any{"time": time.Now().UTC().Format(time.RFC3339), "level": "ERROR", "msg": eventName}
	for key, value := range attributes {
		record[key] = value
	}
	if encoded, err := json.Marshal(record); err == nil {
		_, _ = file.Write(append(encoded, '\n'))
	}
}

// runRecord is the hook command. It never prints to standard output, never
// fails the agent and opens no network connection.
func (c *invocation) runRecord(arguments []string) error {
	flags := c.flagSet("record")
	agentKind := flags.String("agent", "", "agent kind")
	_ = flags.String("managed-by", "", "marker used by `pgengram install`")
	if err := parse(flags, arguments); err != nil || *agentKind == "" {
		return nil
	}
	if hookOutputMustBeJSON(*agentKind) {
		// An empty object changes nothing.
		fmt.Fprintln(c.Stdout, "{}")
	}
	store, err := c.openAgentStore()
	if err != nil {
		return nil
	}
	payload, err := io.ReadAll(io.LimitReader(c.Stdin, maximumHookPayloadBytes+1))
	if err != nil || len(payload) == 0 || len(payload) > maximumHookPayloadBytes {
		appendCaptureLog(store, "hook_payload_unreadable", map[string]any{"agent_kind": *agentKind, "payload_bytes": len(payload),
			"fix_suggestion": "The agent sent no hook payload or one over 8 MiB; run `pgengram doctor` to check the hook entries."})
		return nil
	}
	// A hook must never hold the agent up, whatever git or the disk does.
	recordContext, cancelRecord := context.WithTimeout(c.ctx, recordHookBudget)
	defer cancelRecord()
	outcome, err := recorder.New(store).Record(recordContext, *agentKind, payload)
	if err != nil {
		appendCaptureLog(store, "event_record_failed", map[string]any{"agent_kind": *agentKind, "error": err.Error(),
			"fix_suggestion": "Run `pgengram doctor`; if the agent changed its hook format, update pgengram."})
		return nil
	}
	if outcome.ShouldSend {
		startDetached("", "flush", "--background")
	}
	return nil
}

// hookOutputMustBeJSON reports agents that read a hook's standard output as a
// JSON object. The others take plain text as context for the model.
func hookOutputMustBeJSON(agentKind string) bool {
	return agentKind == adapter.KindAntigravity || agentKind == adapter.KindGrok
}

// hookContextReply returns what a hook prints to add text to the
// conversation, in the form the agent reads; empty text changes nothing.
func hookContextReply(agentKind, text string) string {
	if !hookOutputMustBeJSON(agentKind) {
		return text
	}
	reply := map[string]any{}
	switch {
	case text == "":
	case agentKind == adapter.KindAntigravity: // https://antigravity.google/docs/hooks
		reply["injectSteps"] = []any{map[string]any{"systemMessage": map[string]any{"systemMessage": text}}}
	case agentKind == adapter.KindGrok:
		reply["additional_context"] = text
	}
	encoded, err := json.Marshal(reply)
	if err != nil {
		return "{}\n"
	}
	return string(encoded) + "\n"
}

// hookDenyEditReply returns what a hook prints before an edit: with a reason
// the edit is not made and the reason goes to the model, without one the
// agent carries on as usual.
func hookDenyEditReply(agentKind, reason string) string {
	var reply map[string]any
	switch {
	case agentKind == adapter.KindGrok && reason == "":
		// Grok Build blocks the tool on a reply without this field.
		reply = map[string]any{"permission": "allow"}
	case agentKind == adapter.KindGrok:
		reply = map[string]any{"permission": "deny", "agent_message": reason, "user_message": reason}
	case agentKind == adapter.KindAntigravity && reason == "":
		reply = map[string]any{}
	case agentKind == adapter.KindAntigravity:
		reply = map[string]any{"decision": "deny", "reason": reason}
	case reason == "":
		return ""
	default: // Claude Code and Codex
		reply = map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": reason}}
	}
	encoded, err := json.Marshal(reply)
	if err != nil {
		return ""
	}
	return string(encoded) + "\n"
}

// startDetached starts another pgengram command that outlives this process.
// Failure to start is ignored: the next hook tries again.
func startDetached(directory string, arguments ...string) {
	executablePath, err := os.Executable()
	if err != nil {
		return
	}
	command := exec.Command(executablePath, arguments...)
	command.Dir = directory
	command.Stdin, command.Stdout, command.Stderr = nil, nil, nil
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if command.Start() == nil {
		_ = command.Process.Release()
	}
}

func connectForSender(ctx context.Context, profile *agentstore.Profile) (sender.AgentSession, func(), error) {
	connection, err := agentruntime.OpenProfile(ctx, profile)
	if err != nil {
		return nil, nil, err
	}
	return sender.NewAgentSession(connection.Agent), connection.Close, nil
}

func (c *invocation) runFlush(arguments []string) error {
	flags := c.flagSet("flush")
	background := flags.Bool("background", false, "started by a hook: honour the back-off and print nothing")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	store, err := c.openAgentStore()
	if err != nil {
		return err
	}
	budget := 5 * time.Minute
	if *background {
		budget = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(c.ctx, budget)
	defer cancel()
	eventSender := &sender.Sender{Store: store, Connect: connectForSender, Now: time.Now, IgnoreBackOff: !*background}
	report, err := eventSender.Flush(ctx)
	// A send started by a hook may be running. The owner asked for the
	// queue to be sent, so wait for that one and then send what is left.
	for waited := 0; !*background && err == nil && report.AlreadyRunning && waited < 150 && ctx.Err() == nil; waited++ {
		time.Sleep(200 * time.Millisecond)
		report, err = eventSender.Flush(ctx)
	}
	if *background {
		if err != nil {
			appendCaptureLog(store, "event_send_failed", map[string]any{"error": err.Error(), "fix_suggestion": "Run `pgengram doctor`."})
		} else if report.ErrorCode != "" {
			appendCaptureLog(store, "event_send_failed", map[string]any{"error_code": report.ErrorCode,
				"fix_suggestion": "Run `pgengram doctor`; events stay queued and are sent when the database is reachable."})
		}
		return nil
	}
	if err != nil {
		return err
	}
	stats, _ := sender.QueueStats(store)
	if err := c.emit(map[string]any{"report": report, "events_waiting": stats.PendingEvents, "events_dropped_total": stats.DroppedEvents}); err != nil {
		return err
	}
	if report.ErrorCode != "" {
		return fmt.Errorf("events could not be sent (%s); they stay queued", report.ErrorCode)
	}
	return nil
}

// hookContext reads the session id and working directory from a hook payload
// on standard input, when there is one.
// recordHookBudget bounds one `pgengram record`; hookInputBudget bounds the
// wait for a hook payload on standard input.
const (
	recordHookBudget = 3 * time.Second
	hookInputBudget  = 500 * time.Millisecond
)

// hookContext reads which session a hook runs for, and where. A session of
// another agent that borrowed this hook is not for this agent.
func (c *invocation) hookContext(agentKind string) (agentSessionID, directory string, isForThisAgent bool) {
	if file, isFile := c.Stdin.(*os.File); isFile {
		if info, err := file.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			directory, _ = os.Getwd()
			return "", directory, true
		}
	}
	// An agent that leaves standard input open must not stall the briefing.
	payloadRead := make(chan []byte, 1)
	go func() {
		read, _ := io.ReadAll(io.LimitReader(c.Stdin, maximumHookPayloadBytes))
		payloadRead <- read
	}()
	var payload []byte
	select {
	case payload = <-payloadRead:
	case <-time.After(hookInputBudget):
	}
	if agentKind == adapter.KindClaudeCode && adapter.IsSentByGrok(payload, os.Getenv) {
		return "", "", false
	}
	if agentAdapter, known := adapter.For(agentKind); known && len(bytes.TrimSpace(payload)) > 0 {
		if raw, err := agentAdapter.Normalise(payload, time.Now()); err == nil {
			agentSessionID, directory = raw.AgentSessionID, raw.WorkingDirectory
		}
	}
	if directory == "" || !filepath.IsAbs(directory) {
		directory, _ = os.Getwd()
	}
	return agentSessionID, directory, true
}

// captureIsOff reports whether capture is switched off for this folder by
// the environment, a pause, an exclusion or an ignore file.
func captureIsOff(store *agentstore.Store, directory string) (bool, string) {
	if strings.EqualFold(os.Getenv(capture.DisableCaptureEnvironmentName), capture.DisableCaptureEnvironmentValue) {
		return true, recorder.SkipCaptureDisabled
	}
	settings, err := store.LoadSettings()
	if err != nil {
		return true, "settings_unreadable"
	}
	if settings.Paused {
		return true, recorder.SkipPaused
	}
	canonical := directory
	if resolved, err := filepath.EvalSymlinks(directory); err == nil {
		canonical = resolved
	}
	if settings.IsPathExcluded(canonical) {
		return true, recorder.SkipExcluded
	}
	return false, ""
}

// runBrief is the session-start hook. It prints the briefing or nothing: any
// failure or delay leaves the session to start normally.
func (c *invocation) runBrief(arguments []string) error {
	flags := c.flagSet("brief")
	agentKind := flags.String("agent", "", "agent kind")
	asJSON := flags.Bool("json", false, "print the briefing as JSON")
	_ = flags.String("managed-by", "", "marker used by `pgengram install`")
	if err := parse(flags, arguments); err != nil || *agentKind == "" {
		return nil
	}
	text := ""
	if !*asJSON {
		// Whatever happens, an agent that expects JSON gets some.
		defer func() { fmt.Fprint(c.Stdout, hookContextReply(*agentKind, text)) }()
	}
	store, err := c.openAgentStore()
	if err != nil {
		return nil
	}
	agentSessionID, directory, isForThisAgent := c.hookContext(*agentKind)
	if !isForThisAgent {
		return nil
	}
	if off, _ := captureIsOff(store, directory); off {
		return nil
	}
	if settings, err := store.LoadSettings(); err == nil && !settings.ExtractionDisabled && !*asJSON {
		startDetached(directory, "extract", "--background", "--agent", *agentKind)
	}
	ctx, cancel := context.WithTimeout(c.ctx, briefBudget)
	defer cancel()
	type outcome struct {
		briefing *pgengram.Briefing
		note     string
		err      error
	}
	results := make(chan outcome, 1)
	go func() {
		result, note, err := fetchBriefing(ctx, store, *agentKind, directory, agentSessionID, !*asJSON)
		results <- outcome{result, note, err}
	}()
	select {
	case <-ctx.Done():
		appendCaptureLog(store, "briefing_timed_out", map[string]any{"agent_kind": *agentKind,
			"fix_suggestion": "The database did not answer within 2 seconds; the session started without a briefing."})
		return nil
	case result := <-results:
		if result.err != nil {
			if !errors.Is(result.err, agentruntime.ErrIgnored) && !errors.Is(result.err, agentstore.ErrNotInstalled) {
				appendCaptureLog(store, "briefing_failed", map[string]any{"agent_kind": *agentKind, "error_code": sender.ErrorCode(result.err),
					"fix_suggestion": "Run `pgengram doctor`."})
			}
			return nil
		}
		if *asJSON {
			return c.emit(result.briefing)
		}
		text = briefing.Render(result.briefing)
		if text != "" && result.note != "" {
			text += "\n"
		}
		text += result.note
		return nil
	}
}

// fetchBriefing reads the briefing and, when wanted, a note on who else is
// working in the project. The note never costs the briefing: it is dropped
// when the time runs out.
func fetchBriefing(ctx context.Context, store *agentstore.Store, agentKind, directory, agentSessionID string, wantsNote bool) (*pgengram.Briefing, string, error) {
	connection, err := agentruntime.Open(ctx, store, agentKind)
	if err != nil {
		return nil, "", err
	}
	// Closing waits for a cancelled query to be cleaned up. The process ends
	// right after the briefing, so it must not wait for that.
	defer func() { go connection.Close() }()
	project, err := connection.EnrolWorkingDirectory(ctx, store, directory)
	if err != nil {
		return nil, "", err
	}
	if project.Resolved != nil {
		if settings, err := store.LoadSettings(); err == nil && settings.IsRepositoryExcluded(project.Resolved.RepositoryRoot) {
			return nil, "", agentruntime.ErrIgnored
		}
	}
	result, err := project.Client.GetBriefing(ctx, pgengram.GetBriefingInput{CurrentAgentSessionID: agentSessionID})
	if err != nil || !wantsNote || agentSessionID == "" || project.Resolved == nil {
		return result, "", err
	}
	noteContext := ctx
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline {
		var cancel context.CancelFunc
		noteContext, cancel = context.WithDeadline(ctx, deadline.Add(-briefNoteMargin))
		defer cancel()
	}
	board := coordinate.Open(store, project.Resolved.ExternalKey)
	if activity, err := project.Client.ListActivity(noteContext); err == nil {
		_ = board.SaveSnapshot(activity)
	}
	return result, board.Note(coordinate.Self{AgentKind: agentKind, SessionID: agentSessionID, Branch: project.Resolved.SourceBranch,
		DeviceAlias: connection.Profile.DeviceAlias, RepositoryRoot: project.Resolved.RepositoryRoot}), nil
}

// ---------------------------------------------------------------------------
// MCP in automatic mode
// ---------------------------------------------------------------------------

func (c *invocation) runAutomaticMCP(agentKind string, readOnly bool) error {
	if agentKind == "" {
		return usagef("mcp --auto: --agent is required")
	}
	store, err := c.openAgentStore()
	if err != nil {
		return err
	}
	directory, err := os.Getwd()
	if err != nil {
		return err
	}
	serve := func(server *mcp.Server) error {
		err := server.Run(c.ctx, &mcp.StdioTransport{})
		c.Logger.Info("mcp_server_stopped")
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) && !strings.Contains(err.Error(), "closed") {
			return err
		}
		return nil
	}
	disabled := func(reason string) error {
		// An agent that lists a broken server shows an error on every start,
		// so a folder that opted out gets a server with no tools instead.
		c.Logger.Info("mcp_server_started_without_tools", "reason", reason)
		return serve(mcp.NewServer(&mcp.Implementation{Name: "pgengram", Version: Version}, &mcp.ServerOptions{
			Instructions: "pgengram is switched off for this folder (" + reason + "). It records nothing here and has no tools.",
			Capabilities: &mcp.ServerCapabilities{}}))
	}
	if off, reason := captureIsOff(store, directory); off {
		return disabled(reason)
	}
	connection, err := agentruntime.Open(c.ctx, store, agentKind)
	if err != nil {
		return err
	}
	defer connection.Close()
	if startsOneServerForAllProjects(agentKind, directory) {
		isReadOnly := readOnly || !slices.Contains(connection.Identity.Capabilities, "write")
		c.Logger.Info("mcp_server_started", "agent_kind", agentKind, "read_only", isReadOnly, "host_class", connection.Target.HostClass,
			"automatic", true, "serves_all_projects", true)
		return serve(mcpserver.New(mcpserver.Options{ProjectForFolder: projectForFolder(store, connection, agentKind),
			ReadOnly: isReadOnly, Logger: c.Logger, Version: Version, Automatic: true}))
	}
	project, err := connection.EnrolWorkingDirectory(c.ctx, store, directory)
	if errors.Is(err, agentruntime.ErrIgnored) {
		return disabled(recorder.SkipIgnoreFile)
	}
	if err != nil {
		return err
	}
	if settings, err := store.LoadSettings(); err == nil && settings.IsRepositoryExcluded(project.Resolved.RepositoryRoot) {
		return disabled(recorder.SkipExcluded)
	}
	enrolledKey := project.Resolved.ExternalKey
	deviceID := connection.Profile.DeviceID
	guard := func(ctx context.Context) error {
		// The project was chosen by the checkout the server started in. If
		// that folder now is a different checkout, stop rather than write
		// one project's work into another.
		current, err := projectkey.Resolve(ctx, directory, deviceID)
		if err != nil || current.ExternalKey != enrolledKey {
			return fmt.Errorf("%w: this folder is no longer the checkout the server started in", binding.ErrCheckoutMismatch)
		}
		return nil
	}
	canWrite := false
	for _, capability := range connection.Identity.Capabilities {
		canWrite = canWrite || capability == "write"
	}
	isReadOnly := readOnly || !canWrite
	checkoutDirectory := ""
	if !strings.HasPrefix(enrolledKey, projectkey.KeyPrefixDirectory) {
		checkoutDirectory = project.Resolved.RepositoryRoot
	}
	c.Logger.Info("mcp_server_started", "agent_kind", agentKind, "project_id", project.ProjectID, "read_only", isReadOnly,
		"host_class", connection.Target.HostClass, "automatic", true)
	return serve(mcpserver.New(mcpserver.Options{Client: project.Client, Guard: guard, CheckoutDirectory: checkoutDirectory,
		ReadOnly: isReadOnly, Logger: c.Logger, Version: Version, Automatic: true}))
}

// startsOneServerForAllProjects reports that the folder this server was
// started in says nothing about the project. Antigravity and Grok Build start
// their servers with the app, before a project is open; the ChatGPT app has
// been seen to start Codex's in the root folder.
func startsOneServerForAllProjects(agentKind, directory string) bool {
	return agentKind == adapter.KindAntigravity || agentKind == adapter.KindGrok || directory == string(filepath.Separator)
}

// projectForFolder accepts a folder only when this agent's hooks have just
// reported a session there, so a call reaches no project the agent is not
// working in.
func projectForFolder(store *agentstore.Store, connection *agentruntime.Connection, agentKind string) func(context.Context, string) (*mcpserver.Project, error) {
	return func(ctx context.Context, folder string) (*mcpserver.Project, error) {
		if !filepath.IsAbs(folder) {
			return nil, mcpserver.ErrFolderNotOpen
		}
		if off, _ := captureIsOff(store, folder); off {
			return nil, mcpserver.ErrFolderNotOpen
		}
		resolved, err := projectkey.OpenCache(store.ProjectKeyCachePath()).Resolve(ctx, folder, connection.Profile.DeviceID)
		if err != nil || resolved.Ignored || !openfolder.IsOpen(store, agentKind, resolved.RepositoryRoot, time.Now()) {
			return nil, mcpserver.ErrFolderNotOpen
		}
		project, err := connection.EnrolWorkingDirectory(ctx, store, resolved.RepositoryRoot)
		if errors.Is(err, agentruntime.ErrIgnored) {
			return nil, mcpserver.ErrFolderNotOpen
		}
		if err != nil {
			return nil, err
		}
		scoped := &mcpserver.Project{Client: project.Client}
		if !strings.HasPrefix(project.Resolved.ExternalKey, projectkey.KeyPrefixDirectory) {
			scoped.CheckoutDirectory = project.Resolved.RepositoryRoot
		}
		return scoped, nil
	}
}

// ---------------------------------------------------------------------------
// Owner's local controls: pause, exclude, sessions
// ---------------------------------------------------------------------------

func (c *invocation) runPause(paused bool, arguments []string) error {
	if err := parse(c.flagSet("pause"), arguments); err != nil {
		return err
	}
	store, err := c.openAgentStore()
	if err != nil {
		return err
	}
	settings, err := store.LoadSettings()
	if err != nil {
		return err
	}
	settings.Paused = paused
	if err := store.SaveSettings(settings); err != nil {
		return err
	}
	return c.emit(map[string]any{"paused": paused})
}

func (c *invocation) runExclude(subcommand string, arguments []string) error {
	flags := c.flagSet("exclude " + subcommand)
	path := flags.String("path", "", "folder; everything under it is left alone")
	host := flags.String("host", "", "git remote host, e.g. github.example-employer.com")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	store, err := c.openAgentStore()
	if err != nil {
		return err
	}
	settings, err := store.LoadSettings()
	if err != nil {
		return err
	}
	if subcommand != "list" {
		if (*path == "") == (*host == "") {
			return usagef("exclude %s: give exactly one of --path and --host", subcommand)
		}
		target, value := &settings.ExcludedRemoteHosts, strings.ToLower(strings.TrimSpace(*host))
		if *path != "" {
			absolute, err := filepath.Abs(*path)
			if err != nil {
				return err
			}
			if canonical, err := filepath.EvalSymlinks(absolute); err == nil {
				absolute = canonical
			}
			target, value = &settings.ExcludedPathPrefixes, absolute
		}
		kept := (*target)[:0:0]
		for _, existing := range *target {
			if existing != value {
				kept = append(kept, existing)
			}
		}
		if subcommand == "add" {
			kept = append(kept, value)
		}
		*target = kept
		if err := store.SaveSettings(settings); err != nil {
			return err
		}
	}
	return c.emit(map[string]any{"excluded_path_prefixes": settings.ExcludedPathPrefixes, "excluded_remote_hosts": settings.ExcludedRemoteHosts})
}

// runSessions shows what was recorded for the current folder's project.
func (c *invocation) runSessions(arguments []string) error {
	flags := c.flagSet("sessions")
	agentKind := flags.String("agent", "", "installed agent whose credential to use")
	path := flags.String("path", "", "the project's folder (default: current)")
	sessionID := flags.String("session", "", "show the events of this pgengram session id")
	limit := flags.Int("limit", 0, "maximum sessions or events")
	afterSequence := flags.Int64("after", 0, "show events after this sequence number")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	store, err := c.openAgentStore()
	if err != nil {
		return err
	}
	kind, err := defaultAgentKind(store, *agentKind)
	if err != nil {
		return err
	}
	directory, err := workingDirectory(*path)
	if err != nil {
		return err
	}
	connection, err := agentruntime.Open(c.ctx, store, kind)
	if err != nil {
		return err
	}
	defer connection.Close()
	project, err := connection.EnrolWorkingDirectory(c.ctx, store, directory)
	if err != nil {
		return err
	}
	if *sessionID != "" {
		detail, err := project.Client.GetSession(c.ctx, pgengram.GetSessionInput{SessionID: *sessionID, AfterSequence: *afterSequence, Limit: *limit})
		if err != nil {
			return err
		}
		return c.emit(detail)
	}
	list, err := project.Client.ListSessions(c.ctx, pgengram.ListSessionsInput{Limit: *limit})
	if err != nil {
		return err
	}
	return c.emit(map[string]any{"project_id": project.ProjectID, "project_title": project.Resolved.Title, "sessions": list.Sessions})
}

// defaultAgentKind returns the named agent, or the only installed one.
func defaultAgentKind(store *agentstore.Store, requested string) (string, error) {
	if requested != "" {
		return requested, nil
	}
	profiles, err := store.ListProfiles()
	if err != nil {
		return "", err
	}
	if len(profiles) == 0 {
		return "", fmt.Errorf("%w: run `pgengram install <agent>` first", agentstore.ErrNotInstalled)
	}
	return profiles[0].AgentKind, nil
}

// warnIfPasswordSentInClearText says, on standard error, that a login's
// generated password had to be sent to the server itself because the server
// refused a verifier. The password is never part of the message.
func warnIfPasswordSentInClearText(issued *admin.IssuedDeviceLogin) {
	if issued == nil || !issued.PasswordSentInClearText {
		return
	}
	slog.New(slog.NewJSONHandler(os.Stderr, nil)).Warn("login_password_sent_in_clear_text",
		"login_name", issued.LoginName,
		"reason", "the server refused a password verifier and accepts only the password itself; it was sent inside the verified TLS connection",
		"fix_suggestion", "Nothing to do. The password is random and belongs to this one login; revoke the login if the server's logs are not trusted.")
}
