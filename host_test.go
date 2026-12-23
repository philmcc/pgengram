package pgengram_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/philmcc/pgengram/internal/testpg"
	"github.com/philmcc/pgengram/migrations"
)

// ensureWorkspace calls engram_host.ensure_workspace as the host application.
func ensureWorkspace(ctx context.Context, hostPool *pgxpool.Pool, workspaceKey, workspaceTitle any) (workspaceID string, err error) {
	err = hostPool.QueryRow(ctx, `SELECT engram_host.ensure_workspace($1::text, $2::text)::text`, workspaceKey, workspaceTitle).Scan(&workspaceID)
	return workspaceID, err
}

// adminCount returns one number read as the cluster administrator.
func adminCount(t testing.TB, ctx context.Context, deployment *testpg.Deployment, query string, args ...any) int {
	t.Helper()
	var count int
	if err := deployment.AdminPool.QueryRow(ctx, query, args...).Scan(&count); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return count
}

func TestEnsureWorkspaceIsIdempotentAndCreatesADeploymentOnce(t *testing.T) {
	deployment := testpg.NewMigratedDatabase(t, testpg.Clusters(t, 1)[0])
	ctx := testContext(t)
	hostPool := deployment.MustHostLogin(t)

	firstID, err := ensureWorkspace(ctx, hostPool, "team-1", "Team")
	if err != nil {
		t.Fatalf("first call: %v", err)
	}
	if repeatedID, err := ensureWorkspace(ctx, hostPool, "team-1", "Team, renamed"); err != nil || repeatedID != firstID {
		t.Fatalf("repeat call: want %s, got %s err=%v", firstID, repeatedID, err)
	}
	// A title is a label: another key with the same one, at its full length, is another workspace.
	longTitle := strings.Repeat("é", 300)
	secondID, err := ensureWorkspace(ctx, hostPool, "team-2", longTitle)
	if err != nil || secondID == firstID {
		t.Fatalf("second key: got %s err=%v", secondID, err)
	}
	if thirdID, err := ensureWorkspace(ctx, hostPool, "team-3", longTitle); err != nil || thirdID == secondID {
		t.Fatalf("third key with the same title: got %s err=%v", thirdID, err)
	}

	if deployments := adminCount(t, ctx, deployment, `SELECT count(*) FROM engram.deployment WHERE deployment_mode = 'standard'`); deployments != 1 {
		t.Errorf("want one standard deployment, got %d", deployments)
	}
	for _, table := range []string{"workspace", "project", "device", "host_workspace"} {
		if rows := adminCount(t, ctx, deployment, `SELECT count(*) FROM engram.`+table); rows != 3 {
			t.Errorf("want one %s per key (3), got %d", table, rows)
		}
	}
	if complete := adminCount(t, ctx, deployment, `
		SELECT count(*) FROM engram.host_workspace hw
		  JOIN engram.workspace ws ON ws.workspace_id = hw.workspace_id AND ws.workspace_policy = 'restricted'
		  JOIN engram.project pr ON pr.workspace_id = hw.workspace_id AND pr.project_id = hw.project_id
		  JOIN engram.device dv ON dv.workspace_id = hw.workspace_id AND dv.device_id = hw.device_id
		 WHERE hw.workspace_key = 'team-1' AND hw.workspace_id = $1::uuid AND pr.project_title = 'Team'`, firstID); complete != 1 {
		t.Error("the first key must name a restricted workspace with its own project and device")
	}
}

func TestEnsureWorkspaceReusesAnExistingDeployment(t *testing.T) {
	deployment := testpg.NewDeployment(t, testpg.Clusters(t, 1)[0], "strict")
	ctx := testContext(t)
	if _, err := ensureWorkspace(ctx, deployment.MustHostLogin(t), "team", "Team"); err != nil {
		t.Fatal(err)
	}
	if unchanged := adminCount(t, ctx, deployment, `SELECT count(*) FROM engram.deployment WHERE deployment_id = $1::uuid AND deployment_mode = 'strict'`,
		deployment.DeploymentID); unchanged != 1 {
		t.Error("the existing deployment must be kept")
	}
}

