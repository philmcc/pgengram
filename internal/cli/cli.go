// Package cli implements the pgengram command line. Results are JSON on
// stdout, structured logs are JSON on stderr, and connection strings are
// accepted only from a protected prompt, standard input or a private file:
// never from a command argument or the environment.
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/term"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/admin"
	"github.com/philmcc/pgengram/internal/binding"
	"github.com/philmcc/pgengram/internal/credstore"
	"github.com/philmcc/pgengram/internal/logx"
	"github.com/philmcc/pgengram/internal/migrate"
	"github.com/philmcc/pgengram/internal/pgconnect"
	"github.com/philmcc/pgengram/internal/resume"
	"github.com/philmcc/pgengram/internal/runtime"
	"github.com/philmcc/pgengram/mcpserver"
	"github.com/philmcc/pgengram/migrations"
)

// Version is set at build time.
var Version = "0.1.0-dev"

// Environment is the process context of one invocation.
type Environment struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	Logger *slog.Logger
}

// usageError is a mistake in how a command was invoked.
type usageError struct{ message string }

func (e *usageError) Error() string { return e.message }

func usagef(format string, arguments ...any) error {
	return &usageError{message: fmt.Sprintf(format, arguments...)}
}

const usageText = `pgengram: PostgreSQL working memory for coding agents

Owner (administrative connection, never given to an agent):
  pgengram init              --dsn-file F | --dsn-stdin  [--mode standard|strict] [--local-only]
  pgengram workspace create  --name N --policy personal|restricted
  pgengram project create    --workspace ID --key K --title T
  pgengram device register   --workspace ID --alias A [--no-borrowed-reads]
  pgengram device issue      --workspace ID --project ID --device ID --client A --out FILE
                             [--capabilities read,write,verify] [--expires 720h] [--host HOST:PORT]
  pgengram device revoke     --login NAME | --workspace ID --device ID
  pgengram share grant       --workspace ID --from PROJECT --to PROJECT --class C [--expires 720h]
  pgengram share revoke      --share ID
  pgengram export            --workspace ID --project ID --out FILE
  pgengram erase             --workspace ID --project ID (--case ID | --claim ID | --session ID | --whole-project) --confirm ID
  pgengram erasure export    --out FILE
  pgengram erasure reapply   --ledger FILE
  pgengram schema export     --dir DIR       the schema as SQL files for psql, for a host application (no connection)

Each device:
  pgengram connect     --descriptor FILE [--local-only] [--sslrootcert FILE] [--keep-descriptor]
  pgengram bind        --profile ID [--path DIR] [--allow-worktree]
  pgengram status      [--path DIR]
  pgengram doctor      --binding ID [--path DIR]
  pgengram unbind      --binding ID
  pgengram disconnect  --profile ID

Memory (scoped by the binding; run inside the bound checkout):
  pgengram mcp        --stdio --binding ID [--read-only]
  pgengram explore    --binding ID [--for 30m]     read-only viewer on a random loopback port
  pgengram resume     --binding ID [--case ID | --subject KIND:KEY | --query TEXT]
  pgengram search     --binding ID --query TEXT [--kind K] [--history]
  pgengram timeline   --binding ID [--case ID | --claim ID]
  pgengram handover   --binding ID --title T --observed O --next-step S [--case ID] [--subject KIND:KEY]
                      [--path P]... [--ruled-out 'EXPLANATION :: REASON']...
  pgengram checkpoint --binding ID --case ID --revision N --kind K --summary S
                      [--reason R] [--next-step S] [--claim ID] [--new-state S]

Automatic capture (records what your coding agents do; see docs/guides/automatic-capture.md):
  pgengram setup       --dsn-file F [--local-only] [--sslrootcert CA] [--workspace-name personal]
                       [--policy personal|restricted] [--agents a,b] [--dry-run] [--yes]
                       one command for one person: prepares the database, creates the workspace and this
                       computer, then asks about each supported agent found here
  pgengram agent issue --workspace ID --device ID --agent claude-code,codex --out FILE   (owner)
  pgengram agent revoke --login NAME                                                    (owner)
  pgengram install     AGENT | --all  [--descriptor FILE] [--local-only] [--dry-run] [--yes]
  pgengram uninstall   AGENT [--dry-run] [--yes] [--keep-credential]
  pgengram doctor      [--agent AGENT]            hooks, credential, queue and last send, per installed agent
  pgengram dashboard   [--open] [--for 8h]        local web page: every recorded project, session, pattern and proposal
  pgengram sessions    [--session ID] [--path DIR]     what was recorded for this folder's project
  pgengram patterns    [--path DIR]                    repeated failures, what fixed them, unfinished edits
  pgengram extract     [--sessions N] | --off | --on   read stopped sessions with your own agent (uses your allowance)
  pgengram proposals   [--accept ID | --reject ID]     review what extraction proposed
  pgengram pause | unpause                             stop or resume recording on this computer
  pgengram exclude add|remove|list [--path DIR | --host GIT-HOST]
  pgengram flush                                       send queued events now
  pgengram project adopt   --workspace ID --project ID [--path DIR] [--device ID]       (owner)
  pgengram events retention --workspace ID --days N  |  events prune --workspace ID     (owner)
  pgengram workspace cross-project --workspace ID --on|--off   let agents list and search every project
                                                       of this personal workspace (owner; off by default)
  Agents: claude-code, codex, antigravity, opencode, grok. Put a file named .pgengram-ignore in a repository to
  leave it out. PGENGRAM_CAPTURE=off switches recording off for one process.

  pgengram version
`

// Run executes one command and returns the process exit code.
func Run(ctx context.Context, arguments []string, environment Environment) int {
	if environment.Logger == nil {
		environment.Logger = logx.NewTo(environment.Stderr)
	}
	pgconnect.ScrubAmbientEnvironment()
	if len(arguments) == 0 {
		fmt.Fprint(environment.Stderr, usageText)
		return 2
	}
	command := &invocation{Environment: environment, ctx: ctx}
	err := command.dispatch(arguments)
	if err == nil {
		return 0
	}
	var usage *usageError
	if errors.As(err, &usage) || errors.Is(err, flag.ErrHelp) {
		logx.Failure(environment.Logger, "command_usage_invalid", err, "Run `pgengram help` for the command list and flags.", "command", loggableCommandName(arguments[0]))
		return 2
	}
	code, message, fixSuggestion := describe(err)
	environment.Logger.Error("command_failed", "command", loggableCommandName(arguments[0]), "error_code", code, "error", message, "fix_suggestion", fixSuggestion)
	return 1
}

