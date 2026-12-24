package pgengram_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/philmcc/pgengram/internal/admin"
	"github.com/philmcc/pgengram/internal/migrate"
	"github.com/philmcc/pgengram/internal/testpg"
	"github.com/philmcc/pgengram/migrations"
)

// guideBlock returns the one code block of the guide that contains the text,
// so that the tests run what the guide says.
func guideBlock(t testing.TB, containing string) (block string) {
	t.Helper()
	guide, err := os.ReadFile("docs/guides/host-applications.md")
	if err != nil {
		t.Fatal(err)
	}
	for index, part := range strings.Split(string(guide), "```") {
		if index%2 == 0 || !strings.Contains(part, containing) {
			continue
		}
		if block != "" {
			t.Fatalf("the guide has two blocks with %q", containing)
		}
		_, block, _ = strings.Cut(part, "\n")
	}
	if block == "" {
		t.Fatalf("the guide has no block with %q", containing)
	}
	return block
}

// scriptInContainer runs a shell script inside the server's container, in the
// directory that holds pgengram-schema.
func scriptInContainer(cluster testpg.ClusterInfo, script string, environment ...string) (output string, err error) {
	arguments := []string{"exec", "-i", "-w", "/tmp"}
	for _, variable := range environment {
		arguments = append(arguments, "-e", variable)
	}
	command := exec.Command("docker", append(arguments, cluster.Name, "bash", "-s")...)
	command.Stdin = strings.NewReader(script)
	contents, err := command.CombinedOutput()
	return string(contents), err
}

func mustRunScript(t testing.TB, cluster testpg.ClusterInfo, script string, environment ...string) {
	t.Helper()
	if output, err := scriptInContainer(cluster, script, environment...); err != nil {
		t.Fatalf("%v: %s\n%s", err, script, output)
	}
}

// schemaLoop is the guide's loop for the files of this major.
func schemaLoop(t testing.TB, serverMajor int) string {
	t.Helper()
	if serverMajor < 16 {
		return guideBlock(t, "for file in pgengram-schema/[0-9]*.pg14.sql")
	}
	return guideBlock(t, "for file in pgengram-schema/[0-9]*.sql")
}

func containerDSN(userName, databaseName string) string {
	return "DATABASE=host=127.0.0.1 user=" + userName + " dbname=" + databaseName
}

func mustConnect(t testing.TB, ctx context.Context, dsn string) *pgx.Conn {
	t.Helper()
	connection, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close(context.WithoutCancel(ctx)) })
	return connection
}

