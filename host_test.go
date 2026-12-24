package pgengram_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
	// Without a title it only finds, for a caller that knows the key exists.
	if repeatedID, err := ensureWorkspace(ctx, hostPool, "team-1", nil); err != nil || repeatedID != firstID {
		t.Fatalf("an existing key without a title: want %s, got %s err=%v", firstID, repeatedID, err)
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
	for loginKind, newPool := range map[string]func(t *testing.T) *pgxpool.Pool{
		"device login": func(t *testing.T) *pgxpool.Pool {
			needsDeviceLogins(t)
			return deployment.MustLogin(t, scope, deviceID, "claude-code", "read", "write", "verify").Pool
		},
		"agent login": func(t *testing.T) *pgxpool.Pool {
			needsDeviceLogins(t)
			return deployment.MustAgentLogin(t, workspaceID, deviceID, "claude-code").Pool
		},
		"plain login": func(t *testing.T) *pgxpool.Pool { return deployment.MustPlainLogin(t) },
		"runtime member": func(t *testing.T) *pgxpool.Pool {
			pool := deployment.MustPlainLogin(t)
			mustJoinRuntime(t, ctx, deployment, pool)
			return pool
		},
	} {
		t.Run(loginKind, func(t *testing.T) {
			pool := newPool(t)
			// This login may look into the schema, so the right to execute each
			// function is the only rule left to refuse it.
			mustAdminExec(t, ctx, deployment, "GRANT USAGE ON SCHEMA engram_host TO "+pgx.Identifier{pool.Config().ConnConfig.User}.Sanitize())
			for _, call := range calls {
				if _, err := pool.Exec(ctx, call); !isSQLState(err, "42501") {
					t.Errorf("%s: want 42501, got %v", call, err)
				}
			}
		})
	}
	hostPool := deployment.MustHostLogin(t)
	for _, call := range calls {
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

// rowQuerier is a pool, a connection or a transaction.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type fields map[string]any

// hostCall calls engram_host.call and returns the result, decoded and as text.
func hostCall(ctx context.Context, caller rowQuerier, workspaceKey, principalKey, operation string, input fields) (result fields, resultText string, err error) {
	encodedInput, err := json.Marshal(input)
	if err != nil {
		return nil, "", err
	}
	if err = caller.QueryRow(ctx, `SELECT engram_host.call($1::text, $2::text, $3::text, $4::text::jsonb)::text`,
		workspaceKey, principalKey, operation, string(encodedInput)).Scan(&resultText); err != nil {
		return nil, "", err
	}
	return result, resultText, json.Unmarshal([]byte(resultText), &result)
}

func mustHostCall(t testing.TB, ctx context.Context, caller rowQuerier, workspaceKey, principalKey, operation string, input fields) (fields, string) {
	t.Helper()
	result, resultText, err := hostCall(ctx, caller, workspaceKey, principalKey, operation, input)
	if err != nil {
		t.Fatalf("%s for %s in %s: %v", operation, principalKey, workspaceKey, err)
	}
	return result, resultText
}

// newHostDatabase returns a database, a host login and one workspace per key.
func newHostDatabase(t testing.TB, ctx context.Context, workspaceKeys ...string) (*testpg.Deployment, *pgxpool.Pool) {
	t.Helper()
	deployment := testpg.NewMigratedDatabase(t, testpg.Clusters(t, 1)[0])
	hostPool := deployment.MustHostLogin(t)
	for _, key := range workspaceKeys {
		if _, err := ensureWorkspace(ctx, hostPool, key, "Team"); err != nil {
			t.Fatal(err)
		}
	}
	return deployment, hostPool
}

// mustAdminExec runs statements as the cluster administrator.
func mustAdminExec(t testing.TB, ctx context.Context, deployment *testpg.Deployment, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		if _, err := deployment.AdminPool.Exec(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

// mustJoinRuntime lets the pool's login call the functions of a device login,
// without mapping it to a project.
func mustJoinRuntime(t testing.TB, ctx context.Context, deployment *testpg.Deployment, pool *pgxpool.Pool) {
	t.Helper()
	mustAdminExec(t, ctx, deployment, "GRANT pgengram_runtime TO "+pgx.Identifier{pool.Config().ConnConfig.User}.Sanitize())
}

// mustBegin starts a transaction that is rolled back at cleanup.
func mustBegin(t testing.TB, ctx context.Context, pool *pgxpool.Pool) pgx.Tx {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

// inSavepoint runs one statement in a savepoint, so an error leaves tx usable.
func inSavepoint(ctx context.Context, tx pgx.Tx, statement string, args ...any) error {
	return pgx.BeginFunc(ctx, tx, func(savepoint pgx.Tx) error {
		_, err := savepoint.Exec(ctx, statement, args...)
		return err
	})
}

// directGetCase calls engram.get_case itself, naming the workspace's real
// deployment and project, so that only the missing scope can refuse it.
func directGetCase(t testing.TB, ctx context.Context, deployment *testpg.Deployment, tx pgx.Tx, workspaceKey, caseID string) error {
	t.Helper()
	var deploymentID, projectID string
	if err := deployment.AdminPool.QueryRow(ctx, `SELECT (SELECT deployment_id FROM engram.deployment)::text, project_id::text
		FROM engram.host_workspace WHERE workspace_key = $1`, workspaceKey).Scan(&deploymentID, &projectID); err != nil {
		t.Fatal(err)
	}
	return inSavepoint(ctx, tx, `SELECT engram.get_case($1::uuid, $2::uuid, jsonb_build_object('case_id', $3::text))`, deploymentID, projectID, caseID)
}

func TestHostCallsForTwoWorkspacesAndTwoPeopleStaySeparate(t *testing.T) {
	ctx := testContext(t)
	_, hostPool := newHostDatabase(t, ctx, "team-1", "team-2")
	type side struct{ workspaceKey, personKey, canary, caseID, claimID, evidenceID string }
	sides := []*side{
		{workspaceKey: "team-1", personKey: "ann", canary: canary("one")},
		{workspaceKey: "team-2", personKey: "bob", canary: canary("two")},
	}
	// Both sides share one transaction, as in a host application's batch.
	tx := mustBegin(t, ctx, hostPool)
	for _, own := range sides {
		subject := fields{"kind": "repo", "key": own.canary}
		opened, _ := mustHostCall(t, ctx, tx, own.workspaceKey, own.personKey, "open_case",
			fields{"request_id": newRequestID(), "title": "Same title " + own.canary, "subject": subject})
		own.caseID = opened["case_id"].(string)
		mustHostCall(t, ctx, tx, own.workspaceKey, own.personKey, "checkpoint", fields{"request_id": newRequestID(), "case_id": own.caseID,
			"expected_revision": 1, "event": fields{"kind": "observation", "summary": "Saw " + own.canary}})
		recorded, _ := mustHostCall(t, ctx, tx, own.workspaceKey, own.personKey, "record_claim", fields{"request_id": newRequestID(),
			"subject": subject, "predicate": "is", "kind": "fact", "summary": "Claim " + own.canary, "case_id": own.caseID,
			"evidence": []fields{{"source_type": "report", "external_ref": own.canary}}})
		own.claimID = recorded["claim_id"].(string)
		mustHostCall(t, ctx, tx, own.workspaceKey, own.personKey, "revise_claim", fields{"request_id": newRequestID(),
			"claim_id": own.claimID, "expected_revision": 1, "reason": "Again " + own.canary})
		history, _ := mustHostCall(t, ctx, tx, own.workspaceKey, own.personKey, "get_timeline", fields{"claim_id": own.claimID})
		first := history["entries"].([]any)[0].(map[string]any)["claim"].(map[string]any)
		own.evidenceID = first["evidence"].([]any)[0].(map[string]any)["evidence_id"].(string)
	}

	// Enough rounds for every cached plan inside the functions to be reused.
	for range 8 {
		for index, own := range sides {
			foreign := sides[1-index]
			for operation, input := range map[string]fields{"get_case": {"case_id": own.caseID}, "get_timeline": {}} {
				_, output := mustHostCall(t, ctx, tx, own.workspaceKey, own.personKey, operation, input)
				if !strings.Contains(output, own.canary) || !strings.Contains(output, own.personKey) {
					t.Errorf("%s in %s must return its own records: %s", operation, own.workspaceKey, output)
				}
				for _, secret := range []string{foreign.canary, foreign.personKey, foreign.caseID, foreign.claimID, foreign.evidenceID} {
					if strings.Contains(output, secret) {
						t.Errorf("%s in %s returned %q of the other workspace: %s", operation, own.workspaceKey, secret, output)
					}
				}
			}
		}
	}

	// A foreign id is refused exactly as an id that never existed.
	refusal := func(own *side, operation string, input fields) pgconn.PgError {
		t.Helper()
		var refused *pgconn.PgError
		err := pgx.BeginFunc(ctx, tx, func(savepoint pgx.Tx) error {
			_, _, err := hostCall(ctx, savepoint, own.workspaceKey, own.personKey, operation, input)
			return err
		})
		if !errors.As(err, &refused) || refused.Code != "PE004" {
			t.Fatalf("%s in %s with an id it does not own: want PE004, got %v", operation, own.workspaceKey, err)
		}
		return *refused
	}
	for index, own := range sides {
		foreign := sides[1-index]
		for name, attempt := range map[string]struct {
			operation, foreignID string
			input                func(id string) fields
		}{
			"case read":     {"get_case", foreign.caseID, func(id string) fields { return fields{"case_id": id} }},
			"case history":  {"get_timeline", foreign.caseID, func(id string) fields { return fields{"case_id": id} }},
			"claim history": {"get_timeline", foreign.claimID, func(id string) fields { return fields{"claim_id": id} }},
			"checkpoint": {"checkpoint", foreign.caseID, func(id string) fields {
				return fields{"request_id": newRequestID(), "case_id": id, "expected_revision": 2, "event": fields{"kind": "note", "summary": "x"}}
			}},
			"claim revision": {"revise_claim", foreign.claimID, func(id string) fields {
				return fields{"request_id": newRequestID(), "claim_id": id, "expected_revision": 2, "reason": "x"}
			}},
			"claim in a case": {"record_claim", foreign.caseID, func(id string) fields {
				return fields{"request_id": newRequestID(), "subject": fields{"kind": "k", "key": "k"}, "predicate": "is", "kind": "fact", "summary": "x", "case_id": id}
			}},
			"claim on evidence": {"record_claim", foreign.evidenceID, func(id string) fields {
				return fields{"request_id": newRequestID(), "subject": fields{"kind": "k", "key": "k"}, "predicate": "is", "kind": "fact", "summary": "x", "evidence": []string{id}}
			}},
		} {
			// PostgreSQL words the context of a session's first refusal differently,
			// whatever the id, so both compared refusals follow another one.
			refusal(own, attempt.operation, attempt.input(newRequestID()))
			withForeignID := refusal(own, attempt.operation, attempt.input(attempt.foreignID))
			withRandomID := refusal(own, attempt.operation, attempt.input(newRequestID()))
			if withForeignID != withRandomID {
				t.Errorf("%s in %s tells a foreign id from a random one:\n%+v\n%+v", name, own.workspaceKey, withForeignID, withRandomID)
			}
		}
		// The other workspace's person is a new person here, and sees this workspace only.
		_, output := mustHostCall(t, ctx, tx, own.workspaceKey, foreign.personKey, "get_timeline", fields{})
		if !strings.Contains(output, own.canary) || strings.Contains(output, foreign.canary) {
			t.Errorf("%s in %s must see that workspace only: %s", foreign.personKey, own.workspaceKey, output)
		}
	}
	if err := inSavepoint(ctx, tx, `SELECT engram_host.call('team-3', 'ann', 'get_timeline', '{}')`); !isSQLState(err, "PE004") {
		t.Errorf("unknown workspace key: want PE004, got %v", err)
	}
}

func TestHostCallRecordsTheStatedPersonAsActor(t *testing.T) {
	ctx := testContext(t)
	deployment, hostPool := newHostDatabase(t, ctx, "team")
	// Two keys that differ only past the length of a displayed name.
	longKey := strings.Repeat("é", 399)
	personA, personB := longKey+"a", longKey+"b"

	opened, _ := mustHostCall(t, ctx, hostPool, "team", personA, "open_case", fields{"request_id": newRequestID(), "title": "Shared case"})
	caseID := opened["case_id"].(string)
	mustHostCall(t, ctx, hostPool, "team", personB, "checkpoint", fields{"request_id": newRequestID(), "case_id": caseID,
		"expected_revision": 1, "event": fields{"kind": "note", "summary": "From B"}})
	mustHostCall(t, ctx, hostPool, "team", "carol", "checkpoint", fields{"request_id": newRequestID(), "case_id": caseID,
		"expected_revision": 2, "event": fields{"kind": "note", "summary": "From C"}})

	read, output := mustHostCall(t, ctx, hostPool, "team", personA, "get_case", fields{"case_id": caseID})
	events := read["events"].([]any)
	if len(events) != 3 {
		t.Fatalf("want 3 events: %s", output)
	}
	actors := make([]string, len(events))
	for index, event := range events {
		actors[index] = event.(map[string]any)["actor"].(string)
	}
	if actors[0] == actors[1] || actors[2] != "carol" || read["case"].(map[string]any)["owner"] != actors[0] {
		t.Errorf("each event must name its own person, got %q", actors)
	}
	for sequence, personKey := range []string{personA, personB, "carol"} {
		if matching := adminCount(t, ctx, deployment, `
			SELECT count(*) FROM engram.case_event ce JOIN engram.host_principal hp ON hp.principal_id = ce.actor_principal_id
			  JOIN engram.principal pn ON pn.principal_id = ce.actor_principal_id
			 WHERE ce.case_id = $1::uuid AND ce.seq = $2 AND hp.principal_key = $3 AND pn.principal_alias = $4`,
			caseID, sequence+1, personKey, actors[sequence]); matching != 1 {
			t.Errorf("event %d is not recorded for its person", sequence+1)
		}
	}
	if people := adminCount(t, ctx, deployment, `SELECT count(*) FROM engram.principal`); people != 3 {
		t.Errorf("want 3 people, each created once, got %d", people)
	}
	for _, key := range []string{"", strings.Repeat("k", 401)} {
		if _, _, err := hostCall(ctx, hostPool, "team", key, "get_timeline", fields{}); !isSQLState(err, "PE006") {
			t.Errorf("person key of %d characters: want PE006, got %v", len(key), err)
		}
	}
	// A person whose grant was revoked is refused, not created again.
	mustAdminExec(t, ctx, deployment, `UPDATE engram.grant_entry SET revoked_at = now()
		WHERE principal_id = (SELECT principal_id FROM engram.host_principal WHERE principal_key = 'carol')`)
	if _, _, err := hostCall(ctx, hostPool, "team", "carol", "get_timeline", fields{}); !isSQLState(err, "PE001") {
		t.Errorf("a revoked person: want PE001, got %v", err)
	}
}

// mustWaitForLock returns once a session of this database waits for a lock.
// The call that is expected to wait must not finish before that.
func mustWaitForLock(t testing.TB, ctx context.Context, deployment *testpg.Deployment, callDone <-chan error) {
	t.Helper()
	for adminCount(t, ctx, deployment, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0 {
		select {
		case err := <-callDone:
			t.Fatalf("the second call must wait for the first, got %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestConcurrentFirstCallsCreateOnePerson(t *testing.T) {
	ctx := testContext(t)
	deployment, hostPool := newHostDatabase(t, ctx, "team")
	// The first transaction has created the person and is still open while the second calls.
	first := mustBegin(t, ctx, hostPool)
	mustHostCall(t, ctx, first, "team", "ann", "open_case", fields{"request_id": newRequestID(), "title": "First"})
	secondDone := make(chan error, 1)
	go func() {
		_, _, err := hostCall(ctx, hostPool, "team", "ann", "open_case", fields{"request_id": newRequestID(), "title": "Second"})
		secondDone <- err
	}()
	mustWaitForLock(t, ctx, deployment, secondDone)
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second call: %v", err)
	}
	if owners := adminCount(t, ctx, deployment, `SELECT count(DISTINCT owner_principal_id) FROM engram.work_case`); owners != 1 {
		t.Errorf("want one person for both cases, got %d", owners)
	}
	if people := adminCount(t, ctx, deployment, `SELECT count(*) FROM engram.principal`); people != 1 {
		t.Errorf("want one person, got %d", people)
	}
}

func TestScopeCannotBeForged(t *testing.T) {
	ctx := testContext(t)
	deployment, hostPool := newHostDatabase(t, ctx, "team")
	opened, _ := mustHostCall(t, ctx, hostPool, "team", "ann", "open_case", fields{"request_id": newRequestID(), "title": "Case"})
	caseID := opened["case_id"].(string)
	runtimePool := deployment.MustPlainLogin(t)
	mustJoinRuntime(t, ctx, deployment, runtimePool)

	var workspaceID, projectID, deviceID, principalID string
	if err := deployment.AdminPool.QueryRow(ctx, `
		SELECT hw.workspace_id::text, hw.project_id::text, hw.device_id::text, hp.principal_id::text
		  FROM engram.host_workspace hw JOIN engram.host_principal hp ON hp.workspace_id = hw.workspace_id`).Scan(&workspaceID, &projectID, &deviceID, &principalID); err != nil {
		t.Fatal(err)
	}
	tx := mustBegin(t, ctx, runtimePool)
	for setting, value := range map[string]string{
		"engram.pinned_project": projectID, "engram.cross_project_read": "on", "engram.host_scope": projectID,
		"engram.host_workspace": "team", "engram.host_workspace_id": workspaceID, "engram.host_project_id": projectID,
		"engram.host_principal": "ann", "engram.host_principal_id": principalID, "engram.host_device_id": deviceID,
	} {
		if err := inSavepoint(ctx, tx, `SELECT set_config($1, $2, true)`, setting, value); err != nil {
			t.Fatal(err)
		}
		if err := directGetCase(t, ctx, deployment, tx, "team", caseID); !isSQLState(err, "PE001") {
			t.Errorf("after setting %s: want PE001, got %v", setting, err)
		}
	}
	if err := inSavepoint(ctx, tx, `INSERT INTO engram.host_scope (backend_pid, server_started_at, transaction_id, workspace_id, project_id, principal_id, device_id)
		VALUES (pg_backend_pid(), pg_postmaster_start_time(), pg_current_xact_id(), $1::uuid, $2::uuid, $3::uuid, $4::uuid)`,
		workspaceID, projectID, principalID, deviceID); !isSQLState(err, "42501") {
		t.Errorf("inserting a scope: want 42501, got %v", err)
	}
}

func TestOnlyTheHostCallCanWriteAScope(t *testing.T) {
	ctx := testContext(t)
	deployment, hostPool := newHostDatabase(t, ctx, "team")
	runtimePool := deployment.MustPlainLogin(t)
	mustJoinRuntime(t, ctx, deployment, runtimePool)
	executor := mustBegin(t, ctx, deployment.AdminPool)
	if _, err := executor.Exec(ctx, `SET LOCAL ROLE pgengram_exec`); err != nil {
		t.Fatal(err)
	}
	for writer, tx := range map[string]pgx.Tx{
		"runtime login": mustBegin(t, ctx, runtimePool), "host login": mustBegin(t, ctx, hostPool), "pgengram_exec": executor,
	} {
		for _, statement := range []string{
			`INSERT INTO engram.host_scope (backend_pid, server_started_at, transaction_id, workspace_id, project_id, principal_id, device_id)
			 VALUES (1, now(), pg_current_xact_id(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid())`,
			`UPDATE engram.host_scope SET backend_pid = 1`,
			`DELETE FROM engram.host_scope`,
			`TRUNCATE engram.host_scope`,
			`SELECT engram._host_principal(gen_random_uuid(), gen_random_uuid(), 'ann')`,
		} {
			if err := inSavepoint(ctx, tx, statement); !isSQLState(err, "42501") {
				t.Errorf("%s as %s: want 42501, got %v", statement, writer, err)
			}
		}
	}
}

func TestScopeIsGoneAfterEveryHostCall(t *testing.T) {
	ctx := testContext(t)
	deployment, hostPool := newHostDatabase(t, ctx, "team")
	mustJoinRuntime(t, ctx, deployment, hostPool)
	// Owned by the superuser, so it counts this transaction's rows whatever the policies say.
	mustAdminExec(t, ctx, deployment, `CREATE FUNCTION public.scope_rows() RETURNS bigint LANGUAGE sql VOLATILE SECURITY DEFINER AS 'SELECT count(*) FROM engram.host_scope'`)
	opened, _ := mustHostCall(t, ctx, hostPool, "team", "ann", "open_case", fields{"request_id": newRequestID(), "title": "Case"})
	caseID := opened["case_id"].(string)

	// One transaction throughout: its end would hide a row left behind.
	tx := mustBegin(t, ctx, hostPool)
	assertNoScope := func(after string) {
		t.Helper()
		var rows int
		if err := tx.QueryRow(ctx, `SELECT public.scope_rows()`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 0 {
			t.Errorf("after %s: %d scope rows left", after, rows)
		}
		var pinnedProject string
		if err := tx.QueryRow(ctx, `SELECT coalesce(current_setting('engram.pinned_project', true), '')`).Scan(&pinnedProject); err != nil || pinnedProject != "" {
			t.Errorf("after %s: the workspace's project id is still readable: %q err=%v", after, pinnedProject, err)
		}
		if err := directGetCase(t, ctx, deployment, tx, "team", caseID); !isSQLState(err, "PE001") {
			t.Errorf("after %s: a direct call wants PE001, got %v", after, err)
		}
	}
	mustHostCall(t, ctx, tx, "team", "ann", "get_case", fields{"case_id": caseID})
	assertNoScope("a read")
	mustHostCall(t, ctx, tx, "team", "bob", "open_case", fields{"request_id": newRequestID(), "title": "Another"})
	assertNoScope("a write")

	if err := inSavepoint(ctx, tx, `SELECT engram_host.call('team', 'ann', 'get_case', '{"unknown": 1}')`); !isSQLState(err, "PE006") {
		t.Fatalf("want PE006, got %v", err)
	}
	assertNoScope("PE006 in a savepoint")
	if _, err := tx.Exec(ctx, `DO $$ BEGIN PERFORM engram_host.call('team', 'ann', 'get_case', '{"unknown": 1}'); EXCEPTION WHEN SQLSTATE 'PE006' THEN NULL; END $$`); err != nil {
		t.Fatal(err)
	}
	assertNoScope("PE006 in an exception block")

	// Hold the case, so the call is cancelled in the middle of its operation.
	holder := mustBegin(t, ctx, deployment.AdminPool)
	if _, err := holder.Exec(ctx, `SELECT 1 FROM engram.work_case WHERE case_id = $1::uuid FOR UPDATE`, caseID); err != nil {
		t.Fatal(err)
	}
	cancelled := pgx.BeginFunc(ctx, tx, func(savepoint pgx.Tx) error {
		if _, err := savepoint.Exec(ctx, `SET LOCAL statement_timeout = '300ms'`); err != nil {
			return err
		}
		_, _, err := hostCall(ctx, savepoint, "team", "ann", "checkpoint", fields{"request_id": newRequestID(), "case_id": caseID,
			"expected_revision": 1, "event": fields{"kind": "note", "summary": "x"}})
		return err
	})
	if !isSQLState(cancelled, "57014") {
		t.Fatalf("want 57014, got %v", cancelled)
	}
	assertNoScope("a cancelled statement")
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if rows := adminCount(t, ctx, deployment, `SELECT count(*) FROM engram.host_scope`); rows != 0 {
		t.Errorf("%d scope rows committed", rows)
	}
}

// A row that matches this backend, transaction and server is a scope; the same
// row with any one of the three changed is not.
func testScopeRow(t *testing.T, expression string, wantSQLState string) {
	t.Helper()
	ctx := testContext(t)
	deployment, hostPool := newHostDatabase(t, ctx, "team")
	opened, _ := mustHostCall(t, ctx, hostPool, "team", "ann", "open_case", fields{"request_id": newRequestID(), "title": "Case"})
	runtimePool := deployment.MustPlainLogin(t)
	mustJoinRuntime(t, ctx, deployment, runtimePool)
	// Owned by the superuser, it writes into the transaction that then makes the check.
	mustAdminExec(t, ctx, deployment, `
		CREATE FUNCTION public.leave_scope_row() RETURNS void LANGUAGE sql VOLATILE SECURITY DEFINER AS $$
		  INSERT INTO engram.host_scope (backend_pid, transaction_id, server_started_at, workspace_id, project_id, principal_id, device_id)
		  SELECT `+expression+`, hw.workspace_id, hw.project_id, hp.principal_id, hw.device_id
		    FROM engram.host_workspace hw JOIN engram.host_principal hp ON hp.workspace_id = hw.workspace_id $$`)
	tx := mustBegin(t, ctx, runtimePool)
	if _, err := tx.Exec(ctx, `SELECT public.leave_scope_row()`); err != nil {
		t.Fatal(err)
	}
	err := directGetCase(t, ctx, deployment, tx, "team", opened["case_id"].(string))
	if wantSQLState == "" && err != nil {
		t.Errorf("a row matching on all three must be a scope, or the other tests prove nothing: %v", err)
	}
	if wantSQLState != "" && !isSQLState(err, wantSQLState) {
		t.Errorf("want %s, got %v", wantSQLState, err)
	}
}

func TestAScopeRowOfThisTransactionMatches(t *testing.T) {
	testScopeRow(t, `pg_backend_pid(), pg_current_xact_id(), pg_postmaster_start_time()`, "")
}

func TestALeftoverScopeRowFromAnotherServerDoesNotMatch(t *testing.T) {
	testScopeRow(t, `pg_backend_pid(), pg_current_xact_id(), pg_postmaster_start_time() - interval '1 microsecond'`, "PE001")
}

func TestALeftoverScopeRowFromAnOlderTransactionDoesNotMatch(t *testing.T) {
	testScopeRow(t, `pg_backend_pid(), (pg_current_xact_id()::text::bigint - 1)::text::xid8, pg_postmaster_start_time()`, "PE001")
}

func TestAScopeRowOfAnotherBackendDoesNotMatch(t *testing.T) {
	testScopeRow(t, `pg_backend_pid() + 1, pg_current_xact_id(), pg_postmaster_start_time()`, "PE001")
}

func TestHostCallRefusesUnknownOperations(t *testing.T) {
	ctx := testContext(t)
	_, hostPool := newHostDatabase(t, ctx, "team")
	for _, operation := range []string{"erase", "record_events", "", "open_case; drop", "OPEN_CASE", "engram.open_case", "whoami"} {
		if _, _, err := hostCall(ctx, hostPool, "team", "ann", operation, fields{}); !isSQLState(err, "PE006") {
			t.Errorf("operation %q: want PE006, got %v", operation, err)
		}
	}
	for _, arguments := range []string{`'team', 'ann', NULL, '{}'`, `'team', NULL, 'get_timeline', '{}'`, `'team', 'ann', 'get_timeline', NULL`} {
		if _, err := hostPool.Exec(ctx, `SELECT engram_host.call(`+arguments+`)`); !isSQLState(err, "PE006") {
			t.Errorf("call(%s): want PE006, got %v", arguments, err)
		}
	}
}

func TestHostStaleRevisionAndRepeatedRequest(t *testing.T) {
	ctx := testContext(t)
	_, hostPool := newHostDatabase(t, ctx, "team")
	openInput := fields{"request_id": newRequestID(), "title": "Case"}
	opened, _ := mustHostCall(t, ctx, hostPool, "team", "ann", "open_case", openInput)
	repeated, _ := mustHostCall(t, ctx, hostPool, "team", "ann", "open_case", openInput)
	if repeated["case_id"] != opened["case_id"] || repeated["replayed"] != true || opened["replayed"] != false {
		t.Errorf("a repeated request must return the first result: %v then %v", opened, repeated)
	}
	// A request id belongs to one person: another person's is not a repeat.
	if other, _ := mustHostCall(t, ctx, hostPool, "team", "bob", "open_case", openInput); other["case_id"] == opened["case_id"] {
		t.Error("another person's request with the same id returned the first person's result")
	}
	checkpoint := func() error {
		_, _, err := hostCall(ctx, hostPool, "team", "bob", "checkpoint", fields{"request_id": newRequestID(), "case_id": opened["case_id"],
			"expected_revision": 1, "event": fields{"kind": "note", "summary": "x"}})
		return err
	}
	if err := checkpoint(); err != nil {
		t.Fatal(err)
	}
	var conflict *pgconn.PgError
	if err := checkpoint(); !errors.As(err, &conflict) || conflict.Code != "PE005" || conflict.Detail != `{"current_revision": 2}` {
		t.Errorf("want PE005 with current_revision 2, got %v (%+v)", err, conflict)
	}
}

// mustCreateWrapper creates app.memory, the host application's own function,
// which decides the workspace and the person and is open to every login.
func mustCreateWrapper(t testing.TB, ctx context.Context, deployment *testpg.Deployment, hostPool *pgxpool.Pool) {
	t.Helper()
	mustAdminExec(t, ctx, deployment, "CREATE SCHEMA app AUTHORIZATION "+hostPool.Config().ConnConfig.User, "GRANT USAGE ON SCHEMA app TO PUBLIC")
	if _, err := hostPool.Exec(ctx, `
		CREATE FUNCTION app.memory(p_operation text, p_input jsonb) RETURNS jsonb
		LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
		AS $$ SELECT engram_host.call('team', 'person ' || session_user, p_operation, p_input) $$`); err != nil {
		t.Fatal(err)
	}
}

func TestUnprivilegedLoginReachesHostCallsOnlyThroughAWrapper(t *testing.T) {
	ctx := testContext(t)
	deployment, hostPool := newHostDatabase(t, ctx, "team")
	plainPool := deployment.MustPlainLogin(t)
	plainLogin := plainPool.Config().ConnConfig.User
	mustCreateWrapper(t, ctx, deployment, hostPool)
	var caseID, actor string
	if err := plainPool.QueryRow(ctx, `SELECT app.memory('open_case', jsonb_build_object('request_id', gen_random_uuid(), 'title', 'Case')) ->> 'case_id'`).Scan(&caseID); err != nil {
		t.Fatalf("through the wrapper: %v", err)
	}
	if err := plainPool.QueryRow(ctx, `SELECT app.memory('get_case', jsonb_build_object('case_id', $1::text)) #>> '{events,0,actor}'`, caseID).Scan(&actor); err != nil || actor != "person "+plainLogin {
		t.Errorf("want the person the wrapper states, got %q err=%v", actor, err)
	}
	if _, _, err := hostCall(ctx, plainPool, "team", "ann", "get_case", fields{"case_id": caseID}); !isSQLState(err, "42501") {
		t.Errorf("a direct call: want 42501, got %v", err)
	}

	// A login with a project of its own would have two scopes, so it is refused.
	t.Run("a device login has two scopes", func(t *testing.T) {
		needsDeviceLogins(t)
		workspaceID := deployment.MustWorkspace(t, "personal")
		// ensure_workspace created the deployment, so the test helper does not know its id.
		if err := deployment.AdminPool.QueryRow(ctx, `SELECT deployment_id::text FROM engram.deployment`).Scan(&deployment.DeploymentID); err != nil {
			t.Fatal(err)
		}
		deviceID := deployment.MustDevice(t, workspaceID, "laptop", true)
		device := deployment.MustLogin(t, deployment.MustProject(t, workspaceID, "p", "P"), deviceID, "claude-code")
		if _, err := device.Pool.Exec(ctx, `SELECT app.memory('get_timeline', '{}')`); !isSQLState(err, "PE001") {
			t.Errorf("a device login through the wrapper: want PE001, got %v", err)
		}
		mustOpenCase(t, ctx, clientFor(t, deployment, device), "Its own project still works")
	})
}

func TestAgentLoginThroughAWrapperGetsTheHostScopeOnly(t *testing.T) {
	needsDeviceLogins(t)
	ctx := testContext(t)
	deployment := standardDeployment(t)
	hostPool := deployment.MustHostLogin(t)
	if _, err := ensureWorkspace(ctx, hostPool, "team", "Team"); err != nil {
		t.Fatal(err)
	}
	mustCreateWrapper(t, ctx, deployment, hostPool)
	agent := newAgentFixture(t, deployment, "personal", "claude-code")
	ownProject, ownProjectID := agent.mustEnrol(t, "own")
	ownCanary, hostCanary := canary("own"), canary("host")
	ownCase := mustOpenCase(t, ctx, ownProject, ownCanary)

	// The agent names its own project first, by hand and by a call of its own.
	tx := mustBegin(t, ctx, agent.Login.Pool)
	readOwnCase := func() {
		t.Helper()
		var output string
		if err := tx.QueryRow(ctx, `SELECT engram.get_case($1::uuid, $2::uuid, jsonb_build_object('case_id', $3::text))::text`,
			deployment.DeploymentID, ownProjectID, ownCase.CaseID).Scan(&output); err != nil || !strings.Contains(output, ownCanary) {
			t.Fatalf("the agent's own project must work beside the wrapper: %s err=%v", output, err)
		}
	}
	readOwnCase()
	if _, err := tx.Exec(ctx, `SELECT set_config('engram.pinned_project', $1, true), set_config('engram.cross_project_read', 'on', true)`, ownProjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT app.memory('open_case', jsonb_build_object('request_id', gen_random_uuid(), 'title', $1::text))`, hostCanary); err != nil {
		t.Fatalf("an agent login through the wrapper: %v", err)
	}
	var history string
	if err := tx.QueryRow(ctx, `SELECT app.memory('get_timeline', '{}')::text`).Scan(&history); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(history, hostCanary) || !strings.Contains(history, "person "+agent.Login.LoginName) || strings.Contains(history, ownCanary) {
		t.Errorf("want the stated workspace and person only, got %s", history)
	}
	if err := inSavepoint(ctx, tx, `SELECT app.memory('get_case', jsonb_build_object('case_id', $1::text))`, ownCase.CaseID); !isSQLState(err, "PE004") {
		t.Errorf("the agent's own case through the wrapper: want PE004, got %v", err)
	}
	readOwnCase()
}

// hostErase calls engram_host.erase and returns the row counts it reports.
func hostErase(ctx context.Context, caller rowQuerier, workspaceKey, targetKind, targetID any) (removed map[string]int, err error) {
	var resultText string
	if err := caller.QueryRow(ctx, `SELECT engram_host.erase($1::text, $2::text, $3::uuid)::text`, workspaceKey, targetKind, targetID).Scan(&resultText); err != nil {
		return nil, err
	}
	var result struct {
		ErasureID string         `json:"erasure_id"`
		Removed   map[string]int `json:"removed"`
	}
	if err := json.Unmarshal([]byte(resultText), &result); err != nil || result.ErasureID == "" {
		return nil, fmt.Errorf("unexpected result %s: %v", resultText, err)
	}
	return result.Removed, nil
}

// hostExport calls engram_host.export and returns its rows as text.
func hostExport(ctx context.Context, pool *pgxpool.Pool, workspaceKey any) ([]string, error) {
	rows, err := pool.Query(ctx, `SELECT record::text FROM engram_host.export($1::text) AS record`, workspaceKey)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// columnsHolding names every column of every pgengram table that holds the
// marker, whatever its type. It asks the catalogue, so a new table or column
// is covered without a change here.
func columnsHolding(t testing.TB, ctx context.Context, caller interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, marker string) []string {
	t.Helper()
	collect := func(query string, args ...any) []string {
		rows, err := caller.Query(ctx, query, args...)
		if err != nil {
			t.Fatal(err)
		}
		values, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return values
	}
	checks := collect(`
		SELECT format('SELECT %L::text AS place WHERE EXISTS (SELECT 1 FROM engram.%I WHERE %I::text ILIKE ''%%'' || $1 || ''%%'')',
		              c.relname || '.' || a.attname, c.relname, a.attname)
		  FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		 WHERE c.relnamespace = 'engram'::regnamespace AND c.relkind IN ('r', 'p')`)
	return collect(strings.Join(checks, " UNION ALL ")+" ORDER BY place", marker)
}

// hostContent is a case and a claim of a host application whose every text
// field holds the marker, and whose every commit is the commit.
type hostContent struct {
	marker, commit, workspaceKey, personKey string
	caseID, claimID                         string
	revision                                int
	requestIDs                              []string
}

func (content *hostContent) requestID() string {
	content.requestIDs = append(content.requestIDs, newRequestID())
	return content.requestIDs[len(content.requestIDs)-1]
}

func (content *hostContent) provenance() fields {
	return fields{"source_commit": content.commit, "source_branch": "branch " + content.marker, "session": "session " + content.marker, "paths": []string{"path/" + content.marker}}
}

func (content *hostContent) evidence(label string) []fields {
	return []fields{{"source_type": "report", "external_ref": label + content.marker, "digest": content.marker, "summary": "evidence " + content.marker,
		"coverage": "coverage " + content.marker, "source_commit": content.commit, "paths": []string{"path/" + content.marker}}}
}

func (content *hostContent) mustCheckpoint(t testing.TB, ctx context.Context, caller rowQuerier, event fields) {
	t.Helper()
	result, _ := mustHostCall(t, ctx, caller, content.workspaceKey, content.personKey, "checkpoint", fields{"request_id": content.requestID(),
		"case_id": content.caseID, "expected_revision": content.revision, "event": event, "provenance": content.provenance()})
	content.revision = int(result["revision"].(float64))
}

func (content *hostContent) mustRecordClaim(t testing.TB, ctx context.Context, caller rowQuerier, extra fields) string {
	t.Helper()
	input := fields{"request_id": content.requestID(), "case_id": content.caseID, "subject": fields{"kind": content.marker, "key": "claim " + content.marker},
		"predicate": "is " + content.marker, "kind": "fact", "summary": "claim " + content.marker, "value": fields{content.marker: content.marker},
		"identifiers": []string{content.marker}, "evidence": content.evidence("claim-"), "provenance": content.provenance()}
	for name, value := range extra {
		input[name] = value
	}
	result, _ := mustHostCall(t, ctx, caller, content.workspaceKey, content.personKey, "record_claim", input)
	return result["claim_id"].(string)
}

func mustSeedHostContent(t testing.TB, ctx context.Context, caller rowQuerier, workspaceKey, personKey string) *hostContent {
	t.Helper()
	content := &hostContent{marker: canary(""), commit: testpg.RandomToken(20), workspaceKey: workspaceKey, personKey: personKey, revision: 1}
	opened, _ := mustHostCall(t, ctx, caller, workspaceKey, personKey, "open_case", fields{"request_id": content.requestID(),
		"title": "case " + content.marker, "subject": fields{"kind": content.marker, "key": "case " + content.marker},
		"summary": "summary " + content.marker, "next_step": "next " + content.marker, "provenance": content.provenance()})
	content.caseID = opened["case_id"].(string)
	content.mustCheckpoint(t, ctx, caller, fields{"kind": "observation", "summary": "saw " + content.marker, "reason": "reason " + content.marker,
		"next_step": "then " + content.marker, "evidence": content.evidence("event-"),
		"details": fields{"action": content.marker, "command": content.marker, "test_id": content.marker}})
	content.claimID = content.mustRecordClaim(t, ctx, caller, nil)
	mustHostCall(t, ctx, caller, workspaceKey, personKey, "revise_claim", fields{"request_id": content.requestID(), "claim_id": content.claimID,
		"expected_revision": 1, "reason": "again " + content.marker, "evidence": content.evidence("revision-"), "provenance": content.provenance()})
	return content
}

// mustUseEveryOperation writes to and reads the content as its own person and
// as another, and wants the marker back.
func (content *hostContent) mustUseEveryOperation(t testing.TB, ctx context.Context, caller rowQuerier) {
	t.Helper()
	claimID := content.mustRecordClaim(t, ctx, caller, fields{"links": []fields{{"to_claim": content.claimID, "relation": "supports"}}})
	mustHostCall(t, ctx, caller, content.workspaceKey, content.personKey, "revise_claim", fields{"request_id": newRequestID(), "claim_id": claimID,
		"expected_revision": 1, "reason": "still works"})
	content.mustCheckpoint(t, ctx, caller, fields{"kind": "note", "summary": "still works", "claim_id": claimID})
	for _, personKey := range []string{content.personKey, "another person"} {
		for operation, input := range map[string]fields{"get_case": {"case_id": content.caseID}, "get_timeline": {"claim_id": content.claimID}} {
			if _, output := mustHostCall(t, ctx, caller, content.workspaceKey, personKey, operation, input); !strings.Contains(output, content.marker) {
				t.Errorf("%s for %s must still return the kept content: %s", operation, personKey, output)
			}
		}
	}
	mustHostCall(t, ctx, caller, content.workspaceKey, "another person", "open_case", fields{"request_id": newRequestID(), "title": "Fresh"})
}

// assertFlaggedClaims wants the case's one source_reverted event to name
// exactly these claims, and to have no such list when there are none.
func assertFlaggedClaims(t testing.TB, ctx context.Context, caller rowQuerier, caseID string, wantClaimIDs ...string) {
	t.Helper()
	var hasList bool
	var claimIDs []string
	if err := caller.QueryRow(ctx, `SELECT payload ? 'flagged_claims', ARRAY(SELECT jsonb_array_elements_text(payload -> 'flagged_claims'))
		FROM engram.case_event WHERE case_id = $1::uuid AND event_kind = 'source_reverted' AND summary = 'reverted'`, caseID).Scan(&hasList, &claimIDs); err != nil {
		t.Fatal(err)
	}
	slices.Sort(claimIDs)
	slices.Sort(wantClaimIDs)
	if hasList != (len(wantClaimIDs) > 0) || !slices.Equal(claimIDs, wantClaimIDs) {
		t.Errorf("flagged claims: want %v, got %v (list present: %v)", wantClaimIDs, claimIDs, hasList)
	}
}

// assertErased wants no trace of the content, the first id, which is the
// target's, in the ledger only, the others nowhere, and no receipt for a write
// of the target.
func assertErased(t testing.TB, ctx context.Context, caller pgx.Tx, erased *hostContent, erasedIDs []string, requestIDs []string) {
	t.Helper()
	for name, secret := range map[string]string{"text": erased.marker, "commit": erased.commit} {
		if places := columnsHolding(t, ctx, caller, secret); len(places) != 0 {
			t.Errorf("the erased %s is still in %v", name, places)
		}
	}
	for index, erasedID := range erasedIDs {
		var wantPlaces []string
		if index == 0 {
			wantPlaces = []string{"erasure.target_id"}
		}
		if places := columnsHolding(t, ctx, caller, erasedID); !slices.Equal(places, wantPlaces) {
			t.Errorf("erased id %d: want it in %v only, got %v", index, wantPlaces, places)
		}
	}
	var receipts int
	if err := caller.QueryRow(ctx, `SELECT count(*) FROM engram.receipt WHERE request_id = ANY ($1::uuid[])`, requestIDs).Scan(&receipts); err != nil || receipts != 0 {
		t.Errorf("%d request receipts of the erased content are left, err=%v", receipts, err)
	}
}

func TestHostEraseRemovesContentEverywhereAndKeepsOnlyTheLedger(t *testing.T) {
	ctx := testContext(t)
	deployment, hostPool := newHostDatabase(t, ctx, "team")
	kept := mustSeedHostContent(t, ctx, hostPool, "team", "ann")
	erased := mustSeedHostContent(t, ctx, hostPool, "team", "bob")

	// The erased case also writes into the kept one: it flags a claim, rules
	// one out, and has its own claim named and linked there.
	hypothesisID := kept.mustRecordClaim(t, ctx, hostPool, fields{"kind": "hypothesis", "links": []fields{{"to_claim": erased.claimID, "relation": "depends_on"}}})
	// The kept case flags the erased claim among its own.
	kept.mustCheckpoint(t, ctx, hostPool, fields{"kind": "source_reverted", "summary": "reverted", "reverted_commit": testpg.RandomToken(20),
		"affected_claims": []string{kept.claimID, erased.claimID}})
	assertFlaggedClaims(t, ctx, deployment.AdminPool, kept.caseID, kept.claimID, erased.claimID, hypothesisID)
	erased.mustCheckpoint(t, ctx, hostPool, fields{"kind": "source_reverted", "summary": "reverted " + erased.marker, "reverted_commit": erased.commit,
		"affected_claims": []string{kept.claimID}})
	erased.mustCheckpoint(t, ctx, hostPool, fields{"kind": "hypothesis_ruled_out", "claim_id": hypothesisID, "reason": "no: " + erased.marker,
		"evidence": erased.evidence("against-")})
	naming := &hostContent{marker: erased.marker, commit: erased.commit, workspaceKey: "team", personKey: "bob", caseID: kept.caseID, revision: kept.revision}
	naming.mustCheckpoint(t, ctx, hostPool, fields{"kind": "note", "summary": "names " + erased.marker, "claim_id": erased.claimID, "next_step": "use " + erased.marker})
	kept.revision = naming.revision

	// Control: the marker is in every column that a caller's text reaches.
	wantPlaces := "case_event.payload case_event.session_label case_event.source_branch case_event.summary " +
		"claim.predicate claim.review_reason claim_revision.identifiers claim_revision.reason claim_revision.search_tsv claim_revision.session_label " +
		"claim_revision.source_branch claim_revision.source_paths claim_revision.summary claim_revision.value " +
		"evidence.coverage evidence.digest evidence.external_ref evidence.source_paths evidence.summary " +
		"subject.external_key subject.subject_kind work_case.case_title work_case.next_step work_case.search_tsv"
	if places := strings.Join(columnsHolding(t, ctx, deployment.AdminPool, erased.marker), " "); places != wantPlaces {
		t.Fatalf("control: before the erasure the marker is in\n%s\nwant\n%s", places, wantPlaces)
	}

	// A restore from a backup brings the content back, as this rollback does.
	// Applying the ledger must then remove just as much.
	restored := mustBegin(t, ctx, deployment.AdminPool)
	var ledger string
	if err := pgx.BeginFunc(ctx, restored, func(savepoint pgx.Tx) error {
		if _, err := hostErase(ctx, savepoint, "team", "case", erased.caseID); err != nil {
			return err
		}
		if err := savepoint.QueryRow(ctx, `SELECT engram_admin.erasure_ledger()::text`).Scan(&ledger); err != nil {
			return err
		}
		return errRestore
	}); !errors.Is(err, errRestore) {
		t.Fatal(err)
	}
	if len(columnsHolding(t, ctx, restored, erased.marker)) == 0 {
		t.Fatal("control: the content must be back")
	}
	if _, err := restored.Exec(ctx, `SELECT engram_admin.reapply_erasures($1::text::jsonb)`, ledger); err != nil {
		t.Fatal(err)
	}
	assertErased(t, ctx, restored, erased, []string{erased.caseID, erased.claimID}, erased.requestIDs)
	assertFlaggedClaims(t, ctx, restored, kept.caseID, kept.claimID, hypothesisID)
	if err := restored.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	removed, err := hostErase(ctx, hostPool, "team", "case", erased.caseID)
	if err != nil {
		t.Fatal(err)
	}
	if removed["work_case"] != 1 || removed["case_event"] != 4 || removed["claim"] != 1 || removed["claim_revision"] != 2 || removed["case_event_blanked"] != 1 {
		t.Errorf("row counts: %v", removed)
	}
	assertErased(t, ctx, mustBegin(t, ctx, deployment.AdminPool), erased, []string{erased.caseID, erased.claimID}, erased.requestIDs)
	assertFlaggedClaims(t, ctx, deployment.AdminPool, kept.caseID, kept.claimID, hypothesisID)
	if entries := adminCount(t, ctx, deployment, `SELECT count(*) FROM engram.erasure WHERE target_kind = 'case'`); entries != 1 {
		t.Errorf("want one ledger entry, got %d", entries)
	}

	// The kept case has its flag and its ruled-out claim, and accepts work.
	kept.mustUseEveryOperation(t, ctx, hostPool)
	if marked := adminCount(t, ctx, deployment, `SELECT count(*) FROM engram.claim c JOIN engram.claim_revision cr ON cr.claim_id = c.claim_id AND cr.revision = c.current_revision
		 WHERE (c.claim_id = $1::uuid AND c.review_flagged_at IS NOT NULL) OR (c.claim_id = $2::uuid AND cr.claim_status = 'ruled_out')`, kept.claimID, hypothesisID); marked != 2 {
		t.Errorf("the kept claims must stay flagged and ruled out, got %d of 2", marked)
	}
	if _, _, err := hostCall(ctx, hostPool, "team", "bob", "get_case", fields{"case_id": erased.caseID}); !isSQLState(err, "PE004") {
		t.Errorf("reading the erased case: want PE004, got %v", err)
	}
	if _, err := hostErase(ctx, hostPool, "team", "case", erased.caseID); !isSQLState(err, "PE004") {
		t.Errorf("erasing it again: want PE004, got %v", err)
	}
}

// errRestore undoes a savepoint on purpose.
var errRestore = errors.New("undo")

func TestHostEraseOfAClaimLeavesItsCaseUsable(t *testing.T) {
	ctx := testContext(t)
	deployment, hostPool := newHostDatabase(t, ctx, "team")
	kept := mustSeedHostContent(t, ctx, hostPool, "team", "ann")
	// A claim filed under the kept case, and an event there that rules it out.
	erased := &hostContent{marker: canary(""), commit: testpg.RandomToken(20), workspaceKey: "team", personKey: "bob", caseID: kept.caseID, revision: kept.revision}
	erased.claimID = erased.mustRecordClaim(t, ctx, hostPool, fields{"links": []fields{{"to_claim": kept.claimID, "relation": "supports"}}})
	claimRequestIDs := erased.requestIDs
	kept.mustCheckpoint(t, ctx, hostPool, fields{"kind": "source_reverted", "summary": "reverted", "reverted_commit": testpg.RandomToken(20),
		"affected_claims": []string{erased.claimID}})
	assertFlaggedClaims(t, ctx, deployment.AdminPool, kept.caseID, erased.claimID)
	erased.revision = kept.revision
	erased.mustCheckpoint(t, ctx, hostPool, fields{"kind": "hypothesis_ruled_out", "claim_id": erased.claimID, "summary": "ruled out " + erased.marker,
		"reason": "no: " + erased.marker, "next_step": "next " + erased.marker, "evidence": erased.evidence("against-")})
	kept.revision = erased.revision

	removed, err := hostErase(ctx, hostPool, "team", "claim", erased.claimID)
	if err != nil {
		t.Fatal(err)
	}
	if removed["claim"] != 1 || removed["claim_revision"] != 2 || removed["case_event_blanked"] != 1 || removed["work_case"] != 0 {
		t.Errorf("row counts: %v", removed)
	}
	assertErased(t, ctx, mustBegin(t, ctx, deployment.AdminPool), erased, []string{erased.claimID}, claimRequestIDs)
	assertFlaggedClaims(t, ctx, deployment.AdminPool, kept.caseID)
	kept.mustUseEveryOperation(t, ctx, hostPool)
}

func TestHostEraseCannotReachAnotherWorkspace(t *testing.T) {
	ctx := testContext(t)
	deployment, hostPool := newHostDatabase(t, ctx, "team-1", "team-2")
	own := mustSeedHostContent(t, ctx, hostPool, "team-1", "ann")
	foreign := mustSeedHostContent(t, ctx, hostPool, "team-2", "bob")
	everything := func() string {
		t.Helper()
		var records []string
		for _, workspaceKey := range []string{"team-1", "team-2"} {
			var record string
			if err := deployment.AdminPool.QueryRow(ctx, `SELECT string_agg(record::text, E'\n') FROM engram.host_workspace hw,
				LATERAL engram_admin.export_project(hw.workspace_id, hw.project_id) AS record WHERE hw.workspace_key = $1`, workspaceKey).Scan(&record); err != nil {
				t.Fatal(err)
			}
			records = append(records, record)
		}
		return strings.Join(records, "\n")
	}
	before := everything()

	tx := mustBegin(t, ctx, hostPool)
	refusal := func(workspaceKey, targetKind, targetID any) pgconn.PgError {
		t.Helper()
		var refused *pgconn.PgError
		err := pgx.BeginFunc(ctx, tx, func(savepoint pgx.Tx) error {
			_, err := hostErase(ctx, savepoint, workspaceKey, targetKind, targetID)
			return err
		})
		if !errors.As(err, &refused) {
			t.Fatalf("erase %v %v in %v must be refused, got %v", targetKind, targetID, workspaceKey, err)
		}
		return *refused
	}
	for targetKind, ids := range map[string][2]string{"case": {own.caseID, foreign.caseID}, "claim": {own.claimID, foreign.claimID}} {
		// A session's first refusal has its own context wording, so it is not compared.
		refusal("team-1", targetKind, newRequestID())
		withRandomID := refusal("team-1", targetKind, newRequestID())
		if withRandomID.Code != "PE004" {
			t.Fatalf("a random %s id: want PE004, got %+v", targetKind, withRandomID)
		}
		otherKind := map[string]string{"case": own.claimID, "claim": own.caseID}[targetKind]
		for name, refused := range map[string]pgconn.PgError{
			"another workspace's id": refusal("team-1", targetKind, ids[1]),
			"an unknown key":         refusal("team-3", targetKind, ids[0]),
			"a null key":             refusal(nil, targetKind, ids[0]),
			"a null id":              refusal("team-1", targetKind, nil),
			"an id of another kind":  refusal("team-1", targetKind, otherKind),
		} {
			if refused != withRandomID {
				t.Errorf("%s with %s is told from a random id:\n%+v\n%+v", targetKind, name, refused, withRandomID)
			}
		}
	}
	var projectID string
	if err := deployment.AdminPool.QueryRow(ctx, `SELECT project_id::text FROM engram.host_workspace WHERE workspace_key = 'team-1'`).Scan(&projectID); err != nil {
		t.Fatal(err)
	}
	for _, targetKind := range []any{"project", "session", "workspace", "Case", "", nil} {
		if refused := refusal("team-1", targetKind, projectID); refused.Code != "PE006" {
			t.Errorf("target kind %v: want PE006, got %+v", targetKind, refused)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if everything() != before || adminCount(t, ctx, deployment, `SELECT count(*) FROM engram.erasure`) != 0 {
		t.Error("a refused erasure changed something")
	}

	// Control: each id can be erased from its own workspace, which leaves the other alone.
	for _, target := range []struct{ workspaceKey, kind, id string }{{"team-1", "claim", own.claimID}, {"team-1", "case", own.caseID}} {
		if _, err := hostErase(ctx, hostPool, target.workspaceKey, target.kind, target.id); err != nil {
			t.Errorf("%s in its own workspace: %v", target.kind, err)
		}
	}
	foreign.mustUseEveryOperation(t, ctx, hostPool)
}

func TestHostExportContainsOnlyItsOwnWorkspace(t *testing.T) {
	ctx := testContext(t)
	deployment, hostPool := newHostDatabase(t, ctx, "team-1", "team-2")
	contents := []*hostContent{mustSeedHostContent(t, ctx, hostPool, "team-1", "ann"), mustSeedHostContent(t, ctx, hostPool, "team-2", "bob")}
	for index, own := range contents {
		foreign := contents[1-index]
		mustHostCall(t, ctx, hostPool, own.workspaceKey, own.personKey, "record_claim", fields{"request_id": newRequestID(), "predicate": "is", "kind": "fact",
			"subject": fields{"kind": "k", "key": "k"}, "summary": "linked", "links": []fields{{"to_claim": own.claimID, "relation": "supports"}}})
		records, err := hostExport(ctx, hostPool, own.workspaceKey)
		if err != nil {
			t.Fatal(err)
		}
		tables, output := map[string]int{}, strings.Join(records, "\n")
		for _, record := range records {
			var line struct {
				Table string         `json:"table"`
				Row   map[string]any `json:"row"`
			}
			if err := json.Unmarshal([]byte(record), &line); err != nil || line.Row == nil {
				t.Fatalf("not a record: %s err=%v", record, err)
			}
			tables[line.Table]++
		}
		if got, want := fmt.Sprint(tables), "map[case_event:2 claim:2 claim_revision:3 evidence:3 link:1 principal:1 project:1 subject:3 support:2 work_case:1]"; got != want {
			t.Errorf("%s: rows per table %s, want %s", own.workspaceKey, got, want)
		}
		for _, expected := range []string{own.marker, own.personKey, own.caseID, own.claimID} {
			if !strings.Contains(output, expected) {
				t.Errorf("%s: its own %q is missing", own.workspaceKey, expected)
			}
		}
		var foreignIDs []string
		if err := deployment.AdminPool.QueryRow(ctx, `SELECT ARRAY[workspace_id::text, project_id::text, device_id::text] FROM engram.host_workspace WHERE workspace_key = $1`,
			foreign.workspaceKey).Scan(&foreignIDs); err != nil {
			t.Fatal(err)
		}
		for _, secret := range append(foreignIDs, foreign.marker, foreign.commit, `"`+foreign.personKey+`"`, foreign.caseID, foreign.claimID) {
			if strings.Contains(output, secret) {
				t.Errorf("%s: the export holds %q of the other workspace", own.workspaceKey, secret)
			}
		}
	}
	for _, workspaceKey := range []any{"team-3", "TEAM-1", "", nil} {
		if records, err := hostExport(ctx, hostPool, workspaceKey); !isSQLState(err, "PE004") {
			t.Errorf("workspace key %v: want PE004, got %d records err=%v", workspaceKey, len(records), err)
		}
	}
}

func TestHostEraseAndHostExportWorkForAnUnprivilegedLoginThroughAWrapper(t *testing.T) {
	ctx := testContext(t)
	deployment, hostPool := newHostDatabase(t, ctx, "team")
	content := mustSeedHostContent(t, ctx, hostPool, "team", "ann")
	mustCreateWrapper(t, ctx, deployment, hostPool)
	if _, err := hostPool.Exec(ctx, `
		CREATE FUNCTION app.forget(p_kind text, p_id uuid) RETURNS jsonb
		LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
		AS $$ SELECT engram_host.erase('team', p_kind, p_id) $$;
		CREATE FUNCTION app.download() RETURNS SETOF jsonb
		LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
		AS $$ SELECT engram_host.export('team') $$`); err != nil {
		t.Fatal(err)
	}
	plainPool := deployment.MustPlainLogin(t)
	if _, err := hostErase(ctx, plainPool, "team", "case", content.caseID); !isSQLState(err, "42501") {
		t.Errorf("a direct erasure: want 42501, got %v", err)
	}
	if _, err := hostExport(ctx, plainPool, "team"); !isSQLState(err, "42501") {
		t.Errorf("a direct export: want 42501, got %v", err)
	}
	exported := func() string {
		t.Helper()
		var output string
		if err := plainPool.QueryRow(ctx, `SELECT string_agg(record::text, E'\n') FROM app.download() AS record`).Scan(&output); err != nil {
			t.Fatalf("export through the wrapper: %v", err)
		}
		return output
	}
	if !strings.Contains(exported(), content.marker) {
		t.Error("the export through the wrapper lacks the content")
	}
	for _, target := range [][2]string{{"claim", content.claimID}, {"case", content.caseID}} {
		if _, err := plainPool.Exec(ctx, `SELECT app.forget($1, $2::uuid)`, target[0], target[1]); err != nil {
			t.Fatalf("erase a %s through the wrapper: %v", target[0], err)
		}
	}
	if output := exported(); strings.Contains(output, content.marker) {
		t.Errorf("the export still holds erased content: %s", output)
	}
	if places := columnsHolding(t, ctx, deployment.AdminPool, content.marker); len(places) != 0 {
		t.Errorf("the erased text is still in %v", places)
	}
}

// rowsNaming returns, as text, every row of every pgengram table that holds
// any of the given strings.
func rowsNaming(t testing.TB, ctx context.Context, deployment *testpg.Deployment, needles ...string) string {
	t.Helper()
	var query string
	if err := deployment.AdminPool.QueryRow(ctx, `
		SELECT string_agg(format('SELECT %L || to_jsonb(t)::text AS line FROM engram.%I t WHERE to_jsonb(t)::text ILIKE ANY ($1::text[])', c.relname || ' ', c.relname), ' UNION ALL ')
		  FROM pg_class c WHERE c.relnamespace = 'engram'::regnamespace AND c.relkind IN ('r', 'p')`).Scan(&query); err != nil {
		t.Fatal(err)
	}
	patterns := make([]string, len(needles))
	for index, needle := range needles {
		patterns[index] = "%" + needle + "%"
	}
	var lines string
	if err := deployment.AdminPool.QueryRow(ctx, "SELECT coalesce(string_agg(line, E'\n' ORDER BY line), '') FROM ("+query+") AS found", patterns).Scan(&lines); err != nil {
		t.Fatal(err)
	}
	return lines
}

// A request id belongs to one person, so two people may use the same one.
// Erasing what one of them wrote must leave the other's record alone.
func TestHostEraseLeavesAnotherPersonsWriteWithTheSameRequestID(t *testing.T) {
	claimInput := func(requestID, marker string) fields {
		return fields{"request_id": requestID, "subject": fields{"kind": "file", "key": marker}, "predicate": "is", "kind": "hypothesis", "summary": "claim " + marker,
			"evidence": []fields{{"source_type": "report", "external_ref": "claim-" + marker}}, "provenance": fields{"session": marker, "source_branch": marker, "paths": []string{marker}}}
	}
	caseInput := func(requestID, marker string) fields {
		return fields{"request_id": requestID, "title": "case " + marker, "next_step": "next " + marker, "provenance": fields{"session": marker, "source_branch": marker}}
	}
	type write struct {
		operation string
		input     fields
	}
	type caller func(personKey, operation string, input fields) fields
	// Each writes as ann and returns what to erase, and what bob then writes with the same request id.
	for name, prepare := range map[string]func(call caller, shared, annMarker, bobMarker string) (annKind, annID string, bobWrite write){
		"a case and a claim": func(call caller, shared, annMarker, bobMarker string) (string, string, write) {
			opened := call("ann", "open_case", caseInput(shared, annMarker))
			return "case", opened["case_id"].(string), write{"record_claim", claimInput(shared, bobMarker)}
		},
		"a claim and a case": func(call caller, shared, annMarker, bobMarker string) (string, string, write) {
			recorded := call("ann", "record_claim", claimInput(shared, annMarker))
			return "claim", recorded["claim_id"].(string), write{"open_case", caseInput(shared, bobMarker)}
		},
		"a ruling out and a revision": func(call caller, shared, annMarker, bobMarker string) (string, string, write) {
			hypothesis := call("carol", "record_claim", claimInput(newRequestID(), "hypothesis of carol"))
			opened := call("ann", "open_case", caseInput(newRequestID(), annMarker))
			call("ann", "checkpoint", fields{"request_id": shared, "case_id": opened["case_id"], "expected_revision": 1,
				"event": fields{"kind": "hypothesis_ruled_out", "claim_id": hypothesis["claim_id"], "reason": "no: " + annMarker,
					"evidence": []fields{{"source_type": "report", "external_ref": "against-" + annMarker}}},
				"provenance": fields{"session": annMarker, "source_branch": annMarker, "paths": []string{annMarker}}})
			recorded := call("bob", "record_claim", claimInput(newRequestID(), bobMarker))
			return "case", opened["case_id"].(string), write{"revise_claim", fields{"request_id": shared, "claim_id": recorded["claim_id"], "expected_revision": 1,
				"reason": "because " + bobMarker, "evidence": []fields{{"source_type": "report", "external_ref": "revision-" + bobMarker}},
				"provenance": fields{"session": bobMarker, "source_branch": bobMarker, "paths": []string{bobMarker}}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := testContext(t)
			deployment, hostPool := newHostDatabase(t, ctx, "team")
			call := func(personKey, operation string, input fields) fields {
				t.Helper()
				result, _ := mustHostCall(t, ctx, hostPool, "team", personKey, operation, input)
				return result
			}
			shared, annMarker, bobMarker := newRequestID(), canary("ann"), canary("bob")
			annKind, annID, bobWrite := prepare(call, shared, annMarker, bobMarker)
			first := call("bob", bobWrite.operation, bobWrite.input)
			bobID := first["claim_id"]
			if bobID == nil {
				bobID = first["case_id"]
			}
			var bobPrincipalID string
			if err := deployment.AdminPool.QueryRow(ctx, `SELECT principal_id::text FROM engram.host_principal WHERE principal_key = 'bob'`).Scan(&bobPrincipalID); err != nil {
				t.Fatal(err)
			}
			before := rowsNaming(t, ctx, deployment, bobMarker, bobPrincipalID, bobID.(string))
			if !strings.Contains(before, "receipt ") || !strings.Contains(before, shared) || strings.Contains(before, annMarker) {
				t.Fatalf("control: want bob's records and receipt only, got\n%s", before)
			}

			if _, err := hostErase(ctx, hostPool, "team", annKind, annID); err != nil {
				t.Fatal(err)
			}
			if after := rowsNaming(t, ctx, deployment, bobMarker, bobPrincipalID, bobID.(string)); after != before {
				for _, line := range strings.Split(before, "\n") {
					if !strings.Contains(after, line) {
						t.Errorf("bob's record was changed or removed: %s", line)
					}
				}
				t.Errorf("want bob's records unchanged, got\n%s", after)
			}
			if places := columnsHolding(t, ctx, deployment.AdminPool, annMarker); len(places) != 0 {
				t.Errorf("ann's erased text is still in %v", places)
			}
			if receipts := adminCount(t, ctx, deployment, `SELECT count(*) FROM engram.receipt r JOIN engram.host_principal hp ON hp.principal_id = r.principal_id WHERE hp.principal_key = 'ann'`); receipts != 0 {
				t.Errorf("%d of ann's receipts are left", receipts)
			}
			repeated := call("bob", bobWrite.operation, bobWrite.input)
			if repeated["replayed"] != true {
				t.Errorf("bob's repeated request ran again: %v", repeated)
			}
			first["replayed"] = true
			if fmt.Sprint(repeated) != fmt.Sprint(first) {
				t.Errorf("bob's repeated request: want %v, got %v", first, repeated)
			}
		})
	}
}

func TestTwoErasuresOfOneTargetAtOnce(t *testing.T) {
	for name, statement := range map[string]string{
		"host":  `SELECT engram_host.erase('team', $1, $2::uuid)::text`,
		"owner": `SELECT engram_admin.erase(hw.workspace_id, hw.project_id, $1, $2::uuid)::text FROM engram.host_workspace hw`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := testContext(t)
			deployment, hostPool := newHostDatabase(t, ctx, "team")
			pool := map[string]*pgxpool.Pool{"host": hostPool, "owner": deployment.AdminPool}[name]
			content := mustSeedHostContent(t, ctx, hostPool, "team", "ann")
			erase := func(caller rowQuerier, targetKind, targetID string) error {
				var result string
				return caller.QueryRow(ctx, statement, targetKind, targetID).Scan(&result)
			}
			var wanted *pgconn.PgError
			if err := erase(pool, "case", newRequestID()); !errors.As(err, &wanted) || wanted.Code != "PE004" {
				t.Fatalf("a random id: want PE004, got %v", err)
			}
			for _, target := range [][2]string{{"claim", content.claimID}, {"case", content.caseID}} {
				first := mustBegin(t, ctx, pool)
				if err := erase(first, target[0], target[1]); err != nil {
					t.Fatal(err)
				}
				secondDone := make(chan error, 1)
				go func() { secondDone <- erase(pool, target[0], target[1]) }()
				mustWaitForLock(t, ctx, deployment, secondDone)
				if err := first.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				var refused *pgconn.PgError
				if err := <-secondDone; !errors.As(err, &refused) || refused.Code != wanted.Code || refused.Message != wanted.Message || refused.Detail != wanted.Detail || refused.Hint != wanted.Hint {
					t.Errorf("the second erasure of a %s: want %v, got %v", target[0], wanted, err)
				}
				// The ledger keeps what the first erasure removed.
				if counted := adminCount(t, ctx, deployment, `SELECT (removed ->> $2)::integer FROM engram.erasure WHERE target_id = $1::uuid`,
					target[1], map[string]string{"claim": "claim", "case": "work_case"}[target[0]]); counted != 1 {
					t.Errorf("the ledger entry for the %s must keep its counts, got %d", target[0], counted)
				}
			}
			if places := columnsHolding(t, ctx, deployment.AdminPool, content.marker); len(places) != 0 {
				t.Errorf("the erased text is still in %v", places)
			}
		})
	}
}
