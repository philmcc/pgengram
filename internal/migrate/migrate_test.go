package migrate_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"

	"github.com/philmcc/pgengram/internal/admin"
	"github.com/philmcc/pgengram/internal/migrate"
	"github.com/philmcc/pgengram/internal/testpg"
	"github.com/philmcc/pgengram/migrations"
)

func TestLoadEmbeddedMigrationsAreContiguousAndChecksummed(t *testing.T) {
	migrationSet, err := migrate.Load(migrations.Files)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(migrationSet) == 0 {
		t.Fatal("expected at least one embedded migration")
	}
	for index, migration := range migrationSet {
		if migration.Version != index+1 || len(migration.Checksum) != 64 {
			t.Fatalf("migration %d has version %d checksum %q", index, migration.Version, migration.Checksum)
		}
	}
}

func TestLoadRejectsVersionGap(t *testing.T) {
	_, err := migrate.Load(fstest.MapFS{
		"001_a.sql": {Data: []byte("select 1")},
		"003_c.sql": {Data: []byte("select 1")},
	})
	if err == nil {
		t.Fatal("expected a gap in versions to be rejected")
	}
}

func TestApplyIsIdempotentAndRefusesModifiedOrNewerSchemas(t *testing.T) {
	cluster := testpg.Clusters(t, 1)[0]
	_, adminDSN := testpg.NewDatabase(t, cluster)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)

	migrationSet, err := migrate.Load(migrations.Files)
	if err != nil {
		t.Fatal(err)
	}
	applied, err := migrate.Apply(ctx, conn, migrationSet)
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if len(applied) != len(migrationSet) {
		t.Fatalf("applied %d of %d", len(applied), len(migrationSet))
	}
	appliedAgain, err := migrate.Apply(ctx, conn, migrationSet)
	if err != nil || len(appliedAgain) != 0 {
		t.Fatalf("second apply should be a no-op: applied=%v err=%v", appliedAgain, err)
	}
	if err := migrate.VerifyCurrent(ctx, conn, migrationSet); err != nil {
		t.Fatalf("verify current: %v", err)
	}

	// An older binary (fewer migrations) must refuse a newer database.
	if len(migrationSet) > 1 {
		if _, err := migrate.Apply(ctx, conn, migrationSet[:1]); !errors.Is(err, migrate.ErrSchemaMismatch) {
			t.Fatalf("older binary should refuse newer schema, got %v", err)
		}
	}
	// A modified migration must be refused.
	tampered := append([]migrate.Migration(nil), migrationSet...)
	tampered[0].Checksum = "0000000000000000000000000000000000000000000000000000000000000000"
	if _, err := migrate.Apply(ctx, conn, tampered); !errors.Is(err, migrate.ErrSchemaMismatch) {
		t.Fatalf("tampered checksum should be refused, got %v", err)
	}
}

// A later migration may have replaced what the missing one defines, so
// applying the missing one last would bring the older definition back.
func TestApplyRefusesAMissingVersionBelowAnAppliedOne(t *testing.T) {
	cluster := testpg.Clusters(t, 1)[0]
	_, adminDSN := testpg.NewDatabase(t, cluster)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	migrationSet, err := migrate.Load(migrations.Files)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.Apply(ctx, conn, migrationSet[:10]); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `DELETE FROM engram.schema_migration WHERE migration_version = 7`); err != nil {
		t.Fatal(err)
	}
	applied, err := migrate.Apply(ctx, conn, migrationSet)
	if !errors.Is(err, migrate.ErrMissingMigration) || !strings.Contains(err.Error(), "007") || len(applied) != 0 {
		t.Errorf("want a refusal that names 007 and nothing applied, got %v err=%v", applied, err)
	}
	if err := migrate.VerifyCurrent(ctx, conn, migrationSet[:10]); !errors.Is(err, migrate.ErrMissingMigration) {
		t.Errorf("verify current: want the same refusal, got %v", err)
	}
}

func TestApplyRollsBackFailedMigrationCompletely(t *testing.T) {
	cluster := testpg.Clusters(t, 1)[0]
	_, adminDSN := testpg.NewDatabase(t, cluster)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	migrationSet, err := migrate.Load(migrations.Files)
	if err != nil {
		t.Fatal(err)
	}
	broken := append([]migrate.Migration(nil), migrationSet...)
	broken = append(broken, migrate.Migration{Version: len(broken) + 1, Name: "broken",
		SQL: "CREATE TABLE engram.rollback_probe (probe_id int); SELECT 1/0;", Checksum: "x"})
	if _, err := migrate.Apply(ctx, conn, broken); err == nil {
		t.Fatal("expected the broken migration to fail")
	}
	var probeExists bool
	if err := conn.QueryRow(ctx, `SELECT pg_catalog.to_regclass('engram.rollback_probe') IS NOT NULL`).Scan(&probeExists); err != nil {
		t.Fatal(err)
	}
	if probeExists {
		t.Fatal("failed migration left objects behind")
	}
	if err := migrate.VerifyCurrent(ctx, conn, migrationSet); err != nil {
		t.Fatalf("earlier migrations should remain applied and intact: %v", err)
	}
}