func TestTwoConcurrentEnsureWorkspaceCallsCreateOneWorkspace(t *testing.T) {
	deployment := testpg.NewMigratedDatabase(t, testpg.Clusters(t, 1)[0])
	ctx := testContext(t)
	const callerCount = 10
	poolConfig := deployment.MustHostLogin(t).Config()
	poolConfig.MaxConns = callerCount
	hostPool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hostPool.Close)

	type outcome struct {
		workspaceID string
		err         error
	}
	// Every caller has its connection before any of them calls.
	connections := make([]*pgxpool.Conn, callerCount)
	for index := range connections {
		if connections[index], err = hostPool.Acquire(ctx); err != nil {
			t.Fatal(err)
		}
		defer connections[index].Release()
	}
	start, outcomes := make(chan struct{}), make(chan outcome, callerCount)
	for _, connection := range connections {
		go func() {
			<-start
			var result outcome
			result.err = connection.QueryRow(ctx, `SELECT engram_host.ensure_workspace('team', 'Team')::text`).Scan(&result.workspaceID)
			outcomes <- result
		}()
	}
	close(start)
	distinctIDs := map[string]bool{}
	for range callerCount {
		result := <-outcomes
		if result.err != nil {
			t.Errorf("concurrent call: %v", result.err)
		}
		distinctIDs[result.workspaceID] = true
	}
	if len(distinctIDs) != 1 {
		t.Errorf("want one id for every caller, got %v", distinctIDs)
	}
	for _, table := range []string{"host_workspace", "workspace", "deployment"} {
		if rows := adminCount(t, ctx, deployment, `SELECT count(*) FROM engram.`+table); rows != 1 {
			t.Errorf("want one row in %s, got %d", table, rows)
		}
	}
}

func TestHostKeysAreExactAndBounded(t *testing.T) {
	deployment := testpg.NewMigratedDatabase(t, testpg.Clusters(t, 1)[0])
	ctx := testContext(t)
	hostPool := deployment.MustHostLogin(t)
	exactKeys := []string{"a@b", "A@b", `o'brien"; --`, " a@b", strings.Repeat("é", 400)}

	workspaceIDs := map[string]bool{}
	for _, key := range exactKeys {
		workspaceID, err := ensureWorkspace(ctx, hostPool, key, "Team")
		if err != nil {
			t.Fatalf("workspace key %.20q: %v", key, err)
		}
		workspaceIDs[workspaceID] = true
		if stored := adminCount(t, ctx, deployment, `SELECT count(*) FROM engram.host_workspace WHERE workspace_key = $1 AND workspace_id = $2::uuid`, key, workspaceID); stored != 1 {
			t.Errorf("workspace key %.20q was not stored exactly", key)
		}
	}
	if len(workspaceIDs) != len(exactKeys) {
		t.Errorf("want %d workspaces, got %d", len(exactKeys), len(workspaceIDs))
	}
	tooLong := strings.Repeat("k", 401)
	for name, input := range map[string][2]any{
		"key of 401 characters": {tooLong, "Team"}, "empty key": {"", "Team"}, "null key": {nil, "Team"},
		"title of 301 characters": {"new", strings.Repeat("t", 301)}, "empty title": {"new", ""}, "null title": {"new", nil},
	} {
		if _, err := ensureWorkspace(ctx, hostPool, input[0], input[1]); !isSQLState(err, "PE006") {
			t.Errorf("%s: want PE006, got %v", name, err)
		}
	}

	// The same rules hold for the keys of people, in the table itself.
	workspaceID, err := ensureWorkspace(ctx, hostPool, "people", "People")
	if err != nil {
		t.Fatal(err)
	}
	addPerson := func(key string) error {
		_, err := deployment.AdminPool.Exec(ctx, `
			WITH person AS (INSERT INTO engram.principal (workspace_id, principal_alias) VALUES ($1::uuid, 'person') RETURNING principal_id)
			INSERT INTO engram.host_principal (workspace_id, principal_key, principal_id) SELECT $1::uuid, $2, principal_id FROM person`, workspaceID, key)
		return err
	}
	for _, key := range exactKeys {
		if err := addPerson(key); err != nil {
			t.Errorf("person key %.20q: %v", key, err)
		}
	}
	if err := addPerson("a@b"); !isSQLState(err, "23505") {
		t.Errorf("a repeated person key: want 23505, got %v", err)
	}
	for _, key := range []string{"", tooLong} {
		if err := addPerson(key); !isSQLState(err, "23514") {
			t.Errorf("person key of %d characters: want 23514, got %v", len(key), err)
		}
	}
}