func describe(err error) (code, message, fixSuggestion string) {
	switch {
	case errors.Is(err, binding.ErrCheckoutMismatch):
		return "checkout_mismatch", err.Error(), "Run the command inside the bound checkout, or create a binding for this checkout with `pgengram bind`."
	case errors.Is(err, binding.ErrNotFound):
		return "not_found", err.Error(), "Run `pgengram status` to list bindings, or `pgengram connect` then `pgengram bind`."
	case errors.Is(err, credstore.ErrNotFound):
		return "credential_missing", "the credential for this binding is not in the credential store", "Import the device descriptor again with `pgengram connect`, then `pgengram bind`."
	case errors.Is(err, credstore.ErrUnavailable):
		return "credential_store_unavailable", err.Error(), "Unlock the OS credential manager. For a local-only development database you may set " + credstore.ProviderEnvironmentVariable + "=file:/absolute/private/dir explicitly."
	case errors.Is(err, pgconnect.ErrInsecureConnection):
		return "insecure_connection", err.Error(), "Use a complete postgres:// URL with sslmode=verify-full. sslmode=disable is accepted only for loopback with --local-only."
	case errors.Is(err, runtime.ErrCredentialUnusable):
		return "credential_unusable", err.Error(), "Store remote credentials in the OS credential manager."
	case errors.Is(err, migrate.ErrInstallerCapability):
		return "installer_capability", err.Error(), "Connect as the database owner role with CREATEROLE (no superuser needed) and CREATE on the database."
	case errors.Is(err, migrate.ErrMissingMigration):
		return "schema_incomplete", err.Error(), "Nothing was changed. Do not apply the missing migration now: a later one may have replaced part of it. Restore a backup from before the later one was applied, then apply every migration in order."
	case errors.Is(err, migrate.ErrSchemaMismatch):
		return "schema_mismatch", err.Error(), "Do not edit applied migrations. Use a pgengram version that matches this database."
	}
	if code := pgengram.ErrorCode(err); code != "memory_unavailable" || errors.Is(err, pgengram.ErrDatabaseUnavailable) {
		return mcpserver.Describe(err)
	}
	return "failed", err.Error(), "Check the command's flags with `pgengram help`; run `pgengram doctor --binding ID` for connection problems."
}

type invocation struct {
	Environment
	ctx context.Context
	// lines reads standard input line by line. One reader is shared, because
	// a buffered reader takes more than the line it returns.
	lines *bufio.Reader
}

// readInputLine returns the next line of standard input.
func (c *invocation) readInputLine() (string, error) {
	if c.lines == nil {
		c.lines = bufio.NewReader(c.Stdin)
	}
	return c.lines.ReadString('\n')
}

func (c *invocation) dispatch(arguments []string) error {
	name, rest := arguments[0], arguments[1:]
	sub := func() (string, []string, error) {
		if len(rest) == 0 {
			return "", nil, usagef("%s needs a subcommand", name)
		}
		return rest[0], rest[1:], nil
	}
	switch name {
	case "help", "-h", "--help":
		fmt.Fprint(c.Stdout, usageText)
		return nil
	case "version":
		return c.emit(map[string]any{"version": Version, "schema_version": pgengram.MaximumSchemaVersion})
	case "init":
		return c.runInit(rest)
	case "workspace", "project", "device", "share", "agent", "events":
		subcommand, subArguments, err := sub()
		if err != nil {
			return err
		}
		if knownCaptureAdminCommands[name+" "+subcommand] {
			return c.runCaptureAdmin(name+" "+subcommand, subArguments)
		}
		// Only a known subcommand becomes part of a name that is printed:
		// a mistyped one may be a pasted secret.
		if !knownAdminCommands[name+" "+subcommand] {
			return usagef("%s: unknown subcommand (not echoed); run `pgengram help`", name)
		}
		return c.runAdmin(name+" "+subcommand, subArguments)
	case "export", "erase":
		return c.runLifecycle(name, rest)
	case "erasure":
		subcommand, subArguments, err := sub()
		if err != nil {
			return err
		}
		if subcommand != "export" && subcommand != "reapply" {
			return usagef("erasure: unknown subcommand (not echoed); run `pgengram help`")
		}
		return c.runLifecycle(name+" "+subcommand, subArguments)
	case "schema":
		subcommand, subArguments, err := sub()
		if err != nil {
			return err
		}
		if subcommand != "export" {
			return usagef("schema: unknown subcommand (not echoed); use export")
		}
		return c.runSchemaExport(subArguments)
	case "record":
		return c.runRecord(rest)
	case "flush":
		return c.runFlush(rest)
	case "notice":
		return c.runNotice(rest)
	case "brief":
		return c.runBrief(rest)
	case "pause", "unpause":
		return c.runPause(name == "pause", rest)
	case "exclude":
		subcommand, subArguments, err := sub()
		if err != nil {
			return err
		}
		if subcommand != "add" && subcommand != "remove" && subcommand != "list" {
			return usagef("exclude: unknown subcommand (not echoed); use add, remove or list")
		}
		return c.runExclude(subcommand, subArguments)
	case "sessions":
		return c.runSessions(rest)
	case "install":
		return c.runInstall(rest)
	case "uninstall":
		return c.runUninstall(rest)
	case "setup":
		return c.runSetup(rest)
	case "extract":
		return c.runExtract(rest)
	case "proposals":
		return c.runProposals(rest)
	case "patterns":
		return c.runPatterns(rest)
	case "connect":
		return c.runConnect(rest)
	case "bind":
		return c.runBind(rest)
	case "unbind":
		return c.runUnbind(rest)
	case "disconnect":
		return c.runDisconnect(rest)
	case "status":
		return c.runStatus(rest)
	case "doctor":
		return c.runDoctor(rest)
	case "mcp":
		return c.runMCP(rest)
	case "explore":
		return c.runExplore(rest)
	case "dashboard":
		return c.runDashboard(rest)
	case "resume", "search", "timeline", "checkpoint", "handover":
		return c.runMemory(name, rest)
	default:
		return usagef("unknown command (not echoed); run `pgengram help`")
	}
}