func mustExecAll(t testing.TB, ctx context.Context, connection *pgx.Conn, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		if _, err := connection.PgConn().Exec(ctx, statement).ReadAll(); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

// mustRemoveAsTheGuideSays removes pgengram and then its roles, as the
// installing role, and checks that nothing is left.
func mustRemoveAsTheGuideSays(t testing.TB, ctx context.Context, installer *pgx.Conn) {
	t.Helper()
	mustExecAll(t, ctx, installer, guideBlock(t, "DROP SCHEMA engram_host"), guideBlock(t, "DROP ROLE pgengram_"))
	var remaining int
	if err := installer.QueryRow(ctx, `SELECT (SELECT count(*) FROM pg_namespace WHERE nspname LIKE 'engram%')
		+ (SELECT count(*) FROM pg_default_acl) + (SELECT count(*) FROM pg_roles WHERE rolname LIKE 'pgengram\_%')`).Scan(&remaining); err != nil || remaining != 0 {
		t.Errorf("want no schema, default privilege or role left, got %d err=%v", remaining, err)
	}
}

// A database installed on PostgreSQL 14 moves to a new server of the major
// under test, with the steps of the guide. It stays for a host application
// only: the functions that issue logins came from the files for 14 and would
// leave out the options that keep a login from using SET ROLE.
func TestADatabaseMovedFromPostgreSQL14StaysInHostMode(t *testing.T) {
	ctx := testContext(t)
	targetMajor := testpg.Clusters(t, 1)[0].Major
	source, target := testpg.StartServer(t, "source", 14), testpg.StartServer(t, "target", targetMajor)
	schemaDirectory := testpg.MustExportFiles(t)
	for _, server := range []testpg.ClusterInfo{source, target} {
		if output, err := exec.Command("docker", "cp", schemaDirectory, server.Name+":/tmp/pgengram-schema").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
	}
	const installerName, hostName, databaseName = "app_installer", "app_memory", "app"
	createInstaller := []string{"CREATE ROLE " + installerName + " LOGIN CREATEROLE PASSWORD '" + source.Password + "'", "CREATE DATABASE " + databaseName + " OWNER " + installerName}

	// Install on 14 and write as the host application.
	mustExecAll(t, ctx, mustConnect(t, ctx, source.DSN(source.User, source.Password, "postgres", "disable")), createInstaller...)
	if output, err := scriptInContainer(source, schemaLoop(t, 14), containerDSN(installerName, "missing")); err == nil {
		t.Errorf("the guide's loop must fail when psql fails: %s", output)
	}
	mustRunScript(t, source, schemaLoop(t, 14), containerDSN(installerName, databaseName))
	sourceInstaller := mustConnect(t, ctx, source.DSN(installerName, source.Password, databaseName, "disable"))
	mustExecAll(t, ctx, sourceInstaller, strings.ReplaceAll(guideBlock(t, "CREATE ROLE app_memory"), "'...'", "'"+source.Password+"'"))
	sourcePool := testpg.OpenPool(t, source.DSN(hostName, source.Password, databaseName, "disable"))
	if _, err := ensureWorkspace(ctx, sourcePool, "team", "Team"); err != nil {
		t.Fatal(err)
	}
	title := canary("moved")
	opened, _ := mustHostCall(t, ctx, sourcePool, "team", "ann", "open_case", fields{"request_id": newRequestID(), "title": title})
	sourcePool.Close()

	// Move. The new server gets the roles with their passwords.
	mustRunScript(t, target, "set -e\n"+guideBlock(t, "pg_dumpall"), "PGPASSWORD="+source.Password,
		"OLD_SERVER=host="+testpg.ContainerAddress(t, source)+" user=postgres dbname=postgres", "NEW_SERVER=host=127.0.0.1 user=postgres dbname=postgres", "DATABASE_NAME="+databaseName)
	targetAdmin := mustConnect(t, ctx, target.DSN(target.User, source.Password, databaseName, "disable"))
	if targetMajor >= 16 {
		mustExecAll(t, ctx, targetAdmin, strings.ReplaceAll(guideBlock(t, "WITH ADMIN TRUE"), "app_installer", installerName))
	}

	// The host application goes on.
	targetPool := testpg.OpenPool(t, target.DSN(hostName, source.Password, databaseName, "disable"))
	if _, output := mustHostCall(t, ctx, targetPool, "team", "ann", "get_case", fields{"case_id": opened["case_id"]}); !strings.Contains(output, title) {
		t.Errorf("the case is missing after the move: %s", output)
	}
	second, _ := mustHostCall(t, ctx, targetPool, "team", "bob", "open_case", fields{"request_id": newRequestID(), "title": "Second"})
	if _, err := hostErase(ctx, targetPool, "team", "case", second["case_id"]); err != nil {
		t.Errorf("erase after the move: %v", err)
	}
	if lines, err := hostExport(ctx, targetPool, "team"); err != nil || !strings.Contains(strings.Join(lines, "\n"), title) {
		t.Errorf("export after the move: err=%v %v", err, lines)
	}

	// Device and agent logins stay refused, for a superuser and for the installer.
	installerPool := testpg.OpenPool(t, target.DSN(installerName, source.Password, databaseName, "disable"))
	adminPool := testpg.OpenPool(t, target.DSN(target.User, source.Password, databaseName, "disable"))
	for issuerName, pool := range map[string]*pgxpool.Pool{"superuser": adminPool, "installer": installerPool} {
		deployment := &testpg.Deployment{Cluster: target, DatabaseName: databaseName, AdminPool: pool, Administrator: admin.New(pool)}
		workspaceID := deployment.MustWorkspace(t, "personal")
		scope := deployment.MustProject(t, workspaceID, "p", "P")
		deviceID := deployment.MustDevice(t, workspaceID, "laptop", true)
		assertLoginsAreRefused(t, ctx, deployment, scope, deviceID, issuerName)
	}

	// The installing role applies the next file of a later version, with a role
	// grant as 013 has one.
	next := migrate.Migration{Version: len(loadedMigrations(t)) + 1, Name: "next", Checksum: "next", SQL: `
DO $$ BEGIN EXECUTE format('GRANT pgengram_host TO %I WITH SET TRUE, INHERIT TRUE', current_user); END $$;
SET LOCAL ROLE pgengram_owner;
CREATE TABLE engram.next_probe (probe integer);
RESET ROLE;
`}
	rendered, err := migrate.Render(next, targetMajor)
	if err != nil {
		t.Fatal(err)
	}
	targetInstaller := mustConnect(t, ctx, target.DSN(installerName, source.Password, databaseName, "disable"))
	if err := pgx.BeginFunc(ctx, targetInstaller, func(tx pgx.Tx) error {
		_, err := tx.Conn().PgConn().Exec(ctx, rendered).ReadAll()
		return err
	}); err != nil {
		t.Errorf("the installing role cannot apply a later file after the move: %v", err)
	}

	// Remove it on both servers, then install anew where the roles are gone.
	targetPool.Close()
	installerPool.Close()
	mustRemoveAsTheGuideSays(t, ctx, sourceInstaller)
	mustRemoveAsTheGuideSays(t, ctx, targetInstaller)
	mustRunScript(t, target, schemaLoop(t, targetMajor), containerDSN(installerName, databaseName))
	mustRemoveAsTheGuideSays(t, ctx, targetInstaller)
}

func loadedMigrations(t testing.TB) []migrate.Migration {
	t.Helper()
	migrationSet, err := migrate.Load(migrations.Files)
	if err != nil {
		t.Fatal(err)
	}
	return migrationSet
}

// assertLoginsAreRefused issues a device login and an agent login and wants
// PE006 and no login role left behind.
func assertLoginsAreRefused(t testing.TB, ctx context.Context, deployment *testpg.Deployment, scope testpg.Scope, deviceID, description string) {
	t.Helper()
	countLogins := func() int {
		return adminCount(t, ctx, deployment, `SELECT count(*) FROM pg_roles WHERE rolname ~ '^pg[ea]_[0-9a-f]+$'`)
	}
	for name, issue := range map[string]func() error{
		"issue_device_login": func() error {
			_, err := deployment.Administrator.IssueDeviceLogin(ctx, admin.IssueDeviceLoginParams{WorkspaceID: scope.WorkspaceID, ProjectID: scope.ProjectID,
				DeviceID: deviceID, ClientAlias: "claude-code", Capabilities: []string{"read"}})
			return err
		},
		"issue_agent_login": func() error {
			_, err := deployment.Administrator.IssueAgentLogin(ctx, adminAgentParams(scope.WorkspaceID, deviceID))
			return err
		},
	} {
		wantMessage := "SET ROLE"
		if deployment.Cluster.Major < 16 {
			wantMessage = "needs PostgreSQL 16 or newer"
		}
		before, err := countLogins(), issue()
		var refused *pgconn.PgError
		if !errors.As(err, &refused) || refused.Code != "PE006" || !strings.Contains(refused.Message, wantMessage) {
			t.Errorf("%s, %s: want PE006 with %q, got %v", name, description, wantMessage, err)
		}
		if countLogins() != before {
			t.Errorf("%s, %s: a login was left behind", name, description)
		}
	}
}

// From PostgreSQL 16 on, the guard looks at the membership that was granted,
// whatever the issuing function looks like.
func TestALoginIsRefusedUnlessItInheritsAndCannotSetRole(t *testing.T) {
	ctx := testContext(t)
	deployment := testpg.NewDeployment(t, testpg.Clusters(t, 1)[0], "standard")
	workspaceID := deployment.MustWorkspace(t, "personal")
	scope := deployment.MustProject(t, workspaceID, "p", "P")
	deviceID := deployment.MustDevice(t, workspaceID, "laptop", true)
	if !deployment.Cluster.SupportsDeviceLogins() {
		assertLoginsAreRefused(t, ctx, deployment, scope, deviceID, "from the files")
		return
	}
	const safeOptions = " WITH INHERIT TRUE, SET FALSE"
	rows, err := deployment.AdminPool.Query(ctx, `SELECT pg_get_functiondef(p.oid) FROM pg_proc p
		WHERE p.pronamespace = 'engram_admin'::regnamespace AND p.proname IN ('issue_device_login', 'issue_agent_login')`)
	if err != nil {
		t.Fatal(err)
	}
	definitions, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(definitions) != 2 {
		t.Fatalf("want two issuing functions, got %d err=%v", len(definitions), err)
	}
	for _, options := range []string{"", " WITH INHERIT TRUE, SET TRUE", " WITH INHERIT FALSE, SET FALSE", " WITH INHERIT TRUE, SET FALSE, ADMIN TRUE"} {
		for _, definition := range definitions {
			if !strings.Contains(definition, safeOptions) {
				t.Fatal("control: the issuing function no longer grants with the safe options")
			}
			mustAdminExec(t, ctx, deployment, strings.Replace(definition, safeOptions, options, 1))
		}
		assertLoginsAreRefused(t, ctx, deployment, scope, deviceID, fmt.Sprintf("granted%q", options))
	}
	mustAdminExec(t, ctx, deployment, definitions...)
	deployment.MustLogin(t, scope, deviceID, "claude-code")
	deployment.MustAgentLogin(t, workspaceID, deviceID, "claude-code")
}

// psqlFile applies a rendered file with psql as the administrator.
func psqlFile(cluster testpg.ClusterInfo, databaseName, contents string, options ...string) (output string, err error) {
	command := exec.Command("docker", append(append([]string{"exec", "-i", cluster.Name, "psql", "-q", "-U", cluster.User, "-d", databaseName}, options...), "-f", "-")...)
	command.Stdin = strings.NewReader(contents)
	combined, err := command.CombinedOutput()
	return string(combined), err
}

func TestAFileForAnotherServerVersionChangesNothing(t *testing.T) {
	ctx := testContext(t)
	cluster := testpg.Clusters(t, 1)[0]
	databaseName, adminDSN := testpg.NewDatabase(t, cluster)
	connection := mustConnect(t, ctx, adminDSN)
	otherMajor, want := 16, "PostgreSQL 16 or newer"
	if cluster.Major >= 16 {
		otherMajor, want = 14, "PostgreSQL 14 and 15"
	}
	for _, migration := range loadedMigrations(t) {
		rendered, err := migrate.Render(migration, otherMajor)
		if err != nil {
			t.Fatal(err)
		}
		if output, err := psqlFile(cluster, databaseName, rendered, "-v", "ON_ERROR_STOP=1", "--single-transaction"); err == nil || !strings.Contains(output, want) {
			t.Errorf("%03d: want a refusal that names %s, got err=%v %s", migration.Version, want, err, output)
		}
	}
	var schemaCount int
	if err := connection.QueryRow(ctx, `SELECT count(*) FROM pg_namespace WHERE nspname LIKE 'engram%'`).Scan(&schemaCount); err != nil || schemaCount != 0 {
		t.Errorf("want nothing created, got %d schemas err=%v", schemaCount, err)
	}
}

// Outside a transaction SET LOCAL ROLE does nothing, and an administrator would
// end up owning functions that run with their owner's rights.
func TestAFileAppliedWithoutATransactionChangesNothing(t *testing.T) {
	ctx := testContext(t)
	cluster := testpg.Clusters(t, 1)[0]
	migrationSet := loadedMigrations(t)

	// A first install.
	emptyName, emptyDSN := testpg.NewDatabase(t, cluster)
	first, err := migrate.Render(migrationSet[0], cluster.Major)
	if err != nil {
		t.Fatal(err)
	}
	if output, err := psqlFile(cluster, emptyName, first, "-v", "ON_ERROR_STOP=1"); err == nil || !strings.Contains(output, "--single-transaction") {
		t.Errorf("want an error that names --single-transaction, got err=%v %s", err, output)
	}
	var schemaCount int
	empty := mustConnect(t, ctx, emptyDSN)
	if err := empty.QueryRow(ctx, `SELECT count(*) FROM pg_namespace WHERE nspname LIKE 'engram%'`).Scan(&schemaCount); err != nil || schemaCount != 0 {
		t.Errorf("want nothing created, got %d schemas err=%v", schemaCount, err)
	}

	// An upgrade keeps the schema and the records as they were.
	deployment, hostPool := newHostDatabase(t, ctx, "team")
	mustHostCall(t, ctx, hostPool, "team", "ann", "open_case", fields{"request_id": newRequestID(), "title": "Case"})
	next, err := migrate.Render(migrate.Migration{Version: len(migrationSet) + 1, Name: "next", Checksum: "next",
		SQL: "SET LOCAL ROLE pgengram_owner;\nCREATE FUNCTION engram.next_probe() RETURNS integer LANGUAGE sql AS 'SELECT 1';\nRESET ROLE;\n"}, cluster.Major)
	if err != nil {
		t.Fatal(err)
	}
	before := schemaRights(t, ctx, deployment.AdminDSN)
	output, err := psqlFile(cluster, deployment.DatabaseName, next, "-v", "ON_ERROR_STOP=1")
	if err == nil || !strings.Contains(output, "--single-transaction") {
		t.Errorf("upgrade: want an error that names --single-transaction, got err=%v %s", err, output)
	}
	if strings.Contains(strings.ToLower(output), "drop") {
		t.Errorf("a failed upgrade must never advise dropping anything: %s", output)
	}
	if !slices.Equal(before, schemaRights(t, ctx, deployment.AdminDSN)) {
		t.Error("the refused upgrade changed the schema")
	}
	if cases := adminCount(t, ctx, deployment, `SELECT count(*) FROM engram.work_case`); cases != 1 {
		t.Errorf("want the case to be there, got %d", cases)
	}

	// Without ON_ERROR_STOP psql goes on after the refusal, and the check at
	// the end keeps such a file out of the ledger.
	if output, _ := psqlFile(cluster, deployment.DatabaseName, next); strings.Contains(strings.ToLower(output), "drop") {
		t.Errorf("a failed upgrade must never advise dropping anything: %s", output)
	}
	if recorded := adminCount(t, ctx, deployment, `SELECT count(*) FROM engram.schema_migration WHERE migration_name = 'next'`); recorded != 0 {
		t.Error("a file applied without a transaction was recorded")
	}
}

// applyRendered applies one rendered file in a transaction of its own.
func applyRendered(t testing.TB, ctx context.Context, connection *pgx.Conn, migration migrate.Migration, serverMajor int) error {
	t.Helper()
	rendered, err := migrate.Render(migration, serverMajor)
	if err != nil {
		t.Fatal(err)
	}
	return pgx.BeginFunc(ctx, connection, func(tx pgx.Tx) error {
		_, err := tx.Conn().PgConn().Exec(ctx, rendered).ReadAll()
		return err
	})
}

func TestAFileAppliedOutOfOrderChangesNothing(t *testing.T) {
	ctx := testContext(t)
	cluster := testpg.Clusters(t, 1)[0]
	_, adminDSN := testpg.NewDatabase(t, cluster)
	connection := mustConnect(t, ctx, adminDSN)
	migrationSet := loadedMigrations(t)
	refuse := func(version int, want string) {
		t.Helper()
		if err := applyRendered(t, ctx, connection, migrationSet[version-1], cluster.Major); err == nil || !strings.Contains(err.Error(), want) || isSQLState(err, "PE008") {
			t.Errorf("%03d: want a refusal with %q, got %v", version, want, err)
		}
	}
	refuse(2, "in order")
	for _, migration := range migrationSet[:10] {
		if err := applyRendered(t, ctx, connection, migration, cluster.Major); err != nil {
			t.Fatalf("%03d: %v", migration.Version, err)
		}
	}
	before := schemaRights(t, ctx, adminDSN)
	refuse(12, "in order")
	refuse(13, "in order")
	// A gap left by files from before this check, below and at the version.
	mustExecAll(t, ctx, connection, `DELETE FROM engram.schema_migration WHERE migration_version = 5`)
	refuse(5, "in order")
	refuse(11, "in order")
	mustExecAll(t, ctx, connection, `INSERT INTO engram.schema_migration VALUES (5, '`+migrationSet[4].Name+`', '`+migrationSet[4].Checksum+`')`)
	// A recorded version with other contents is not "already applied".
	changed := migrationSet[9]
	changed.Checksum = "changed"
	if err := applyRendered(t, ctx, connection, changed, cluster.Major); err == nil || isSQLState(err, "PE008") {
		t.Errorf("010 with another checksum: want an error other than PE008, got %v", err)
	}
	if err := applyRendered(t, ctx, connection, migrationSet[9], cluster.Major); !isSQLState(err, "PE008") {
		t.Errorf("010 again: want PE008, got %v", err)
	}
	if lines := differences(before, schemaRights(t, ctx, adminDSN)); len(lines) != 0 {
		t.Errorf("a refused file changed the schema: %v", lines)
	}
	// An empty ledger is what an aborted first install without a transaction leaves.
	mustExecAll(t, ctx, connection, `DELETE FROM engram.schema_migration`)
	refuse(1, "in order")
}

// Two processes run the guide's loop at once, and one of them again later.
func TestTwoInstallationsAtOnceBothSucceed(t *testing.T) {
	for _, isolationLevel := range []string{"read committed", "repeatable read"} {
		t.Run(isolationLevel+" by default", func(t *testing.T) { installTwiceAtOnce(t, isolationLevel) })
	}
}

func installTwiceAtOnce(t *testing.T, isolationLevel string) {
	ctx := testContext(t)
	cluster := testpg.Clusters(t, 3)[2]
	databaseName, adminDSN := testpg.NewDatabase(t, cluster)
	mustExecAll(t, ctx, mustConnect(t, ctx, adminDSN), "ALTER DATABASE "+databaseName+" SET default_transaction_isolation = '"+isolationLevel+"'")
	directory := "/tmp/" + databaseName
	mustRunScript(t, cluster, "mkdir "+directory)
	t.Cleanup(func() { mustRunScript(t, cluster, "rm -r "+directory) })
	if output, err := exec.Command("docker", "cp", testpg.MustExportFiles(t), cluster.Name+":"+directory+"/pgengram-schema").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	loop := "cd " + directory + "\n" + schemaLoop(t, cluster.Major)
	database := containerDSN(testpg.InstallerLoginName, databaseName)
	assertInstalled := func() {
		t.Helper()
		var versions int
		if err := mustConnect(t, ctx, adminDSN).QueryRow(ctx, `SELECT count(*) FROM engram.schema_migration`).Scan(&versions); err != nil || versions != len(loadedMigrations(t)) {
			t.Errorf("want %d versions, got %d err=%v", len(loadedMigrations(t)), versions, err)
		}
	}
	testpg.AsInstaller(t, cluster, databaseName, func(string) {
		type result struct {
			output string
			err    error
		}
		results := make(chan result, 2)
		for range 2 {
			go func() {
				output, err := scriptInContainer(cluster, loop, database)
				results <- result{output, err}
			}()
		}
		for range 2 {
			if installed := <-results; installed.err != nil {
				t.Errorf("%v: %s", installed.err, installed.output)
			}
		}
		assertInstalled()
		mustRunScript(t, cluster, loop, database)
		assertInstalled()
	})

	// The lock is the Go installer's, and lock_timeout limits the wait for it.
	holder := mustConnect(t, ctx, adminDSN)
	mustExecAll(t, ctx, holder, `SELECT pg_advisory_lock(8099553979705483629)`)
	if output, err := scriptInContainer(cluster, loop, database, "PGOPTIONS=-c lock_timeout=300ms"); err == nil || !strings.Contains(output, "55P03") {
		t.Errorf("want a lock timeout while the lock is held, got err=%v %s", err, output)
	}
}
