package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/admin"
	"github.com/philmcc/pgengram/internal/agentinstall"
	"github.com/philmcc/pgengram/internal/agentruntime"
	"github.com/philmcc/pgengram/internal/agentstore"
	"github.com/philmcc/pgengram/internal/binding"
	"github.com/philmcc/pgengram/internal/capture/adapter"
	"github.com/philmcc/pgengram/internal/capture/sender"
	"github.com/philmcc/pgengram/internal/credstore"
	"github.com/philmcc/pgengram/internal/migrate"
	"github.com/philmcc/pgengram/internal/pgconnect"
	"github.com/philmcc/pgengram/internal/runtime"
	"github.com/philmcc/pgengram/migrations"
)

// leadingAgentKind takes an optional first positional agent kind. Anything
// else positional is refused without being echoed.
func leadingAgentKind(arguments []string) (string, []string, error) {
	if len(arguments) == 0 || strings.HasPrefix(arguments[0], "-") {
		return "", arguments, nil
	}
	if _, known := adapter.For(arguments[0]); !known {
		return "", nil, usagef("unsupported agent (not echoed); supported: %s", strings.Join(adapter.Kinds(), ", "))
	}
	return arguments[0], arguments[1:], nil
}

func (c *invocation) installOptions() (agentinstall.Options, error) {
	homeDirectory, err := os.UserHomeDir()
	if err != nil {
		return agentinstall.Options{}, fmt.Errorf("no home directory: %w", err)
	}
	executablePath, err := os.Executable()
	if err != nil {
		return agentinstall.Options{}, fmt.Errorf("cannot find the pgengram executable: %w", err)
	}
	return agentinstall.Options{HomeDirectory: homeDirectory, ExecutablePath: stableExecutablePath(executablePath, homeDirectory), Now: time.Now}, nil
}