func (c *invocation) emit(value any) error {
	encoder := json.NewEncoder(c.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func (c *invocation) flagSet(name string) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	return flags
}

func parse(flags *flag.FlagSet, arguments []string) error {
	if err := flags.Parse(arguments); err != nil {
		// The flag package quotes the offending value in its error. A value
		// may be a connection string, so only a known flag name is reported.
		return usagef("%s: %s", flags.Name(), describeFlagError(flags, err))
	}
	if flags.NArg() > 0 {
		// The argument is not echoed: it may be a connection string.
		return usagef("%s: unexpected positional argument (connection strings are never accepted as arguments)", flags.Name())
	}
	return nil
}

// knownCommandNames is every top-level command. Anything else the user typed
// is never written to a log or an error: it may be a pasted secret.
var knownCommandNames = map[string]bool{"help": true, "-h": true, "--help": true, "version": true, "init": true, "workspace": true,
	"project": true, "device": true, "share": true, "connect": true, "bind": true, "unbind": true, "disconnect": true, "status": true,
	"doctor": true, "mcp": true, "explore": true, "dashboard": true, "export": true, "erase": true, "erasure": true, "resume": true, "search": true, "timeline": true, "checkpoint": true, "handover": true,
	"agent": true, "events": true, "record": true, "flush": true, "brief": true, "notice": true, "pause": true, "unpause": true, "exclude": true,
	"sessions": true, "install": true, "uninstall": true, "setup": true, "extract": true, "proposals": true, "patterns": true}

func loggableCommandName(typed string) string {
	if knownCommandNames[typed] {
		return typed
	}
	return "(unknown, not echoed)"
}

// knownAdminCommands lists every owner command that takes a subcommand.
var knownAdminCommands = map[string]bool{
	"device issue":     true,
	"device register":  true,
	"device revoke":    true,
	"project create":   true,
	"share grant":      true,
	"share revoke":     true,
	"workspace create": true,
}

// stringList is a repeatable string flag.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

// Set appends one occurrence of the flag.
func (l *stringList) Set(value string) error {
	*l = append(*l, value)
	return nil
}

// describeFlagError explains a flag parsing failure without repeating any
// text the caller typed, other than the name of a flag this command defines.
func describeFlagError(flags *flag.FlagSet, parseError error) string {
	if errors.Is(parseError, flag.ErrHelp) {
		return "run `pgengram help` for usage"
	}
	message := parseError.Error()
	knownFlagName := ""
	flags.VisitAll(func(defined *flag.Flag) {
		if strings.HasSuffix(message, " -"+defined.Name) || strings.Contains(message, " -"+defined.Name+": ") {
			if len(defined.Name) > len(knownFlagName) {
				knownFlagName = defined.Name
			}
		}
	})
	switch {
	case knownFlagName != "" && strings.HasPrefix(message, "flag needs an argument"):
		return "--" + knownFlagName + " needs a value"
	case knownFlagName != "":
		return "--" + knownFlagName + " was given a value it does not accept (the value is not echoed)"
	default:
		return "unknown flag (not echoed; connection strings are never accepted as arguments)"
	}
}

// ---------------------------------------------------------------------------
// Secret input
// ---------------------------------------------------------------------------

type secretSource struct {
	filePath  string
	fromStdin bool
	localOnly bool
	// rootCertificate, when set, is the CA file used to verify the server on
	// the administrative connection too.
	rootCertificate string
}

func (s *secretSource) register(flags *flag.FlagSet) {
	flags.StringVar(&s.filePath, "dsn-file", "", "private (0600) file holding the administrative connection URL")
	flags.BoolVar(&s.fromStdin, "dsn-stdin", false, "read the administrative connection URL from standard input")
	flags.BoolVar(&s.localOnly, "local-only", false, "allow sslmode=disable for a loopback database")
}

func readPrivateFile(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("cannot read the file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("the secret file must be a regular file, not a link")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", errors.New("the secret file must be private; run chmod 600 on it")
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("cannot read the file: %w", err)
	}
	return strings.TrimSpace(string(contents)), nil
}

func (c *invocation) readAdminURL(source *secretSource) (string, error) {
	switch {
	case source.filePath != "" && source.fromStdin:
		return "", usagef("give only one of --dsn-file and --dsn-stdin")
	case source.filePath != "":
		return readPrivateFile(source.filePath)
	case source.fromStdin:
		line, err := c.readInputLine()
		if err != nil && line == "" {
			return "", errors.New("no connection URL on standard input")
		}
		return strings.TrimSpace(line), nil
	}
	if file, isFile := c.Stdin.(*os.File); isFile && term.IsTerminal(int(file.Fd())) {
		fmt.Fprint(c.Stderr, "Administrative connection URL (input hidden): ")
		secret, err := term.ReadPassword(int(file.Fd()))
		fmt.Fprintln(c.Stderr)
		if err != nil {
			return "", errors.New("could not read from the terminal")
		}
		return strings.TrimSpace(string(secret)), nil
	}
	return "", usagef("give the administrative connection URL with --dsn-file or --dsn-stdin; it is never read from arguments or the environment")
}

func (c *invocation) openAdmin(source *secretSource) (*pgx.Conn, string, error) {
	adminURL, err := c.readAdminURL(source)
	if err != nil {
		return nil, "", err
	}
	if strengthened, changed := pgconnect.RequireFullVerification(adminURL); changed {
		adminURL = strengthened
		c.Logger.Info("tls_verification_strengthened", "tls", "verify-full",
			"reason", "the URL asked for a weaker check; a remote database is always fully verified")
	}
	if source.rootCertificate != "" {
		parsed, err := url.Parse(adminURL)
		if err != nil {
			return nil, "", pgconnect.ErrInsecureConnection
		}
		query := parsed.Query()
		query.Set("sslrootcert", source.rootCertificate)
		parsed.RawQuery = query.Encode()
		adminURL = parsed.String()
	}
	connection, target, err := pgconnect.OpenInstallerConnection(c.ctx, adminURL, pgconnect.Options{AllowLoopbackWithoutTLS: source.localOnly})
	if err != nil {
		return nil, "", err
	}
	c.Logger.Info("admin_connection_opened", "host_class", target.HostClass, "tls", target.TLS)
	return connection, adminURL, nil
}

// ---------------------------------------------------------------------------
// Owner commands
// ---------------------------------------------------------------------------

func (c *invocation) runInit(arguments []string) error {
	flags := c.flagSet("init")
	source := &secretSource{}
	source.register(flags)
	mode := flags.String("mode", "standard", "standard or strict")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	if *mode != "standard" && *mode != "strict" {
		return usagef("--mode must be standard or strict")
	}
	connection, _, err := c.openAdmin(source)
	if err != nil {
		return err
	}
	defer connection.Close(c.ctx)
	migrationSet, err := migrate.Load(migrations.Files)
	if err != nil {
		return err
	}
	c.Logger.Info("schema_install_started", "target_version", migrate.LatestVersion(migrationSet))
	if err := migrate.CheckInstallerCapabilities(c.ctx, connection); err != nil {
		return err
	}
	applied, err := migrate.Apply(c.ctx, connection, migrationSet)
	if err != nil {
		return err
	}
	administrator := admin.New(connection)
	deploymentID, err := administrator.DeploymentID(c.ctx)
	created := false
	if errors.Is(err, pgx.ErrNoRows) {
		deploymentID, err = administrator.InitDeployment(c.ctx, *mode)
		created = true
	}
	if err != nil {
		return fmt.Errorf("initialise deployment: %w", err)
	}
	c.Logger.Info("schema_install_completed", "migrations_applied", len(applied), "deployment_created", created)
	return c.emit(map[string]any{"deployment_id": deploymentID, "deployment_created": created,
		"migrations_applied": applied, "schema_version": migrate.LatestVersion(migrationSet)})
}

// Descriptor is the one-time hand-over of a scoped runtime credential from
// the owner to a device. It contains a secret: keep it private, move it over
// a channel you trust, and let `pgengram connect` delete it.
type Descriptor struct {
	DescriptorVersion int        `json:"descriptor_version"`
	DeploymentID      string     `json:"deployment_id"`
	ProjectID         string     `json:"project_id"`
	LoginName         string     `json:"login_name"`
	ConnectionURL     string     `json:"connection_url"`
	ExpiresAt         *time.Time `json:"expires_at,omitempty"`
}

func parseExpiry(value string) (*time.Time, error) {
	if value == "" {
		return nil, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return nil, usagef("--expires must be a positive duration such as 720h")
	}
	expiresAt := time.Now().Add(duration).UTC()
	return &expiresAt, nil
}

// runtimeURL derives the device's connection URL from the administrative one:
// same database, the scoped login, and no administrative secret.
func runtimeURL(adminURL, loginName, password, hostOverride string) (string, error) {
	parsed, err := url.Parse(adminURL)
	if err != nil {
		return "", errors.New("the administrative URL could not be parsed")
	}
	parsed.User = url.UserPassword(loginName, password)
	if hostOverride != "" {
		overrideHost, _, err := net.SplitHostPort(hostOverride)
		if err != nil {
			return "", usagef("--host must be HOST:PORT")
		}
		parsed.Host = hostOverride
		// A different host is a different trust decision: require full verification
		// against the system roots unless the device supplies its own root.
		// The one exception is another port on this same computer (a local
		// pooler in front of a local database), which keeps the
		// administrative URL's settings; a connection without TLS is still
		// accepted only for loopback and only with --local-only.
		overrideAddress := net.ParseIP(overrideHost)
		overrideIsLoopback := strings.EqualFold(overrideHost, "localhost") || (overrideAddress != nil && overrideAddress.IsLoopback())
		if !overrideIsLoopback {
			parsed.RawQuery = url.Values{"sslmode": {"verify-full"}}.Encode()
		}
	}
	return parsed.String(), nil
}

func (c *invocation) runAdmin(name string, arguments []string) error {
	flags := c.flagSet(name)
	source := &secretSource{}
	source.register(flags)
	workspaceID := flags.String("workspace", "", "workspace id")
	projectID := flags.String("project", "", "project id")
	deviceID := flags.String("device", "", "device id")
	workspaceName := flags.String("name", "", "workspace name")
	policy := flags.String("policy", "", "personal or restricted")
	externalKey := flags.String("key", "", "stable project key")
	title := flags.String("title", "", "project title")
	alias := flags.String("alias", "", "device alias")
	noBorrowedReads := flags.Bool("no-borrowed-reads", false, "this device never reads shared records")
	clientAlias := flags.String("client", "", "agent client alias, e.g. claude-code")
	capabilities := flags.String("capabilities", "read,write", "comma-separated: read, write, verify")
	expires := flags.String("expires", "", "lifetime such as 720h")
	outputPath := flags.String("out", "", "descriptor file to create (0600)")
	hostOverride := flags.String("host", "", "HOST:PORT devices use to reach the database, if different")
	loginName := flags.String("login", "", "runtime login name")
	fromProject := flags.String("from", "", "source project id")
	toProject := flags.String("to", "", "recipient project id")
	contentClass := flags.String("class", "", "content class: fact, preference, decision, hypothesis or procedure")
	shareID := flags.String("share", "", "share id")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	require := func(pairs ...string) error {
		for index := 0; index < len(pairs); index += 2 {
			if pairs[index+1] == "" {
				return usagef("%s: --%s is required", name, pairs[index])
			}
		}
		return nil
	}
	var requirementError error
	switch name {
	case "workspace create":
		requirementError = require("name", *workspaceName, "policy", *policy)
	case "project create":
		requirementError = require("workspace", *workspaceID, "key", *externalKey, "title", *title)
	case "device register":
		requirementError = require("workspace", *workspaceID, "alias", *alias)
	case "device issue":
		requirementError = require("workspace", *workspaceID, "project", *projectID, "device", *deviceID, "client", *clientAlias, "out", *outputPath)
	case "device revoke":
		if *loginName == "" {
			requirementError = require("workspace", *workspaceID, "device", *deviceID)
		}
	case "share grant":
		requirementError = require("workspace", *workspaceID, "from", *fromProject, "to", *toProject, "class", *contentClass)
	case "share revoke":
		requirementError = require("share", *shareID)
	default:
		return usagef("unknown command (not echoed); run `pgengram help`")
	}
	if requirementError != nil {
		return requirementError
	}
	expiresAt, err := parseExpiry(*expires)
	if err != nil {
		return err
	}
	connection, adminURL, err := c.openAdmin(source)
	if err != nil {
		return err
	}
	defer connection.Close(c.ctx)
	administrator := admin.New(connection)
	c.Logger.Info("admin_command_started", "admin_command", name)
	switch name {
	case "workspace create":
		identifier, err := administrator.CreateWorkspace(c.ctx, *workspaceName, *policy)
		if err != nil {
			return err
		}
		return c.emit(map[string]any{"workspace_id": identifier, "workspace_policy": *policy})
	case "project create":
		identifier, err := administrator.CreateProject(c.ctx, *workspaceID, *externalKey, *title)
		if err != nil {
			return err
		}
		return c.emit(map[string]any{"project_id": identifier, "workspace_id": *workspaceID})
	case "device register":
		identifier, err := administrator.RegisterDevice(c.ctx, *workspaceID, *alias, !*noBorrowedReads)
		if err != nil {
			return err
		}
		return c.emit(map[string]any{"device_id": identifier, "allows_borrowed_reads": !*noBorrowedReads})
	case "device issue":
		deploymentID, err := administrator.DeploymentID(c.ctx)
		if err != nil {
			return fmt.Errorf("read deployment: %w", err)
		}
		if _, err := os.Lstat(*outputPath); err == nil {
			return usagef("%s already exists; choose a new descriptor path", *outputPath)
		}
		if binding.InsideRepository(c.ctx, filepath.Dir(*outputPath)) {
			return usagef("the descriptor holds a credential and its path is inside a git repository; choose a path outside every checkout")
		}
		issued, err := administrator.IssueDeviceLogin(c.ctx, admin.IssueDeviceLoginParams{WorkspaceID: *workspaceID, ProjectID: *projectID,
			DeviceID: *deviceID, ClientAlias: *clientAlias, Capabilities: splitList(*capabilities), ExpiresAt: expiresAt})
		if err != nil {
			return err
		}
		warnIfPasswordSentInClearText(issued)
		connectionURL, err := runtimeURL(adminURL, issued.LoginName, issued.Password, *hostOverride)
		if err == nil {
			var encoded []byte
			encoded, err = json.MarshalIndent(Descriptor{DescriptorVersion: 1, DeploymentID: deploymentID, ProjectID: *projectID,
				LoginName: issued.LoginName, ConnectionURL: connectionURL, ExpiresAt: expiresAt}, "", "  ")
			if err == nil {
				err = os.WriteFile(*outputPath, append(encoded, '\n'), 0o600)
			}
		}
		if err != nil {
			// Never leave a live login whose secret was lost.
			_, _ = administrator.RevokeDeviceLogin(c.ctx, issued.LoginName)
			return fmt.Errorf("could not write the descriptor; the new login was revoked: %w", err)
		}
		return c.emit(map[string]any{"login_name": issued.LoginName, "descriptor_file": *outputPath, "expires_at": expiresAt,
			"next_step": "Move the descriptor to the device over a trusted channel, then run: pgengram connect --descriptor FILE"})
	case "device revoke":
		var result *admin.RevocationResult
		if *loginName != "" {
			result, err = administrator.RevokeDeviceLogin(c.ctx, *loginName)
		} else {
			result, err = administrator.RevokeDevice(c.ctx, *workspaceID, *deviceID)
		}
		if err != nil {
			return err
		}
		output := map[string]any{"logins_revoked": result.LoginsRevoked, "sessions_terminated": result.SessionsTerminated}
		if result.SessionsTerminated < 0 {
			output["warning"] = "the logins are disabled, but this role cannot terminate live sessions; already-open sessions lose access at their next call"
		}
		return c.emit(output)
	case "share grant":
		identifier, err := administrator.GrantShare(c.ctx, *workspaceID, *fromProject, *toProject, *contentClass, expiresAt)
		if err != nil {
			return err
		}
		return c.emit(map[string]any{"share_id": identifier, "expires_at": expiresAt})
	default: // share revoke
		wasRevoked, err := administrator.RevokeShare(c.ctx, *shareID)
		if err != nil {
			return err
		}
		return c.emit(map[string]any{"revoked": wasRevoked})
	}
}

func splitList(value string) []string {
	var items []string
	for _, item := range strings.Split(value, ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			items = append(items, trimmed)
		}
	}
	return items
}

