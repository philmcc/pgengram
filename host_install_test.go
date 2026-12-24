package pgengram_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/philmcc/pgengram/internal/admin"
	"github.com/philmcc/pgengram/internal/cli"
	"github.com/philmcc/pgengram/internal/migrate"
	"github.com/philmcc/pgengram/internal/testpg"
	"github.com/philmcc/pgengram/migrations"
)

// hostTestsWithDeviceLogins lists every part of the host suite that issues a
// device or agent login. PostgreSQL 14 and 15 have none, so these parts, and
// no others, are skipped there.
var hostTestsWithDeviceLogins = []string{
	"TestOnlyTheHostRoleCanCallEngramHost/device_login",
	"TestOnlyTheHostRoleCanCallEngramHost/agent_login",
	"TestUnprivilegedLoginReachesHostCallsOnlyThroughAWrapper/a_device_login_has_two_scopes",
	"TestAgentLoginThroughAWrapperGetsTheHostScopeOnly",
}

// needsDeviceLogins skips a listed part below PostgreSQL 16.
func needsDeviceLogins(t *testing.T) {
	t.Helper()
	cluster := testpg.Clusters(t, 1)[0]
	if !slices.Contains(hostTestsWithDeviceLogins, t.Name()) {
		t.Fatalf("add %q to hostTestsWithDeviceLogins", t.Name())
	}
	if !cluster.SupportsDeviceLogins() {
		t.Skipf("PostgreSQL %d has no device or agent logins; see TestDeviceLoginsAreRefusedOnPostgreSQL14And15", cluster.Major)
	}
}

// exportSchema runs `pgengram schema export`.
func exportSchema(t testing.TB, ctx context.Context, directory string) (exitCode int, output string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	exitCode = cli.Run(ctx, []string{"schema", "export", "--dir", directory}, cli.Environment{Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr})
	return exitCode, stdout.String() + stderr.String()
}

