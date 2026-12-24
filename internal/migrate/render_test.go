package migrate_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/philmcc/pgengram/internal/migrate"
	"github.com/philmcc/pgengram/migrations"
)

func loadMigrations(t *testing.T) []migrate.Migration {
	t.Helper()
	migrationSet, err := migrate.Load(migrations.Files)
	if err != nil {
		t.Fatal(err)
	}
	return migrationSet
}

func mustRender(t *testing.T, migration migrate.Migration, serverMajor int) string {
	t.Helper()
	rendered, err := migrate.Render(migration, serverMajor)
	if err != nil {
		t.Fatalf("render %03d for %d: %v", migration.Version, serverMajor, err)
	}
	return rendered
}

// The original file is in the rendered one unchanged, byte for byte. Before it
// there are only checks, which change nothing, after it only the ledger entry.
func TestRenderKeepsPostgreSQL16BodiesByteIdentical(t *testing.T) {
	changesSomething := regexp.MustCompile(`(?i)\b(CREATE|ALTER|DROP|GRANT|REVOKE|INSERT|UPDATE|DELETE|EXECUTE)\b`)
	for _, migration := range loadMigrations(t) {
		for _, serverMajor := range []int{16, 17, 18} {
			before, after, isUnchanged := strings.Cut(mustRender(t, migration, serverMajor), migration.SQL)
			if !isUnchanged {
				t.Fatalf("%03d for %d: the body was changed", migration.Version, serverMajor)
			}
			if !strings.HasPrefix(before, "-- Checks before anything is changed") || !strings.HasSuffix(before, "END $$;\n-- The migration.\n") || changesSomething.MatchString(before) {
				t.Errorf("%03d for %d: want only the checks before the body, got %s", migration.Version, serverMajor, before)
			}
			// In this order: what needs no lock, the lock, the ledger.
			position := -1
			for _, check := range []string{"server_version_num", "is_in_transaction', true", "pg_advisory_xact_lock(8099553979705483629)", "FROM engram.schema_migration"} {
				next := strings.Index(before, check)
				if next <= position {
					t.Errorf("%03d for %d: %q is missing or out of order", migration.Version, serverMajor, check)
				}
				position = next
			}
			if !strings.HasPrefix(after, "\n-- The ledger entry") || !strings.Contains(after, "INSERT INTO engram.schema_migration") || !strings.Contains(after, "'"+migration.Name+"'") || !strings.Contains(after, "'"+migration.Checksum+"'") {
				t.Errorf("%03d for %d: the ledger entry is incomplete: %s", migration.Version, serverMajor, after)
			}
		}
	}
}

func TestRenderRemovesEveryGrantOptionForPostgreSQL14(t *testing.T) {
	// The options as they are written in the migrations, found without the rule under test.
	grantOption := regexp.MustCompile(` WITH (SET|INHERIT) (TRUE|FALSE), (SET|INHERIT) (TRUE|FALSE)`)
	optionsRemoved := 0
	for _, migration := range loadMigrations(t) {
		for _, serverMajor := range []int{14, 15} {
			rendered := mustRender(t, migration, serverMajor)
			_, rendered, hasChecks := strings.Cut(rendered, "\n-- The migration.\n")
			if !hasChecks {
				t.Fatalf("%03d for %d: the checks before the body are missing", migration.Version, serverMajor)
			}
			body, ledgerInsert, isRecorded := strings.Cut(rendered, "\n-- The ledger entry")
			if !isRecorded || !strings.Contains(ledgerInsert, "'"+migration.Checksum+"'") {
				t.Fatalf("%03d for %d: the ledger must keep the checksum of the original file", migration.Version, serverMajor)
			}
			if want := grantOption.ReplaceAllString(migration.SQL, ""); strings.TrimRight(body, "\n") != strings.TrimRight(want, "\n") {
				t.Errorf("%03d for %d: something other than the grant options was changed", migration.Version, serverMajor)
			}
		}
		optionsRemoved += len(grantOption.FindAllString(migration.SQL, -1))
	}
	if optionsRemoved != 7 {
		t.Errorf("control: want 7 grants with options in the migrations, found %d", optionsRemoved)
	}
}

func TestRenderFailsOnAGrantOptionItCannotRemove(t *testing.T) {
	render := func(sql string, serverMajor int) (string, error) {
		return migrate.Render(migrate.Migration{Version: 1, Name: "probe", SQL: sql, Checksum: "c"}, serverMajor)
	}
	for _, unremovable := range []string{
		"GRANT a TO b WITH ADMIN TRUE, SET FALSE;",
		"GRANT a TO b WITH ADMIN OPTION, INHERIT FALSE;",
		"GRANT a TO b WITH ADMIN TRUE;",
		"GRANT a TO b WITH SET TRUE, ADMIN FALSE;",
		"EXECUTE format('GRANT a TO %I ' || 'WITH SET FALSE', b);",
		"EXECUTE format('GRANT a TO %I WITH %s', b, options);",
		"GRANT a TO b WITH /* why */ SET FALSE;",
		"grant a to b with admin true, set false;",
	} {
		if rendered, err := render(unremovable, 14); err == nil {
			t.Errorf("%s must be refused, got %s", unremovable, rendered)
		}
		if _, err := render(unremovable, 16); err != nil {
			t.Errorf("%s for 16: %v", unremovable, err)
		}
	}
	for sql, want := range map[string]string{
		"GRANT a, b TO c, d WITH INHERIT FALSE;":                  "GRANT a, b TO c, d;",
		"grant a to b\n  with set false , inherit true;":          "grant a to b;",
		"GRANT a TO b WITH SET OPTION;":                           "GRANT a TO b;",
		"GRANT a TO b WITH ADMIN OPTION;":                         "GRANT a TO b WITH ADMIN OPTION;",
		"GRANT SELECT ON t TO b WITH GRANT OPTION;":               "GRANT SELECT ON t TO b WITH GRANT OPTION;",
		"-- a grant with set false\nGRANT a TO b;\nSELECT 'set';": "-- a grant with set false\nGRANT a TO b;\nSELECT 'set';",
	} {
		if rendered, err := render(sql, 15); err != nil || !strings.Contains(rendered, "\n-- The migration.\n"+want+"\n") {
			t.Errorf("%s: want %s, got %s err=%v", sql, want, rendered, err)
		}
	}
	if _, err := render("SELECT 1;", 13); err == nil {
		t.Error("PostgreSQL 13 must be refused")
	}
}