// ---------------------------------------------------------------------------
// Device commands
// ---------------------------------------------------------------------------

func (c *invocation) openStore() (*binding.Store, error) {
	directory, err := binding.DefaultDirectory()
	if err != nil {
		return nil, err
	}
	return binding.OpenStore(c.ctx, directory)
}

func (c *invocation) runConnect(arguments []string) error {
	flags := c.flagSet("connect")
	descriptorPath := flags.String("descriptor", "", "device descriptor file from `pgengram device issue`")
	localOnly := flags.Bool("local-only", false, "accept a loopback database without TLS")
	rootCertificate := flags.String("sslrootcert", "", "CA certificate file used to verify the server")
	keepDescriptor := flags.Bool("keep-descriptor", false, "do not delete the descriptor after import")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	if *descriptorPath == "" {
		return usagef("connect: --descriptor is required")
	}
	contents, err := readPrivateFile(*descriptorPath)
	if err != nil {
		return err
	}
	descriptor := Descriptor{}
	decoder := json.NewDecoder(strings.NewReader(contents))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&descriptor); err != nil || descriptor.DescriptorVersion != 1 {
		return errors.New("this is not a pgengram device descriptor (version 1)")
	}
	connectionURL := descriptor.ConnectionURL
	if *rootCertificate != "" {
		parsed, err := url.Parse(connectionURL)
		if err != nil {
			return pgconnect.ErrInsecureConnection
		}
		query := parsed.Query()
		query.Set("sslrootcert", *rootCertificate)
		parsed.RawQuery = query.Encode()
		connectionURL = parsed.String()
	}
	options := pgconnect.Options{AllowLoopbackWithoutTLS: *localOnly}
	target, err := pgconnect.Inspect(connectionURL, options)
	if err != nil {
		return err
	}
	credentials, err := credstore.Open(os.Getenv(credstore.ProviderEnvironmentVariable))
	if err != nil {
		return err
	}
	if credentials.LocalOnly() && target.HostClass != "loopback" {
		return fmt.Errorf("%w: the file provider is local-only and may not hold a credential for a remote database", runtime.ErrCredentialUnusable)
	}
	store, err := c.openStore()
	if err != nil {
		return err
	}
	c.Logger.Info("device_connect_started", "host_class", target.HostClass, "tls", target.TLS, "credential_provider", credentials.Name())
	pool, _, err := pgconnect.OpenRuntimePool(c.ctx, connectionURL, options)
	if err != nil {
		return err
	}
	defer pool.Close()
	client, err := pgengram.New(pool, pgengram.Binding{DeploymentID: descriptor.DeploymentID, ProjectID: descriptor.ProjectID})
	if err != nil {
		return err
	}
	identity, err := client.WhoAmI(c.ctx)
	if err != nil {
		return err
	}
	profile := &binding.Profile{ProfileID: binding.NewIdentifier(), DeploymentID: identity.DeploymentID, WorkspaceID: identity.WorkspaceID,
		WorkspacePolicy: identity.WorkspacePolicy, ProjectID: identity.ProjectID, ProjectTitle: identity.ProjectTitle,
		PrincipalAlias: identity.PrincipalAlias, CredentialProvider: credentials.Name(), CredentialHandle: binding.NewIdentifier(),
		LocalOnly: target.TLS == "disable", ImportedAt: time.Now().UTC()}
	if err := credentials.Put(profile.CredentialHandle, connectionURL); err != nil {
		return err
	}
	if err := store.SaveProfile(profile); err != nil {
		_ = credentials.Delete(profile.CredentialHandle)
		return err
	}
	descriptorDeleted := false
	if !*keepDescriptor {
		descriptorDeleted = os.Remove(*descriptorPath) == nil
	}
	c.Logger.Info("device_connect_completed", "profile_id", profile.ProfileID, "descriptor_deleted", descriptorDeleted)
	return c.emit(map[string]any{"profile_id": profile.ProfileID, "project_title": profile.ProjectTitle, "project_id": profile.ProjectID,
		"workspace_policy": profile.WorkspacePolicy, "capabilities": identity.Capabilities, "read_only": identity.ReadOnly,
		"borrowed_reads_enabled": identity.BorrowedReadsEnabled, "credential_provider": credentials.Name(),
		"descriptor_deleted": descriptorDeleted, "next_step": "In the project's checkout run: pgengram bind --profile " + profile.ProfileID})
}