// stableExecutablePath returns the path to write into agents' settings. A
// link such as /opt/homebrew/bin/pgengram keeps its name across updates while
// the file it leads to changes, and Codex asks for a new approval whenever a
// hook command changes, so a well-known link to this same file is preferred.
func stableExecutablePath(executablePath, homeDirectory string) string {
	resolvedPath, err := filepath.EvalSymlinks(executablePath)
	if err != nil {
		return executablePath
	}
	directories := append([]string{filepath.Join(homeDirectory, ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin"},
		filepath.SplitList(os.Getenv("PATH"))...)
	for _, directory := range directories {
		candidate := filepath.Join(directory, "pgengram")
		if !filepath.IsAbs(candidate) {
			continue
		}
		if target, err := filepath.EvalSymlinks(candidate); err == nil && target == resolvedPath {
			return candidate
		}
	}
	return resolvedPath
}

// confirm asks the owner to type yes. Without a terminal it refuses, so a
// script must pass --yes on purpose.
func (c *invocation) confirm(question string) (bool, error) {
	fmt.Fprint(c.Stderr, question+" Type yes to continue: ")
	line, err := c.readInputLine()
	if err != nil && line == "" {
		return false, usagef("no confirmation on standard input; review the changes with --dry-run, then pass --yes")
	}
	return strings.EqualFold(strings.TrimSpace(line), "yes"), nil
}

func readAgentDescriptor(path string) (*AgentDescriptor, error) {
	contents, err := readPrivateFile(path)
	if err != nil {
		return nil, err
	}
	descriptor := &AgentDescriptor{}
	decoder := json.NewDecoder(strings.NewReader(contents))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(descriptor); err != nil || descriptor.DescriptorVersion != agentDescriptorVersion {
		return nil, errors.New("this is not a pgengram agent descriptor (version 2); create one with `pgengram agent issue`")
	}
	return descriptor, nil
}

// importAgentCredential verifies an agent credential against the database,
// stores it in the credential store and saves the local profile.
func (c *invocation) importAgentCredential(store *agentstore.Store, deploymentID string, entry AgentDescriptorEntry,
	localOnly bool, rootCertificate, executablePath string) (*agentstore.Profile, error) {
	connectionURL := entry.ConnectionURL
	if rootCertificate != "" {
		parsed, err := url.Parse(connectionURL)
		if err != nil {
			return nil, pgconnect.ErrInsecureConnection
		}
		query := parsed.Query()
		query.Set("sslrootcert", rootCertificate)
		parsed.RawQuery = query.Encode()
		connectionURL = parsed.String()
	}
	options := pgconnect.Options{AllowLoopbackWithoutTLS: localOnly}
	target, err := pgconnect.Inspect(connectionURL, options)
	if err != nil {
		return nil, err
	}
	credentials, err := credstore.Open(os.Getenv(credstore.ProviderEnvironmentVariable))
	if err != nil {
		return nil, err
	}
	if credentials.LocalOnly() && target.HostClass != "loopback" {
		return nil, fmt.Errorf("%w: the file provider is local-only and may not hold a credential for a remote database", runtime.ErrCredentialUnusable)
	}
	pool, _, err := pgconnect.OpenRuntimePool(c.ctx, connectionURL, options)
	if err != nil {
		return nil, err
	}
	defer pool.Close()
	agent, err := pgengram.NewAgentClient(pool, deploymentID)
	if err != nil {
		return nil, err
	}
	identity, err := agent.WhoAmI(c.ctx)
	if err != nil {
		return nil, err
	}
	if identity.AgentKind != entry.AgentKind {
		return nil, errors.New("the descriptor's credential belongs to a different agent kind")
	}
	if !identity.EnrolmentAvailable {
		return nil, errors.New("this deployment is in strict mode, where agent logins cannot enrol projects; use per-project logins (`pgengram device issue`)")
	}
	profile := &agentstore.Profile{AgentKind: identity.AgentKind, DeploymentID: identity.DeploymentID, WorkspaceID: identity.WorkspaceID,
		WorkspacePolicy: identity.WorkspacePolicy, DeviceID: identity.DeviceID, DeviceAlias: identity.DeviceAlias,
		PrincipalAlias: identity.PrincipalAlias, CredentialProvider: credentials.Name(), CredentialHandle: binding.NewIdentifier(),
		LocalOnly: target.TLS == "disable", ExecutablePath: executablePath, InstalledAt: time.Now().UTC()}
	previous, _ := store.LoadProfile(profile.AgentKind)
	if err := credentials.Put(profile.CredentialHandle, connectionURL); err != nil {
		return nil, err
	}
	if err := store.SaveProfile(profile); err != nil {
		_ = credentials.Delete(profile.CredentialHandle)
		return nil, err
	}
	if previous != nil && previous.CredentialHandle != profile.CredentialHandle {
		if oldStore, err := credstore.Open(previous.CredentialProvider); err == nil {
			_ = oldStore.Delete(previous.CredentialHandle)
		}
	}
	return profile, nil
}

type installResult struct {
	// Login is the database login issued for this agent, when one was issued
	// by this command; it is what `pgengram agent revoke --login` takes.
	Login              string   `json:"login,omitempty"`
	AgentKind          string   `json:"agent_kind"`
	CredentialImported bool     `json:"credential_imported"`
	FilesChanged       []string `json:"files_changed"`
	BackupFiles        []string `json:"backup_files"`
	ManualSteps        []string `json:"manual_steps,omitempty"`
	Notes              []string `json:"notes,omitempty"`
	DryRun             bool     `json:"dry_run,omitempty"`
	Skipped            string   `json:"skipped,omitempty"`
}

// agentFailure is one agent setup could not install, and why.
type agentFailure struct {
	AgentKind     string `json:"agent_kind"`
	Error         string `json:"error"`
	FixSuggestion string `json:"fix_suggestion"`
}

// newAgentFailure logs and returns why one agent could not be set up.
func (c *invocation) newAgentFailure(agentKind string, err error) agentFailure {
	_, message, fixSuggestion := describe(err)
	if fixSuggestion == "" || strings.HasPrefix(fixSuggestion, "Check the command's flags") {
		fixSuggestion = "Correct what the error names, then run `pgengram setup --agents " + agentKind + "` again. The other agents are not affected."
	}
	c.Logger.Error("agent_setup_failed", "agent_kind", agentKind, "error", message, "fix_suggestion", fixSuggestion)
	return agentFailure{AgentKind: agentKind, Error: message, FixSuggestion: fixSuggestion}
}

// failedAgentsError is nil when every agent was handled, so setup exits with
// an error when one was not.
func failedAgentsError(failures []agentFailure) error {
	if len(failures) == 0 {
		return nil
	}
	var agentKinds []string
	for _, failure := range failures {
		agentKinds = append(agentKinds, failure.AgentKind)
	}
	return fmt.Errorf("these agents could not be set up: %s; the reasons are above, and the other agents were handled", strings.Join(agentKinds, ", "))
}

// installAgent plans, shows, confirms and applies the settings changes for
// one agent. provideEntry, when not nil, supplies the credential to import; it
// is called only once the owner has agreed.
func (c *invocation) installAgent(store *agentstore.Store, agentKind, deploymentID string, provideEntry func() (*AgentDescriptorEntry, error),
	localOnly bool, rootCertificate string, dryRun, assumeYes bool) (*installResult, error) {
	options, err := c.installOptions()
	if err != nil {
		return nil, err
	}
	result := &installResult{AgentKind: agentKind, FilesChanged: []string{}, BackupFiles: []string{}, DryRun: dryRun}
	if provideEntry == nil {
		if _, err := store.LoadProfile(agentKind); err != nil {
			return nil, usagef("install: no credential for this agent on this computer; give --descriptor FILE from `pgengram agent issue`")
		}
	}
	plan, err := agentinstall.PlanInstall(agentKind, options)
	if err != nil {
		return nil, err
	}
	result.ManualSteps, result.Notes = plan.ManualSteps, plan.Notes
	if len(plan.Changes) > 0 {
		fmt.Fprint(c.Stderr, agentinstall.RenderPlan(plan))
	} else {
		fmt.Fprintf(c.Stderr, "%s: settings are already up to date.\n", agentKind)
	}
	if dryRun {
		for _, change := range plan.Changes {
			result.FilesChanged = append(result.FilesChanged, change.Path)
		}
		return result, nil
	}
	if len(plan.Changes) > 0 && !assumeYes {
		accepted, err := c.confirm(fmt.Sprintf("Apply these %d change(s) to the %s settings? Any other answer skips %s.", len(plan.Changes), agentKind, agentKind))
		if err != nil {
			return nil, err
		}
		if !accepted {
			result.Skipped = "not confirmed; nothing was changed"
			return result, nil
		}
	}
	if provideEntry != nil {
		entry, err := provideEntry()
		if err != nil {
			return nil, err
		}
		if _, err := c.importAgentCredential(store, deploymentID, *entry, localOnly, rootCertificate, options.ExecutablePath); err != nil {
			return nil, err
		}
		result.CredentialImported = true
	}
	backups, err := agentinstall.Apply(plan, options)
	if err != nil {
		return nil, err
	}
	for _, change := range plan.Changes {
		result.FilesChanged = append(result.FilesChanged, change.Path)
	}
	result.BackupFiles = append(result.BackupFiles, backups...)
	c.Logger.Info("agent_install_completed", "agent_kind", agentKind, "files_changed", len(result.FilesChanged))
	return result, nil
}

func (c *invocation) runInstall(arguments []string) error {
	agentKind, rest, err := leadingAgentKind(arguments)
	if err != nil {
		return err
	}
	flags := c.flagSet("install")
	descriptorPath := flags.String("descriptor", "", "agent descriptor file from `pgengram agent issue`")
	all := flags.Bool("all", false, "install for every supported agent found on this computer")
	localOnly := flags.Bool("local-only", false, "accept a loopback database without TLS")
	rootCertificate := flags.String("sslrootcert", "", "CA certificate file used to verify the server")
	dryRun := flags.Bool("dry-run", false, "print the changes and stop")
	assumeYes := flags.Bool("yes", false, "apply without asking")
	keepDescriptor := flags.Bool("keep-descriptor", false, "do not delete the descriptor after import")
	if err := parse(flags, rest); err != nil {
		return err
	}
	if (agentKind == "") == !*all {
		return usagef("install: name one agent (%s) or pass --all", strings.Join(adapter.Kinds(), ", "))
	}
	store, err := c.openAgentStore()
	if err != nil {
		return err
	}
	var descriptor *AgentDescriptor
	if *descriptorPath != "" {
		if descriptor, err = readAgentDescriptor(*descriptorPath); err != nil {
			return err
		}
	}
	entryFor := func(kind string) *AgentDescriptorEntry {
		if descriptor == nil {
			return nil
		}
		for index := range descriptor.Agents {
			if descriptor.Agents[index].AgentKind == kind {
				return &descriptor.Agents[index]
			}
		}
		return nil
	}
	var kinds []string
	if *all {
		options, err := c.installOptions()
		if err != nil {
			return err
		}
		for _, detected := range agentinstall.Detect(options) {
			_, profileError := store.LoadProfile(detected)
			if entryFor(detected) != nil || profileError == nil {
				kinds = append(kinds, detected)
			}
		}
		if len(kinds) == 0 {
			return usagef("install --all: no supported agent on this computer has a credential; give --descriptor FILE naming the agents you use")
		}
	} else {
		if descriptor != nil && entryFor(agentKind) == nil {
			return usagef("install: the descriptor has no credential for this agent; issue one with `pgengram agent issue --agent %s`", agentKind)
		}
		kinds = []string{agentKind}
	}
	deploymentID := ""
	if descriptor != nil {
		deploymentID = descriptor.DeploymentID
	}
	results := []*installResult{}
	imported := map[string]bool{}
	for _, kind := range kinds {
		var provideEntry func() (*AgentDescriptorEntry, error)
		if entry := entryFor(kind); entry != nil {
			provideEntry = func() (*AgentDescriptorEntry, error) { return entry, nil }
		}
		result, err := c.installAgent(store, kind, deploymentID, provideEntry, *localOnly, *rootCertificate, *dryRun, *assumeYes)
		if err != nil {
			return fmt.Errorf("%s: %w", kind, err)
		}
		imported[kind] = result.CredentialImported
		results = append(results, result)
	}
	descriptorState := ""
	if descriptor != nil && !*dryRun && !*keepDescriptor {
		descriptorState = rewriteDescriptorWithout(*descriptorPath, descriptor, imported)
	}
	return c.emit(map[string]any{"installed": results, "descriptor": descriptorState,
		"next_step": "Start a new session in the agent, then run: pgengram doctor"})
}

// rewriteDescriptorWithout removes imported credentials from the descriptor
// and deletes it when none are left.
func rewriteDescriptorWithout(path string, descriptor *AgentDescriptor, imported map[string]bool) string {
	var remaining []AgentDescriptorEntry
	for _, entry := range descriptor.Agents {
		if !imported[entry.AgentKind] {
			remaining = append(remaining, entry)
		}
	}
	if len(remaining) == len(descriptor.Agents) {
		return "unchanged"
	}
	if len(remaining) == 0 {
		if os.Remove(path) == nil {
			return "deleted"
		}
		return "could not be deleted; delete it yourself"
	}
	descriptor.Agents = remaining
	if err := agentstore.WritePrivateJSON(path, descriptor); err != nil {
		return "could not be rewritten; delete it yourself once every agent is installed"
	}
	return fmt.Sprintf("kept with %d unused credential(s)", len(remaining))
}

func (c *invocation) runUninstall(arguments []string) error {
	agentKind, rest, err := leadingAgentKind(arguments)
	if err != nil {
		return err
	}
	flags := c.flagSet("uninstall")
	dryRun := flags.Bool("dry-run", false, "print the changes and stop")
	assumeYes := flags.Bool("yes", false, "apply without asking")
	keepCredential := flags.Bool("keep-credential", false, "remove the hooks but keep the stored credential")
	if err := parse(flags, rest); err != nil {
		return err
	}
	if agentKind == "" {
		return usagef("uninstall: name the agent (%s)", strings.Join(adapter.Kinds(), ", "))
	}
	store, err := c.openAgentStore()
	if err != nil {
		return err
	}
	options, err := c.installOptions()
	if err != nil {
		return err
	}
	plan, err := agentinstall.PlanUninstall(agentKind, options)
	if err != nil {
		return err
	}
	result := &installResult{AgentKind: agentKind, FilesChanged: []string{}, BackupFiles: []string{}, DryRun: *dryRun, Notes: plan.Notes}
	if len(plan.Changes) > 0 {
		fmt.Fprint(c.Stderr, agentinstall.RenderPlan(plan))
	}
	for _, change := range plan.Changes {
		result.FilesChanged = append(result.FilesChanged, change.Path)
	}
	if *dryRun {
		return c.emit(result)
	}
	if len(plan.Changes) > 0 && !*assumeYes {
		accepted, err := c.confirm(fmt.Sprintf("Remove pgengram from the %s settings?", agentKind))
		if err != nil {
			return err
		}
		if !accepted {
			result.Skipped, result.FilesChanged = "not confirmed; nothing was changed", []string{}
			return c.emit(result)
		}
	}
	backups, err := agentinstall.Apply(plan, options)
	if err != nil {
		return err
	}
	result.BackupFiles = append(result.BackupFiles, backups...)
	credentialRemoved := false
	if !*keepCredential {
		if profile, err := store.LoadProfile(agentKind); err == nil {
			if credentials, err := credstore.Open(profile.CredentialProvider); err == nil {
				_ = credentials.Delete(profile.CredentialHandle)
			}
			credentialRemoved = store.DeleteProfile(agentKind) == nil
		}
	}
	return c.emit(map[string]any{"uninstalled": result, "credential_removed": credentialRemoved,
		"note": "The database login still exists; the owner revokes it with `pgengram agent revoke --login NAME`. Events already recorded are kept."})
}

// runSetup is the one-command path for one person: prepare the database,
// create the workspace and this computer's device, issue a login per agent
// found here and install each. It needs the administrative connection once.
func (c *invocation) runSetup(arguments []string) error {
	flags := c.flagSet("setup")
	source := &secretSource{}
	source.register(flags)
	workspaceName := flags.String("workspace-name", "personal", "workspace to create or reuse")
	policy := flags.String("policy", "personal", "policy for a new workspace: personal or restricted")
	deviceAlias := flags.String("device-alias", "", "name for this computer (default: its host name)")
	agentKinds := flags.String("agents", "", "comma-separated agents to consider (default: every supported agent found here)")
	hostOverride := flags.String("host", "", "HOST:PORT agents use to reach the database, if different")
	rootCertificate := flags.String("sslrootcert", "", "CA certificate file used to verify the server")
	dryRun := flags.Bool("dry-run", false, "print the settings changes and stop; the database is not contacted")
	assumeYes := flags.Bool("yes", false, "install in every agent considered, without asking; name them with --agents")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	store, err := c.openAgentStore()
	if err != nil {
		return err
	}
	options, err := c.installOptions()
	if err != nil {
		return err
	}
	var kinds []string
	if *agentKinds != "" {
		kinds = splitList(*agentKinds)
		for _, kind := range kinds {
			if _, known := adapter.For(kind); !known {
				return usagef("setup: unsupported agent in --agents; supported: %s", strings.Join(adapter.Kinds(), ", "))
			}
		}
	} else if kinds = agentinstall.Detect(options); len(kinds) == 0 {
		return usagef("setup: no supported coding agent found on this computer (%s); name them with --agents", strings.Join(adapter.Kinds(), ", "))
	}
	sort.Strings(kinds)
	alias := *deviceAlias
	if alias == "" {
		if alias, err = os.Hostname(); err != nil || alias == "" {
			return usagef("setup: could not read the host name; give --device-alias")
		}
	}
	if *dryRun {
		return c.previewSetup(kinds, options)
	}
	source.rootCertificate = *rootCertificate
	connection, adminURL, err := c.openAdmin(source)
	if err != nil {
		return err
	}
	defer connection.Close(c.ctx)
	migrationSet, err := migrate.Load(migrations.Files)
	if err != nil {
		return err
	}
	if err := migrate.CheckInstallerCapabilities(c.ctx, connection); err != nil {
		return err
	}
	applied, err := migrate.Apply(c.ctx, connection, migrationSet)
	if err != nil {
		return err
	}
	administrator := admin.New(connection)
	deploymentID, err := administrator.DeploymentID(c.ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		deploymentID, err = administrator.InitDeployment(c.ctx, "standard")
	}
	if err != nil {
		return err
	}
	workspaceID, workspacePolicy, err := administrator.FindWorkspaceByName(c.ctx, *workspaceName)
	if errors.Is(err, pgx.ErrNoRows) {
		workspacePolicy = *policy
		workspaceID, err = administrator.CreateWorkspace(c.ctx, *workspaceName, *policy)
	}
	if err != nil {
		return err
	}
	deviceID, err := administrator.FindDeviceByAlias(c.ctx, workspaceID, alias)
	if errors.Is(err, pgx.ErrNoRows) {
		deviceID, err = administrator.RegisterDevice(c.ctx, workspaceID, alias, true)
	}
	if err != nil {
		return err
	}
	c.Logger.Info("setup_database_ready", "migrations_applied", len(applied), "workspace_policy", workspacePolicy)
	results, failures := []*installResult{}, []agentFailure{}
	for _, kind := range kinds {
		var entry *AgentDescriptorEntry
		var provideEntry func() (*AgentDescriptorEntry, error)
		existing, profileError := store.LoadProfile(kind)
		needsLogin := profileError != nil || existing.DeploymentID != deploymentID || existing.WorkspaceID != workspaceID || existing.DeviceID != deviceID
		if !needsLogin {
			// A stored credential that the database no longer accepts
			// (revoked, expired, or lost in a restore) is replaced.
			if working, err := agentruntime.OpenProfile(c.ctx, existing); err != nil {
				needsLogin = errors.Is(err, pgengram.ErrAccessDenied) || errors.Is(err, agentruntime.ErrProfileMismatch) || errors.Is(err, credstore.ErrNotFound)
			} else {
				working.Close()
			}
			// A pooler may report a revoked login as an outage, so the
			// database itself is also asked whether the login can sign in.
			if !needsLogin && !storedLoginCanSignIn(c.ctx, connection, existing) {
				needsLogin = true
			}
		}
		if needsLogin {
			provideEntry = func() (*AgentDescriptorEntry, error) {
				descriptor, err := issueAgentDescriptor(c.ctx, administrator, adminURL, workspaceID, deviceID, []string{kind}, []string{"read", "write"}, nil, *hostOverride)
				if err != nil {
					return nil, err
				}
				entry = &descriptor.Agents[0]
				return entry, nil
			}
		}
		result, err := c.installAgent(store, kind, deploymentID, provideEntry, source.localOnly, *rootCertificate, false, *assumeYes)
		if (err != nil || !result.CredentialImported) && entry != nil {
			// Never leave a live login whose secret was not stored.
			_, _ = administrator.RevokeAgentLogin(c.ctx, entry.LoginName)
		}
		if err != nil {
			failures = append(failures, c.newAgentFailure(kind, err))
			continue
		}
		if entry != nil && result.CredentialImported {
			result.Login = entry.LoginName
		}
		results = append(results, result)
	}
	if err := c.emit(map[string]any{"deployment_id": deploymentID, "workspace_id": workspaceID, "workspace_policy": workspacePolicy,
		"device_id": deviceID, "device_alias": alias, "installed": results, "failed": failures,
		"next_step": "Start a new session in each agent, then run: pgengram doctor"}); err != nil {
		return err
	}
	return failedAgentsError(failures)
}

// previewSetup shows the settings changes setup would make. It opens no
// database connection: a dry run once upgraded a live database.
func (c *invocation) previewSetup(kinds []string, options agentinstall.Options) error {
	results, failures := []*installResult{}, []agentFailure{}
	for _, kind := range kinds {
		plan, err := agentinstall.PlanInstall(kind, options)
		if err != nil {
			failures = append(failures, c.newAgentFailure(kind, err))
			continue
		}
		fmt.Fprint(c.Stderr, agentinstall.RenderPlan(plan))
		result := &installResult{AgentKind: kind, DryRun: true, FilesChanged: []string{}, BackupFiles: []string{}, ManualSteps: plan.ManualSteps, Notes: plan.Notes}
		for _, change := range plan.Changes {
			result.FilesChanged = append(result.FilesChanged, change.Path)
		}
		results = append(results, result)
	}
	if err := c.emit(map[string]any{"dry_run": true, "database_contacted": false, "would_install": results, "failed": failures,
		"next_step": "Without --dry-run, setup also prepares or upgrades the database, then asks about each agent in turn. --agents names the ones to consider."}); err != nil {
		return err
	}
	return failedAgentsError(failures)
}

// agentReport is the health of one installed agent.
type agentReport struct {
	AgentKind string        `json:"agent_kind"`
	Healthy   bool          `json:"healthy"`
	Checks    []doctorCheck `json:"checks"`
}

// checkAgent checks one installed agent's settings entries and credential.
func checkAgent(ctx context.Context, profile *agentstore.Profile, options agentinstall.Options, isPaused bool) agentReport {
	report := agentReport{AgentKind: profile.AgentKind, Healthy: true}
	add := func(name string, passed bool, detail, fixSuggestion string) {
		if passed {
			fixSuggestion = ""
		}
		report.Checks = append(report.Checks, doctorCheck{Name: name, Passed: passed, Detail: detail, FixSuggestion: fixSuggestion})
		report.Healthy = report.Healthy && passed
	}
	status, inspectError := agentinstall.Inspect(profile.AgentKind, options)
	switch {
	case inspectError != nil:
		add("agent_settings_readable", false, inspectError.Error(), "Fix the agent's settings file, then run `pgengram install "+profile.AgentKind+"`.")
	default:
		fix := "Run `pgengram install " + profile.AgentKind + "` to restore the entries."
		add("hooks_installed", status.HooksInstalled, "", fix)
		add("mcp_server_registered", status.MCPInstalled, "", fix)
		add("instructions_installed", status.InstructionsInstalled, "", fix)
		for _, problem := range status.Problems {
			add("agent_settings_consistent", false, problem, fix)
		}
	}
	connection, connectError := agentruntime.OpenProfile(ctx, profile)
	if connectError != nil {
		_, detail, fixSuggestion := describe(connectError)
		add("database_reachable_as_agent", false, detail, fixSuggestion)
	} else {
		add("database_reachable_as_agent", true, "workspace policy "+connection.Identity.WorkspacePolicy, "")
		connection.Close()
	}
	add("capture_not_paused", !isPaused, "", "Run `pgengram unpause` to record again.")
	return report
}

// agentDoctor reports the health of every installed agent.
func (c *invocation) agentDoctor(only string) error {
	store, err := c.openAgentStore()
	if err != nil {
		return err
	}
	options, err := c.installOptions()
	if err != nil {
		return err
	}
	profiles, err := store.ListProfiles()
	if err != nil {
		return err
	}
	settings, err := store.LoadSettings()
	if err != nil {
		return err
	}
	reports := []agentReport{}
	healthy := true
	stats, statsError := sender.QueueStats(store)
	state := sender.LoadState(store)
	for _, profile := range profiles {
		if only != "" && profile.AgentKind != only {
			continue
		}
		report := checkAgent(c.ctx, profile, options, settings.Paused)
		healthy = healthy && report.Healthy
		reports = append(reports, report)
	}
	if only != "" && len(reports) == 0 {
		return fmt.Errorf("%w: %s", agentstore.ErrNotInstalled, only)
	}
	queue := map[string]any{"events_waiting": stats.PendingEvents, "events_dropped_total": stats.DroppedEvents,
		"consecutive_send_failures": state.ConsecutiveFailures, "last_send_error_code": state.LastErrorCode,
		"events_delivered_total": state.EventsDelivered, "events_rejected_total": state.EventsRejected}
	if statsError != nil {
		queue["error"] = "the local queue could not be read"
		healthy = false
	}
	if !stats.LastAppendAt.IsZero() {
		queue["last_event_recorded_at"] = stats.LastAppendAt.UTC()
	} else if len(reports) > 0 && state.EventsDelivered == 0 {
		queue["note"] = "No event has been recorded yet. Start a new agent session; in Codex, approve the hooks with /hooks first."
	}
	if state.LastSuccessAt != nil {
		queue["last_send_succeeded_at"] = state.LastSuccessAt.UTC()
	}
	if state.ConsecutiveFailures > 0 {
		healthy = false
		queue["fix_suggestion"] = "Check that the database is reachable, then run `pgengram flush`."
	}
	if err := c.emit(map[string]any{"healthy": healthy, "agents": reports, "queue": queue, "paused": settings.Paused,
		"excluded_path_prefixes": settings.ExcludedPathPrefixes, "excluded_remote_hosts": settings.ExcludedRemoteHosts,
		"capture_log": filepath.Join(store.Directory(), "capture", "capture.log")}); err != nil {
		return err
	}
	if !healthy {
		return errors.New("doctor found a problem; see the failed check")
	}
	return nil
}

// storedLoginCanSignIn asks the database, over the administrative connection,
// whether the login in this agent's stored credential still exists and may
// sign in. It answers true when that cannot be determined, so that an
// unreadable credential store never causes a second login to be issued.
func storedLoginCanSignIn(ctx context.Context, administrativeConnection *pgx.Conn, profile *agentstore.Profile) bool {
	credentials, err := credstore.Open(profile.CredentialProvider)
	if err != nil {
		return true
	}
	connectionURL, err := credentials.Get(profile.CredentialHandle)
	if err != nil {
		return true
	}
	parsed, err := url.Parse(connectionURL)
	if err != nil || parsed.User == nil || parsed.User.Username() == "" {
		return true
	}
	var canSignIn bool
	err = administrativeConnection.QueryRow(ctx,
		`SELECT r.rolcanlogin AND (r.rolvaliduntil IS NULL OR r.rolvaliduntil > pg_catalog.now())
		   FROM pg_catalog.pg_roles r WHERE r.rolname = $1`, parsed.User.Username()).Scan(&canSignIn)
	if errors.Is(err, pgx.ErrNoRows) {
		return false
	}
	return err != nil || canSignIn
}