func TestOnlyTheHostRoleCanCallEngramHost(t *testing.T) {
	deployment := testpg.NewDeployment(t, testpg.Clusters(t, 1)[0], "standard")
	ctx := testContext(t)
	workspaceID := deployment.MustWorkspace(t, "personal")
	scope := deployment.MustProject(t, workspaceID, "p", "P")
	deviceID := deployment.MustDevice(t, workspaceID, "laptop", true)

	// Every function in the schema, called with a NULL for each argument.
	rows, err := deployment.AdminPool.Query(ctx, `
		SELECT format('SELECT engram_host.%I(%s)', p.proname,
		              (SELECT string_agg('NULL::' || format_type(argument.type_oid, NULL), ', ' ORDER BY argument.position)
		                 FROM unnest(p.proargtypes::oid[]) WITH ORDINALITY AS argument(type_oid, position)))
		  FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'engram_host'`)
	if err != nil {
		t.Fatal(err)
	}
	calls, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) == 0 {
		t.Fatal("no functions found in engram_host")
	}
	refusedPools := map[string]*pgxpool.Pool{
		"device login": deployment.MustLogin(t, scope, deviceID, "claude-code", "read", "write", "verify").Pool,
		"agent login":  deployment.MustAgentLogin(t, workspaceID, deviceID, "claude-code").Pool,
		"plain login":  deployment.MustPlainLogin(t),
	}
	hostPool := deployment.MustHostLogin(t)
	for _, call := range calls {
		for loginKind, pool := range refusedPools {
			if _, err := pool.Exec(ctx, call); !isSQLState(err, "42501") {
				t.Errorf("%s as a %s: want 42501, got %v", call, loginKind, err)
			}
		}
		if _, err := hostPool.Exec(ctx, call); isSQLState(err, "42501") {
			t.Errorf("%s as the host login must be permitted, got %v", call, err)
		}
	}
	// The host login has the functions and nothing under them.
	for _, statement := range []string{`SELECT * FROM engram.host_workspace`, `SELECT * FROM engram.host_principal`,
		`SELECT engram_admin.create_workspace('w', 'restricted')`} {
		if _, err := hostPool.Exec(ctx, statement); !isSQLState(err, "42501") {
			t.Errorf("%s as the host login: want 42501, got %v", statement, err)
		}
	}
}

func TestInstallRefusesAHostRoleWithUnsafeAttributes(t *testing.T) {
	deployment := testpg.NewMigratedDatabase(t, testpg.Clusters(t, 1)[0])
	ctx := testContext(t)
	migrationSQL, err := migrations.Files.ReadFile("013_host_application.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, attribute := range []string{"LOGIN", "SUPERUSER", "BYPASSRLS", "CREATEROLE", "CREATEDB", "REPLICATION"} {
		// Roles are shared by the whole server, so the change is never committed.
		err := pgx.BeginFunc(ctx, deployment.AdminPool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "ALTER ROLE pgengram_host "+attribute); err != nil {
				return fmt.Errorf("prepare: %w", err)
			}
			_, err := tx.Conn().PgConn().Exec(ctx, string(migrationSQL)).ReadAll()
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "pgengram_host already exists with unsafe attributes") {
			t.Errorf("%s: want a refusal, got %v", attribute, err)
		}
	}
}