func (c *invocation) runBind(arguments []string) error {
	flags := c.flagSet("bind")
	profileID := flags.String("profile", "", "profile id from `pgengram connect`")
	path := flags.String("path", "", "checkout to bind (default: current directory)")
	allowWorktree := flags.Bool("allow-worktree", false, "approve binding a linked git worktree")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	if *profileID == "" {
		return usagef("bind: --profile is required")
	}
	store, err := c.openStore()
	if err != nil {
		return err
	}
	profile, err := store.LoadProfile(*profileID)
	if err != nil {
		return err
	}
	directory, err := workingDirectory(*path)
	if err != nil {
		return err
	}
	created, err := store.Bind(c.ctx, directory, profile, binding.BindOptions{AllowLinkedWorktree: *allowWorktree})
	if err != nil {
		return err
	}
	c.Logger.Info("checkout_bound", "binding_id", created.BindingID, "profile_id", profile.ProfileID)
	return c.emit(map[string]any{"binding_id": created.BindingID, "checkout": created.CanonicalPath, "project_title": profile.ProjectTitle,
		"project_id": profile.ProjectID, "mcp_command": []string{"pgengram", "mcp", "--stdio", "--binding", created.BindingID}})
}

func workingDirectory(path string) (string, error) {
	if path != "" {
		return path, nil
	}
	return os.Getwd()
}