func TestSchemaExportWritesTheFilesOfItsManifest(t *testing.T) {
	ctx := testContext(t)
	directory := filepath.Join(t.TempDir(), "schema")
	if exitCode, output := exportSchema(t, ctx, directory); exitCode != 0 {
		t.Fatalf("export: %d %s", exitCode, output)
	}
	migrationSet, err := migrate.Load(migrations.Files)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(directory, "manifest.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(manifest), "\n"), "\n")
	if len(lines) != len(migrationSet) {
		t.Fatalf("want a line per migration (%d), got %d", len(migrationSet), len(lines))
	}
	for index, migration := range migrationSet {
		columns := strings.Split(lines[index], "\t")
		if len(columns) != 5 || columns[0] != fmt.Sprint(migration.Version) || columns[1] != migration.Name || columns[2] != migration.Checksum {
			t.Fatalf("manifest line %q", lines[index])
		}
		for column, suffix := range map[int]string{3: ".sql", 4: ".pg14.sql"} {
			contents, err := os.ReadFile(filepath.Join(directory, fmt.Sprintf("%03d_%s%s", migration.Version, migration.Name, suffix)))
			if err != nil {
				t.Fatal(err)
			}
			if digest := sha256.Sum256(contents); hex.EncodeToString(digest[:]) != columns[column] {
				t.Errorf("%03d%s does not match its checksum", migration.Version, suffix)
			}
		}
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 2*len(migrationSet)+2 {
		t.Errorf("want two files per migration, the manifest and a README, got %d err=%v", len(entries), err)
	}
	readme, err := os.ReadFile(filepath.Join(directory, "README.md"))
	if err != nil || !strings.Contains(string(readme), "- have INHERIT") {
		t.Errorf("the README must ask for INHERIT: err=%v", err)
	}
	// Files of two versions must never be mixed in one directory.
	if exitCode, output := exportSchema(t, ctx, directory); exitCode != 2 || !strings.Contains(output, "not empty") {
		t.Errorf("a second export into the directory: want a refusal, got %d %s", exitCode, output)
	}
}

// schemaRights describes every pgengram function, table, column right and
// policy with its owner and grants. Roles have the same names in all databases.
func schemaRights(t testing.TB, ctx context.Context, databaseDSN string) []string {
	t.Helper()
	connection, err := pgx.Connect(ctx, databaseDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close(ctx)
	rows, err := connection.Query(ctx, `
		WITH engram_schema AS (SELECT oid, nspname, nspowner, nspacl FROM pg_namespace WHERE nspname LIKE 'engram%')
		SELECT format('schema %s %s %s', nspname, nspowner::regrole, nspacl) FROM engram_schema
		UNION ALL
		SELECT format('function %s %s %s %s %s %s', p.oid::regprocedure, p.proowner::regrole, p.proacl, p.prosecdef, p.proconfig, md5(p.prosrc))
		  FROM pg_proc p JOIN engram_schema n ON n.oid = p.pronamespace
		UNION ALL
		SELECT format('relation %s %s %s %s %s', c.oid::regclass, c.relowner::regrole, c.relacl, c.relrowsecurity, c.relforcerowsecurity)
		  FROM pg_class c JOIN engram_schema n ON n.oid = c.relnamespace
		UNION ALL
		SELECT format('column %s.%s %s %s', c.oid::regclass, a.attname, format_type(a.atttypid, a.atttypmod), a.attacl)
		  FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN engram_schema n ON n.oid = c.relnamespace WHERE a.attnum > 0
		UNION ALL
		SELECT format('policy %s %s %s %s %s %s', p.polrelid::regclass, p.polname, p.polcmd, p.polroles::regrole[], pg_get_expr(p.polqual, p.polrelid), pg_get_expr(p.polwithcheck, p.polrelid)) FROM pg_policy p
		UNION ALL
		SELECT format('trigger %s', pg_get_triggerdef(t.oid)) FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN engram_schema n ON n.oid = c.relnamespace WHERE NOT t.tgisinternal
		UNION ALL
		SELECT format('ledger %s %s %s', migration_version, migration_name, migration_checksum) FROM engram.schema_migration
		ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return lines
}

func TestExportedFilesInstallAndTheGoInstallerAgrees(t *testing.T) {
	ctx := testContext(t)
	directory := filepath.Join(t.TempDir(), "schema")
	if exitCode, output := exportSchema(t, ctx, directory); exitCode != 0 {
		t.Fatalf("export: %d %s", exitCode, output)
	}
	// Nothing but this login creates roles on the third cluster.
	cluster := testpg.Clusters(t, 3)[2]
	databaseName, adminDSN := testpg.NewDatabase(t, cluster)
	testpg.AsInstaller(t, cluster, databaseName, func(string) {
		connection, err := pgx.Connect(ctx, adminDSN)
		if err != nil {
			t.Fatal(err)
		}
		defer connection.Close(ctx)
		if _, err := connection.Exec(ctx, "ALTER DATABASE "+databaseName+" OWNER TO "+testpg.InstallerLoginName); err != nil {
			t.Fatal(err)
		}
	})
	testpg.InstallFromFiles(t, cluster, databaseName, directory)

	installer, err := pgx.Connect(ctx, cluster.DSN(testpg.InstallerLoginName, cluster.Password, databaseName, "disable"))
	if err != nil {
		t.Fatal(err)
	}
	defer installer.Close(ctx)
	migrationSet, err := migrate.Load(migrations.Files)
	if err != nil {
		t.Fatal(err)
	}
	// The query the README gives for upgrades, as the installing role.
	var installedVersion int
	if err := installer.QueryRow(ctx, `SELECT max(migration_version) FROM engram.schema_migration`).Scan(&installedVersion); err != nil || installedVersion != len(migrationSet) {
		t.Errorf("want version %d, got %d err=%v", len(migrationSet), installedVersion, err)
	}
	// The ledger holds the checksums of the originals, on every major.
	if err := migrate.VerifyCurrent(ctx, installer, migrationSet); err != nil {
		t.Errorf("the Go installer does not accept the ledger: %v", err)
	}
	applied, err := migrate.Apply(ctx, installer, migrationSet)
	if !cluster.SupportsDeviceLogins() {
		if !errors.Is(err, migrate.ErrInstallerCapability) {
			t.Errorf("the Go installer must keep refusing PostgreSQL %d, got %v", cluster.Major, err)
		}
	} else if err != nil || len(applied) != 0 {
		t.Errorf("the Go installer must find nothing to do, applied %v err=%v", applied, err)
	}
	// The installing role alone creates the application's login, as the guide
	// says, and does the owner's part of an erasure.
	hostLoginName := "test_login_" + testpg.RandomToken(8)
	for _, statement := range []string{
		"CREATE ROLE " + hostLoginName + " LOGIN INHERIT PASSWORD '" + cluster.Password + "'",
		"GRANT pgengram_host TO " + hostLoginName,
	} {
		if _, err := installer.Exec(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	hostPool := testpg.OpenPool(t, cluster.DSN(hostLoginName, cluster.Password, databaseName, "disable"))
	if _, err := ensureWorkspace(ctx, hostPool, "team", "Team"); err != nil {
		t.Fatal(err)
	}
	opened, _ := mustHostCall(t, ctx, hostPool, "team", "ann", "open_case", fields{"request_id": newRequestID(), "title": "Case"})
	if _, err := hostErase(ctx, hostPool, "team", "case", opened["case_id"]); err != nil {
		t.Fatal(err)
	}
	var entriesReapplied int
	if err := installer.QueryRow(ctx, `SELECT (engram_admin.reapply_erasures(engram_admin.erasure_ledger()) ->> 'entries')::integer`).Scan(&entriesReapplied); err != nil || entriesReapplied != 1 {
		t.Errorf("the installing role must read and apply the ledger: %d entries err=%v", entriesReapplied, err)
	}

	before := schemaRights(t, ctx, adminDSN)
	// A file applied twice fails and changes nothing, also one that only replaces functions.
	for _, migration := range migrationSet {
		rendered, err := migrate.Render(migration, cluster.Major)
		if err != nil {
			t.Fatal(err)
		}
		if err := pgx.BeginFunc(ctx, installer, func(tx pgx.Tx) error {
			_, err := tx.Conn().PgConn().Exec(ctx, rendered).ReadAll()
			return err
		}); err == nil {
			t.Errorf("%03d was applied twice", migration.Version)
		}
	}
	after := schemaRights(t, ctx, adminDSN)
	if !slices.Equal(before, after) {
		t.Error("applying a file again changed the schema")
	}

	if !cluster.SupportsDeviceLogins() {
		return
	}
	// The same installer through the Go code makes the same schema, rights included.
	goDatabaseName, goAdminDSN := testpg.NewDatabase(t, cluster)
	testpg.AsInstaller(t, cluster, goDatabaseName, func(installerDSN string) {
		connection, err := pgx.Connect(ctx, installerDSN)
		if err != nil {
			t.Fatal(err)
		}
		defer connection.Close(ctx)
		if _, err := migrate.Apply(ctx, connection, migrationSet); err != nil {
			t.Fatal(err)
		}
	})
	for _, line := range differences(schemaRights(t, ctx, goAdminDSN), before) {
		t.Errorf("differs between the two installers: %s", line)
	}
}

// Outside a transaction SET LOCAL ROLE does nothing, and an administrator would
// end up owning functions that run with their owner's rights. The first file
// must then stop with an error instead of recording itself.
func TestAnExportedFileAppliedWithoutATransactionIsNotRecorded(t *testing.T) {
	ctx := testContext(t)
	cluster := testpg.Clusters(t, 1)[0]
	databaseName, adminDSN := testpg.NewDatabase(t, cluster)
	migrationSet, err := migrate.Load(migrations.Files)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := migrate.Render(migrationSet[0], cluster.Major)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command("docker", "exec", "-i", cluster.Name, "psql", "-q", "-U", cluster.User, "-d", databaseName, "-v", "ON_ERROR_STOP=1", "-f", "-")
	command.Stdin = strings.NewReader(rendered)
	if output, err := command.CombinedOutput(); err == nil || !strings.Contains(string(output), "--single-transaction") {
		t.Errorf("want an error that names --single-transaction, got err=%v %s", err, output)
	}
	connection, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close(ctx)
	var recorded int
	if err := connection.QueryRow(ctx, `SELECT count(*) FROM engram.schema_migration`).Scan(&recorded); err != nil || recorded != 0 {
		t.Errorf("want nothing recorded, got %d err=%v", recorded, err)
	}
}

// differences returns the lines that only one of the two lists has.
func differences(first, second []string) (lines []string) {
	for _, line := range first {
		if !slices.Contains(second, line) {
			lines = append(lines, "first only: "+line)
		}
	}
	for _, line := range second {
		if !slices.Contains(first, line) {
			lines = append(lines, "second only: "+line)
		}
	}
	return lines
}

// Below PostgreSQL 16 the database of every host test comes from the exported
// files. This checks that, and that the exceptions are as listed.
func TestHostSuiteRunsOnAFileInstall(t *testing.T) {
	ctx := testContext(t)
	deployment, hostPool := newHostDatabase(t, ctx, "team")
	mustHostCall(t, ctx, hostPool, "team", "ann", "open_case", fields{"request_id": newRequestID(), "title": "Case"})
	installedByPlainLogin := adminCount(t, ctx, deployment, `SELECT count(*) FROM pg_auth_members
		WHERE roleid = 'pgengram_owner'::regrole AND member = to_regrole($1)`, testpg.InstallerLoginName)
	if !deployment.Cluster.SupportsDeviceLogins() && installedByPlainLogin != 1 {
		t.Error("the database does not come from the exported files, applied by a login that is not a superuser")
	}
	if deployment.Cluster.Major >= 16 && !deployment.Cluster.SupportsDeviceLogins() {
		t.Error("nothing may be skipped from PostgreSQL 16 on")
	}
	for _, name := range hostTestsWithDeviceLogins {
		testName, _, _ := strings.Cut(name, "/")
		contents, err := os.ReadFile("host_test.go")
		if err != nil || !strings.Contains(string(contents), "func "+testName+"(") {
			t.Errorf("%s is listed but does not exist, err=%v", name, err)
		}
	}
}

func TestTwoDatabasesOnOneServerEachWithPgengram(t *testing.T) {
	ctx := testContext(t)
	cluster := testpg.Clusters(t, 3)[2]
	// Database one is a normal install with a device login. PostgreSQL 14 and
	// 15 have none, so there it is a second host application.
	normalInstall := func() (databaseName string, use func() error) {
		if !cluster.SupportsDeviceLogins() {
			return hostInstall(t, ctx, cluster)
		}
		databaseName, adminDSN := testpg.NewDatabase(t, cluster)
		testpg.AsInstaller(t, cluster, databaseName, func(installerDSN string) {
			connection, err := pgx.Connect(ctx, installerDSN)
			if err != nil {
				t.Fatal(err)
			}
			defer connection.Close(ctx)
			migrationSet, err := migrate.Load(migrations.Files)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := migrate.Apply(ctx, connection, migrationSet); err != nil {
				t.Fatal(err)
			}
		})
		adminPool := testpg.OpenPool(t, adminDSN)
		deployment := &testpg.Deployment{Cluster: cluster, DatabaseName: databaseName, AdminDSN: adminDSN, AdminPool: adminPool, Administrator: admin.New(adminPool)}
		deploymentID, err := deployment.Administrator.InitDeployment(ctx, "standard")
		if err != nil {
			t.Fatal(err)
		}
		deployment.DeploymentID = deploymentID
		workspaceID := deployment.MustWorkspace(t, "personal")
		login := deployment.MustLogin(t, deployment.MustProject(t, workspaceID, "p", "P"), deployment.MustDevice(t, workspaceID, "laptop", true), "claude-code")
		client := clientFor(t, deployment, login)
		return databaseName, func() error {
			title := canary("device")
			opened := mustOpenCase(t, ctx, client, title)
			var output string
			err := login.Pool.QueryRow(ctx, `SELECT engram.get_case($1::uuid, $2::uuid, jsonb_build_object('case_id', $3::text))::text`,
				deployment.DeploymentID, login.Scope.ProjectID, opened.CaseID).Scan(&output)
			if err == nil && !strings.Contains(output, title) {
				err = fmt.Errorf("the case is missing: %s", output)
			}
			return err
		}
	}
	for _, dropped := range []string{"database one", "database two"} {
		t.Run(dropped+" is dropped", func(t *testing.T) {
			databaseOne, useOne := normalInstall()
			databaseTwo, useTwo := hostInstall(t, ctx, cluster)
			for name, use := range map[string]func() error{"database one": useOne, "database two": useTwo} {
				if err := use(); err != nil {
					t.Fatalf("%s, with both present: %v", name, err)
				}
			}
			maintenance, err := pgx.Connect(ctx, cluster.DSN(cluster.User, cluster.Password, "postgres", "disable"))
			if err != nil {
				t.Fatal(err)
			}
			defer maintenance.Close(ctx)
			gone, remainingName, useRemaining := databaseOne, "database two", useTwo
			if dropped == "database two" {
				gone, remainingName, useRemaining = databaseTwo, "database one", useOne
			}
			if _, err := maintenance.Exec(ctx, "DROP DATABASE "+gone+" WITH (FORCE)"); err != nil {
				t.Fatal(err)
			}
			if err := useRemaining(); err != nil {
				t.Errorf("%s, after the other was dropped: %v", remainingName, err)
			}
		})
	}
}

// hostInstall installs from the exported files and returns a write and a read
// by a host application.
func hostInstall(t testing.TB, ctx context.Context, cluster testpg.ClusterInfo) (databaseName string, use func() error) {
	t.Helper()
	databaseName, adminDSN := testpg.NewDatabase(t, cluster)
	testpg.InstallFromFiles(t, cluster, databaseName, testpg.MustExportFiles(t))
	deployment := &testpg.Deployment{Cluster: cluster, DatabaseName: databaseName, AdminDSN: adminDSN, AdminPool: testpg.OpenPool(t, adminDSN)}
	hostPool := deployment.MustHostLogin(t)
	if _, err := ensureWorkspace(ctx, hostPool, "team", "Team"); err != nil {
		t.Fatal(err)
	}
	return databaseName, func() error {
		title := canary("host")
		opened, _, err := hostCall(ctx, hostPool, "team", "ann", "open_case", fields{"request_id": newRequestID(), "title": title})
		if err != nil {
			return err
		}
		_, output, err := hostCall(ctx, hostPool, "team", "ann", "get_case", fields{"case_id": opened["case_id"]})
		if err == nil && !strings.Contains(output, title) {
			err = fmt.Errorf("the case is missing: %s", output)
		}
		return err
	}
}

// guideWrapper returns the wrapper function that the guide gives as an example.
func guideWrapper(t testing.TB) string {
	t.Helper()
	guide, err := os.ReadFile("docs/guides/host-applications.md")
	if err != nil {
		t.Fatal(err)
	}
	_, example, isFound := strings.Cut(string(guide), "```sql\nCREATE FUNCTION app.team_memory(")
	example, _, isClosed := strings.Cut(example, "```")
	if !isFound || !isClosed {
		t.Fatal("the guide has no example of a wrapper")
	}
	return "CREATE FUNCTION app.team_memory(" + example
}

func TestTheWrapperInTheGuideLetsOnlyMembersIn(t *testing.T) {
	ctx := testContext(t)
	deployment, hostPool := newHostDatabase(t, ctx)
	memberPool, otherPool := deployment.MustPlainLogin(t), deployment.MustPlainLogin(t)
	member, other := memberPool.Config().ConnConfig.User, otherPool.Config().ConnConfig.User
	mustAdminExec(t, ctx, deployment, "CREATE SCHEMA app AUTHORIZATION "+hostPool.Config().ConnConfig.User, "GRANT USAGE ON SCHEMA app TO PUBLIC")
	for _, statement := range []string{
		`CREATE TABLE app.team_member (team_id bigint, login_name name, person_key text)`,
		`INSERT INTO app.team_member VALUES (1, '` + member + `', 'ann'), (2, '` + other + `', 'bob')`,
		strings.ReplaceAll(guideWrapper(t), "app_user", member+", "+other),
	} {
		if _, err := hostPool.Exec(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	const openCase = `SELECT app.team_memory($1, 'open_case', jsonb_build_object('request_id', gen_random_uuid(), 'title', $2::text))::text`
	title := canary("wrapper")
	if _, err := memberPool.Exec(ctx, openCase, 1, title); err != nil {
		t.Fatalf("a member: %v", err)
	}
	if _, err := otherPool.Exec(ctx, openCase, 1, "x"); !isSQLState(err, "42501") {
		t.Errorf("somebody else: want 42501, got %v", err)
	}
	for pool, wantTitle := range map[*pgxpool.Pool]bool{memberPool: true, otherPool: false} {
		team := map[bool]int{true: 1, false: 2}[wantTitle]
		var history string
		if err := pool.QueryRow(ctx, `SELECT app.team_memory($1, 'get_timeline', '{}')::text`, team).Scan(&history); err != nil || strings.Contains(history, title) != wantTitle {
			t.Errorf("team %d: want the case to be there: %v, got %s err=%v", team, wantTitle, history, err)
		}
	}
	if _, err := deployment.MustPlainLogin(t).Exec(ctx, openCase, 1, "x"); !isSQLState(err, "42501") {
		t.Errorf("a login without EXECUTE: want 42501, got %v", err)
	}
}

// What the guide says about transactions.
func TestHostTransactionsBehaveAsTheGuideSays(t *testing.T) {
	ctx := testContext(t)
	deployment, hostPool := newHostDatabase(t, ctx, "team")
	for name, race := range map[string]struct{ statement, wantSQLState string }{
		"a workspace": {`SELECT engram_host.ensure_workspace('new', 'New')`, "23505"},
		"a person":    {`SELECT engram_host.call('team', 'ann', 'get_timeline', '{}')`, "40001"},
	} {
		loser, err := hostPool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := loser.Exec(ctx, `SELECT 1 FROM pg_class LIMIT 1`); err != nil {
			t.Fatal(err)
		}
		winner := mustBegin(t, ctx, hostPool)
		if _, err := winner.Exec(ctx, race.statement); err != nil {
			t.Fatal(err)
		}
		loserDone := make(chan error, 1)
		go func() {
			_, err := loser.Exec(ctx, race.statement)
			loserDone <- err
		}()
		mustWaitForLock(t, ctx, deployment, loserDone)
		if err := winner.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-loserDone; !isSQLState(err, race.wantSQLState) {
			t.Errorf("the loser of a race for %s: want %s, got %v", name, race.wantSQLState, err)
		}
		if err := loser.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err := pgx.BeginTxFunc(ctx, hostPool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, race.statement)
			return err
		}); err != nil {
			t.Errorf("trying again for %s: %v", name, err)
		}
	}
	for statement, wantSQLState := range map[string]string{
		`SELECT engram_host.call('team', 'ann', 'get_timeline', '{}')`: "25006",
		`SELECT engram_host.export('team')`:                            "",
	} {
		err := pgx.BeginTxFunc(ctx, hostPool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, statement)
			return err
		})
		if (wantSQLState == "" && err != nil) || (wantSQLState != "" && !isSQLState(err, wantSQLState)) {
			t.Errorf("%s in a read-only transaction: want %q, got %v", statement, wantSQLState, err)
		}
	}
}

func TestDeviceLoginsAreRefusedOnPostgreSQL14And15(t *testing.T) {
	ctx := testContext(t)
	deployment := testpg.NewDeployment(t, testpg.Clusters(t, 1)[0], "standard")
	workspaceID := deployment.MustWorkspace(t, "personal")
	scope := deployment.MustProject(t, workspaceID, "p", "P")
	deviceID := deployment.MustDevice(t, workspaceID, "laptop", true)
	countLogins := func() int {
		return adminCount(t, ctx, deployment, `SELECT count(*) FROM pg_auth_members m JOIN pg_roles r ON r.oid = m.member
			WHERE m.roleid = 'pgengram_runtime'::regrole AND r.rolname ~ '^pg[ea]_[0-9a-f]+$'`)
	}
	for name, issue := range map[string]func() error{
		"issue_device_login": func() error {
			_, err := deployment.Administrator.IssueDeviceLogin(ctx, admin.IssueDeviceLoginParams{WorkspaceID: workspaceID, ProjectID: scope.ProjectID,
				DeviceID: deviceID, ClientAlias: "claude-code", Capabilities: []string{"read"}})
			return err
		},
		"issue_agent_login": func() error {
			_, err := deployment.Administrator.IssueAgentLogin(ctx, adminAgentParams(workspaceID, deviceID))
			return err
		},
	} {
		before, err := countLogins(), issue()
		if deployment.Cluster.SupportsDeviceLogins() {
			if err != nil {
				t.Errorf("%s on PostgreSQL %d must work: %v", name, deployment.Cluster.Major, err)
			}
			continue
		}
		var refused *pgconn.PgError
		if !errors.As(err, &refused) || refused.Code != "PE006" || !strings.Contains(refused.Message, "needs PostgreSQL 16 or newer") {
			t.Errorf("%s: want PE006, got %v", name, err)
		}
		if countLogins() != before {
			t.Errorf("%s was refused and left a login behind", name)
		}
	}
}