// The third disposable cluster is reserved for this test so that the shared
// pgengram_* roles are created by the non-superuser installer itself, as they
// would be on a managed PostgreSQL service.
func TestApplyWorksForNonSuperuserInstallerWithCreateRole(t *testing.T) {
	cluster := testpg.Clusters(t, 3)[2]
	databaseName, _ := testpg.NewDatabase(t, cluster)
	ctx := context.Background()
	migrationSet, err := migrate.Load(migrations.Files)
	if err != nil {
		t.Fatal(err)
	}
	var installerConnection *pgx.Conn
	testpg.AsInstaller(t, cluster, databaseName, func(installerDSN string) {
		if installerConnection, err = pgx.Connect(ctx, installerDSN); err != nil {
			t.Fatal(err)
		}
		if _, err := migrate.Apply(ctx, installerConnection, migrationSet); err != nil {
			t.Fatalf("non-superuser installer: %v", err)
		}
	})
	defer installerConnection.Close(ctx)

	// The same non-superuser can administer: provision and issue a login that works.
	administrator := admin.New(installerConnection)
	if _, err := administrator.InitDeployment(ctx, "standard"); err != nil {
		t.Fatalf("init deployment: %v", err)
	}
	workspaceID, err := administrator.CreateWorkspace(ctx, "ws-"+testpg.RandomToken(4), "personal")
	if err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	projectID, err := administrator.CreateProject(ctx, workspaceID, "proj", "Project")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	deviceID, err := administrator.RegisterDevice(ctx, workspaceID, "laptop", true)
	if err != nil {
		t.Fatalf("register device: %v", err)
	}
	issued, err := administrator.IssueDeviceLogin(ctx, admin.IssueDeviceLoginParams{WorkspaceID: workspaceID, ProjectID: projectID,
		DeviceID: deviceID, ClientAlias: "client", Capabilities: []string{"read", "write"}})
	if err != nil {
		t.Fatalf("issue login: %v", err)
	}
	runtimeConnection, err := pgx.Connect(ctx, cluster.DSN(issued.LoginName, issued.Password, databaseName, "disable"))
	if err != nil {
		t.Fatalf("runtime login: %v", err)
	}
	defer runtimeConnection.Close(ctx)
	deploymentID, _ := administrator.DeploymentID(ctx)
	var identity []byte
	if err := runtimeConnection.QueryRow(ctx, `SELECT engram.whoami($1::uuid, $2::uuid)`, deploymentID, projectID).Scan(&identity); err != nil {
		t.Fatalf("whoami as runtime login: %v", err)
	}
	// It can also set up a workspace for a host application.
	if _, err := installerConnection.Exec(ctx, `SELECT engram_host.ensure_workspace('team', 'Team')`); err != nil {
		t.Fatalf("ensure workspace as non-superuser: %v", err)
	}
	// The same non-superuser can export and erase: these run with its own
	// rights, so a missing grant or policy would show here and nowhere else.
	var openedJSON []byte
	if err := runtimeConnection.QueryRow(ctx, `SELECT engram.open_case($1::uuid, $2::uuid, $3::jsonb)`, deploymentID, projectID,
		`{"request_id":"11111111-1111-4111-8111-111111111111","title":"lifecycle as a plain installer","next_step":"n","subject":{"kind":"file","key":"a.go"}}`).Scan(&openedJSON); err != nil {
		t.Fatalf("open case: %v", err)
	}
	var opened struct {
		CaseID string `json:"case_id"`
	}
	if err := json.Unmarshal(openedJSON, &opened); err != nil || opened.CaseID == "" {
		t.Fatalf("open case result: %s", openedJSON)
	}
	exportedRecords, err := administrator.ExportProject(ctx, workspaceID, projectID, func(json.RawMessage) error { return nil })
	if err != nil || exportedRecords < 4 {
		t.Fatalf("export as non-superuser: %d records, %v", exportedRecords, err)
	}
	erased, err := administrator.Erase(ctx, admin.ErasureTarget{WorkspaceID: workspaceID, ProjectID: projectID, Kind: "case", TargetID: opened.CaseID})
	if err != nil || erased.Removed["work_case"] != 1 || erased.Removed["subject"] != 1 {
		t.Fatalf("erase as non-superuser: %v %v", erased, err)
	}
	ledger, err := administrator.ErasureLedger(ctx)
	if err != nil {
		t.Fatalf("ledger as non-superuser: %v", err)
	}
	if reapplied, err := administrator.ReapplyErasures(ctx, ledger); err != nil || reapplied.Entries != 1 {
		t.Fatalf("reapply as non-superuser: %v %v", reapplied, err)
	}
	if _, err := administrator.Erase(ctx, admin.ErasureTarget{WorkspaceID: workspaceID, ProjectID: projectID, Kind: "project", TargetID: projectID}); err != nil {
		t.Fatalf("erase project as non-superuser: %v", err)
	}
	if _, err := administrator.RevokeDeviceLogin(ctx, issued.LoginName); err != nil {
		t.Fatalf("revoke: %v", err)
	}
}