func (c *invocation) runUnbind(arguments []string) error {
	flags := c.flagSet("unbind")
	bindingID := flags.String("binding", "", "binding id")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	store, err := c.openStore()
	if err != nil {
		return err
	}
	if err := store.DeleteBinding(*bindingID); err != nil {
		return err
	}
	return c.emit(map[string]any{"unbound": *bindingID})
}

func (c *invocation) runDisconnect(arguments []string) error {
	flags := c.flagSet("disconnect")
	profileID := flags.String("profile", "", "profile id")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	store, err := c.openStore()
	if err != nil {
		return err
	}
	profile, err := store.LoadProfile(*profileID)
	if err != nil {
		return err
	}
	bindings, err := store.ListBindings()
	if err != nil {
		return err
	}
	var removedBindings []string
	for _, bound := range bindings {
		if bound.ProfileID == profile.ProfileID {
			if err := store.DeleteBinding(bound.BindingID); err == nil {
				removedBindings = append(removedBindings, bound.BindingID)
			}
		}
	}
	credentialDeleted := false
	if credentials, err := credstore.Open(profile.CredentialProvider); err == nil {
		credentialDeleted = credentials.Delete(profile.CredentialHandle) == nil
	}
	if err := store.DeleteProfile(profile.ProfileID); err != nil {
		return err
	}
	return c.emit(map[string]any{"profile_removed": profile.ProfileID, "bindings_removed": removedBindings, "credential_deleted": credentialDeleted,
		"note": "The database login still exists until the owner runs `pgengram device revoke`."})
}

func (c *invocation) runStatus(arguments []string) error {
	flags := c.flagSet("status")
	path := flags.String("path", "", "directory to check (default: current directory)")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	store, err := c.openStore()
	if err != nil {
		return err
	}
	directory, err := workingDirectory(*path)
	if err != nil {
		return err
	}
	bindings, err := store.ListBindings()
	if err != nil {
		return err
	}
	type bindingStatus struct {
		BindingID       string `json:"binding_id"`
		Checkout        string `json:"checkout"`
		ProjectID       string `json:"project_id"`
		WorkspacePolicy string `json:"workspace_policy"`
		ActiveHere      bool   `json:"active_here"`
	}
	statuses := []bindingStatus{}
	activeBinding := ""
	for _, bound := range bindings {
		isActive := bound.ValidateCheckout(c.ctx, directory) == nil
		if isActive {
			activeBinding = bound.BindingID
		}
		statuses = append(statuses, bindingStatus{bound.BindingID, bound.CanonicalPath, bound.ProjectID, bound.WorkspacePolicy, isActive})
	}
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].Checkout < statuses[j].Checkout })
	profiles, _ := store.ListProfiles()
	type profileStatus struct {
		ProfileID    string `json:"profile_id"`
		ProjectTitle string `json:"project_title"`
		ProjectID    string `json:"project_id"`
	}
	profileStatuses := []profileStatus{}
	for _, profile := range profiles {
		profileStatuses = append(profileStatuses, profileStatus{profile.ProfileID, profile.ProjectTitle, profile.ProjectID})
	}
	return c.emit(map[string]any{"directory_binding": activeBinding, "bindings": statuses, "profiles": profileStatuses,
		"config_directory": store.Directory()})
}

type doctorCheck struct {
	Name          string `json:"name"`
	Passed        bool   `json:"passed"`
	Detail        string `json:"detail,omitempty"`
	FixSuggestion string `json:"fix_suggestion,omitempty"`
}

func (c *invocation) runDoctor(arguments []string) error {
	flags := c.flagSet("doctor")
	bindingID := flags.String("binding", "", "binding id")
	path := flags.String("path", "", "directory to check (default: current directory)")
	agentKind := flags.String("agent", "", "check one installed agent (default without --binding: all)")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	if *bindingID == "" {
		return c.agentDoctor(*agentKind)
	}
	directory, err := workingDirectory(*path)
	if err != nil {
		return err
	}
	var checks []doctorCheck
	record := func(name string, err error) bool {
		check := doctorCheck{Name: name, Passed: err == nil}
		if err != nil {
			_, check.Detail, check.FixSuggestion = describe(err)
		}
		checks = append(checks, check)
		return err == nil
	}
	finish := func() error {
		healthy := true
		for _, check := range checks {
			healthy = healthy && check.Passed
		}
		if err := c.emit(map[string]any{"healthy": healthy, "checks": checks}); err != nil {
			return err
		}
		if !healthy {
			return errors.New("doctor found a problem; see the failed check")
		}
		return nil
	}
	store, err := c.openStore()
	if !record("configuration_directory_private", err) {
		return finish()
	}
	bound, err := store.LoadBinding(*bindingID)
	if !record("binding_present", err) {
		return finish()
	}
	if !record("checkout_matches_binding", bound.ValidateCheckout(c.ctx, directory)) {
		return finish()
	}
	credentials, err := credstore.Open(bound.CredentialProvider)
	var connectionURL string
	if err == nil {
		connectionURL, err = credentials.Get(bound.CredentialHandle)
	}
	if !record("credential_available", err) {
		return finish()
	}
	_, err = pgconnect.Inspect(connectionURL, pgconnect.Options{AllowLoopbackWithoutTLS: bound.LocalOnly})
	if !record("connection_policy", err) {
		return finish()
	}
	configDirectory, _ := binding.DefaultDirectory()
	session, err := runtime.Open(c.ctx, configDirectory, *bindingID, directory)
	if !record("database_identity_handshake", err) {
		return finish()
	}
	defer session.Close()
	checks = append(checks, doctorCheck{Name: "schema_version_supported", Passed: true,
		Detail: fmt.Sprintf("schema %d; project %q; capabilities %s", session.Identity.SchemaVersion, session.Identity.ProjectTitle, strings.Join(session.Identity.Capabilities, ","))})
	return finish()
}

// ---------------------------------------------------------------------------
// Memory commands
// ---------------------------------------------------------------------------

func (c *invocation) openSession(bindingID string) (*runtime.Session, error) {
	if bindingID == "" {
		return nil, usagef("--binding is required")
	}
	configDirectory, err := binding.DefaultDirectory()
	if err != nil {
		return nil, err
	}
	directory, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return runtime.Open(c.ctx, configDirectory, bindingID, directory)
}

func (c *invocation) runMCP(arguments []string) error {
	flags := c.flagSet("mcp")
	useStdio := flags.Bool("stdio", false, "serve over standard input and output")
	bindingID := flags.String("binding", "", "binding id")
	readOnly := flags.Bool("read-only", false, "withhold every write tool")
	automatic := flags.Bool("auto", false, "choose the project from the working directory with an installed agent credential")
	agentKind := flags.String("agent", "", "with --auto: the installed agent kind")
	_ = flags.String("managed-by", "", "marker used by `pgengram install`")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	if !*useStdio {
		return usagef("mcp: only --stdio is supported")
	}
	if *automatic {
		if *bindingID != "" {
			return usagef("mcp: give --auto or --binding, not both")
		}
		return c.runAutomaticMCP(*agentKind, *readOnly)
	}
	session, err := c.openSession(*bindingID)
	if err != nil {
		return err
	}
	defer session.Close()
	isReadOnly := *readOnly || session.Identity.ReadOnly
	c.Logger.Info("mcp_server_started", "binding_id", session.Binding.BindingID, "project_id", session.Identity.ProjectID,
		"read_only", isReadOnly, "host_class", session.Target.HostClass)
	server := mcpserver.New(mcpserver.Options{Client: session.Client, Guard: session.Revalidate,
		CheckoutDirectory: session.Binding.CanonicalPath, ReadOnly: isReadOnly, Logger: c.Logger, Version: Version})
	// Standard output carries the protocol only.
	err = server.Run(c.ctx, &mcp.StdioTransport{})
	c.Logger.Info("mcp_server_stopped")
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) && !strings.Contains(err.Error(), "closed") {
		return err
	}
	return nil
}

func (c *invocation) runMemory(name string, arguments []string) error {
	flags := c.flagSet(name)
	bindingID := flags.String("binding", "", "binding id")
	caseID := flags.String("case", "", "case id")
	claimID := flags.String("claim", "", "claim id")
	subject := flags.String("subject", "", "exact subject as KIND:KEY")
	query := flags.String("query", "", "text or exact identifier")
	kind := flags.String("kind", "", "claim kind (search) or event kind (checkpoint)")
	includeHistory := flags.Bool("history", false, "include ruled-out, superseded and withdrawn claims")
	limit := flags.Int("limit", 0, "maximum results")
	revision := flags.Int("revision", -1, "the case revision you last read")
	summary := flags.String("summary", "", "event summary")
	reason := flags.String("reason", "", "reason")
	nextStep := flags.String("next-step", "", "the single next action")
	newState := flags.String("new-state", "", "resolved, abandoned, open or monitoring")
	requestID := flags.String("request-id", "", "reuse a request id to retry a write safely")
	title := flags.String("title", "", "handover: short title for a new case")
	observed := flags.String("observed", "", "handover: what you tried and what you observed")
	var paths, ruledOut stringList
	flags.Var(&paths, "path", "handover: repository path the next step depends on (repeatable)")
	flags.Var(&ruledOut, "ruled-out", "handover: an eliminated explanation as 'EXPLANATION :: REASON' (repeatable)")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	if name == "checkpoint" && (*caseID == "" || *revision < 0 || *kind == "") {
		return usagef("checkpoint: --case, --revision and --kind are required")
	}
	var ruledOutInputs []pgengram.RuledOutInput
	if name == "handover" {
		if *observed == "" || *nextStep == "" || (*title == "" && *caseID == "") {
			return usagef("handover: --observed and --next-step are required, with --title for new work or --case to continue")
		}
		for _, item := range ruledOut {
			// " :: " with spaces: a bare "::" is part of a test id such as file.py::test.
			explanation, ruledOutReason, found := strings.Cut(item, " :: ")
			if !found || strings.TrimSpace(explanation) == "" || strings.TrimSpace(ruledOutReason) == "" {
				return usagef("handover: each --ruled-out must be 'EXPLANATION :: REASON'")
			}
			ruledOutInputs = append(ruledOutInputs, pgengram.RuledOutInput{Explanation: strings.TrimSpace(explanation), Reason: strings.TrimSpace(ruledOutReason)})
		}
	}
	if name == "search" && *query == "" {
		return usagef("search: --query is required")
	}
	var subjectReference *pgengram.SubjectRef
	if *subject != "" {
		subjectKind, subjectKey, found := strings.Cut(*subject, ":")
		if !found || subjectKind == "" || subjectKey == "" {
			return usagef("--subject must be KIND:KEY")
		}
		subjectReference = &pgengram.SubjectRef{Kind: subjectKind, Key: subjectKey}
	}
	session, err := c.openSession(*bindingID)
	if err != nil {
		return err
	}
	defer session.Close()
	c.Logger.Info("memory_command_started", "memory_command", name, "binding_id", session.Binding.BindingID)
	var output any
	switch name {
	case "resume":
		output, err = resume.WithCheckout(c.ctx, session.Client, session.Checkout,
			pgengram.ResumeWorkInput{CaseID: *caseID, Subject: subjectReference, Query: *query})
	case "search":
		output, err = session.Client.SearchMemory(c.ctx, pgengram.SearchMemoryInput{Query: *query, Kind: *kind, IncludeHistory: *includeHistory, Limit: *limit})
	case "timeline":
		output, err = session.Client.GetTimeline(c.ctx, pgengram.TimelineInput{CaseID: *caseID, ClaimID: *claimID, Limit: *limit})
	case "handover":
		if session.Identity.ReadOnly {
			return pgengram.ErrForbidden
		}
		provenance := &pgengram.Provenance{Paths: paths}
		if commit, branch, headErr := session.Checkout.Head(c.ctx); headErr == nil {
			provenance.SourceCommit, provenance.SourceBranch = commit, branch
		}
		handoverReceipt, handoverErr := session.Client.LeaveHandover(c.ctx, pgengram.HandoverInput{RequestID: *requestID, CaseID: *caseID, Title: *title,
			Subject: subjectReference, Observed: *observed, NextStep: *nextStep, RuledOut: ruledOutInputs, Provenance: provenance})
		if handoverErr != nil && handoverReceipt != nil && handoverReceipt.CaseID != "" {
			// Partly saved: print the receipt so the case id and request id are not lost, then fail.
			if emitErr := c.emit(handoverReceipt); emitErr != nil {
				return emitErr
			}
			return handoverErr
		}
		output, err = handoverReceipt, handoverErr
	case "checkpoint":
		if session.Identity.ReadOnly {
			return pgengram.ErrForbidden
		}
		if *requestID == "" {
			*requestID = newUUID()
		}
		provenance := &pgengram.Provenance{}
		if commit, branch, headErr := session.Checkout.Head(c.ctx); headErr == nil {
			provenance.SourceCommit, provenance.SourceBranch = commit, branch
		}
		output, err = session.Client.Checkpoint(c.ctx, pgengram.CheckpointInput{CaseID: *caseID, RequestID: *requestID, ExpectedRevision: *revision,
			Event:      pgengram.CheckpointEvent{Kind: *kind, Summary: *summary, Reason: *reason, NextStep: *nextStep, NewState: *newState, ClaimID: *claimID},
			Provenance: provenance})
	}
	if err != nil {
		return err
	}
	return c.emit(output)
}
