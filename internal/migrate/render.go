package migrate

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// MinimumRenderedMajor is the lowest PostgreSQL major the SQL files can be
// rendered for. Below 16 they support host applications only.
const MinimumRenderedMajor = 14

// ExportReadme is written beside the exported files.
//
//go:embed schema_readme.md
var ExportReadme string

// PostgreSQL 16 added SET and INHERIT options to the grant of a role. These
// are text rules, not a parser, so migrations keep to a convention: such a
// grant is one statement, or one string that EXECUTE runs, with its options
// spelled out in it. Never build the options from a variable, and never write
// "--" in a string that holds a grant: neither would be found here.
var (
	// removableGrantOptions is a grant whose options are all SET or INHERIT.
	removableGrantOptions = regexp.MustCompile(`(?i)(\bGRANT\s[^;']*?\sTO\s[^;']*?)\s+WITH` +
		`\s+(?:SET|INHERIT)\s+(?:OPTION|TRUE|FALSE)(?:\s*,\s*(?:SET|INHERIT)\s+(?:OPTION|TRUE|FALSE))*\s*([;'])`)
	// grantWithOptions is any grant that still has a WITH, and what follows it.
	grantWithOptions = regexp.MustCompile(`(?i)\bGRANT\s[^;]*?\bWITH\b[^;]*`)
	// knownGrantOption is the one form of WITH that PostgreSQL 14 accepts too.
	knownGrantOption = regexp.MustCompile(`(?i)\bWITH\s+(?:GRANT|ADMIN)\s+OPTION[\s']*$`)
	lineComment      = regexp.MustCompile(`--[^\n]*`)
)

// Render returns the migration as a file for psql: checks that stop it before
// it changes anything, its SQL, and its entry in the ledger with the checksum
// of the original. For PostgreSQL 16 and later the SQL is unchanged. For 14 and
// 15 the SET and INHERIT options of role grants are removed, and any option it
// cannot remove is an error. A role is then inherited by a login with INHERIT
// only, and every member may SET ROLE, so such a file refuses to run on 16.
func Render(migration Migration, serverMajor int) (string, error) {
	if serverMajor < MinimumRenderedMajor {
		return "", fmt.Errorf("PostgreSQL %d is not supported: %d is the lowest", serverMajor, MinimumRenderedMajor)
	}
	body := migration.SQL
	baseName := fmt.Sprintf("%03d_%s", migration.Version, migration.Name)
	wrongServer, advice := "< 160000", "is for PostgreSQL 16 or newer; on 14 and 15 use "+baseName+".pg14.sql"
	if serverMajor < 16 {
		wrongServer, advice = "NOT BETWEEN 140000 AND 159999", "is for PostgreSQL 14 and 15 only; on 16 and later use "+baseName+".sql"
		body = removableGrantOptions.ReplaceAllString(body, "$1$2")
		for _, grant := range grantWithOptions.FindAllString(lineComment.ReplaceAllString(body, ""), -1) {
			if !knownGrantOption.MatchString(grant) {
				return "", fmt.Errorf("migration %s has a grant that cannot be written for PostgreSQL %d: %q", baseName, serverMajor, grant)
			}
		}
	}
	return fmt.Sprintf(checksBefore, wrongServer, advice, advisoryLockKey, migration.Version, baseName, migration.Checksum) + body +
		fmt.Sprintf(ledgerEntry, baseName, migration.Version, migration.Name, migration.Checksum), nil
}

const (
	// checksBefore uses that SET LOCAL has no effect outside a transaction.
	// READ COMMITTED lets it see what another installer committed while it
	// waited for the lock.
	checksBefore = `-- Checks before anything is changed: the server version, one transaction, no
-- other installer at work, and every earlier file applied.
SET TRANSACTION ISOLATION LEVEL READ COMMITTED;
SET LOCAL pgengram.is_in_transaction = 'yes';
DO $$
DECLARE
  has_ledger boolean;
  recorded_checksum text;
  is_next boolean;
BEGIN
  IF pg_catalog.current_setting('server_version_num')::integer %[1]s THEN
    RAISE EXCEPTION 'pgengram: this file %[2]s';
  END IF;
  IF pg_catalog.current_setting('pgengram.is_in_transaction', true) IS DISTINCT FROM 'yes' THEN
    RAISE EXCEPTION 'pgengram: apply this file in one transaction, with psql --single-transaction';
  END IF;

  -- The lock of the pgengram installer, held until this transaction ends.
  PERFORM pg_catalog.pg_advisory_xact_lock(%[3]d);

  SELECT count(*) > 0 INTO has_ledger
    FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
   WHERE n.nspname = 'engram' AND c.relname = 'schema_migration';
  is_next := NOT has_ledger AND %[4]d = 1;
  IF has_ledger THEN
    SET LOCAL ROLE pgengram_owner;
    SELECT m.migration_checksum INTO recorded_checksum FROM engram.schema_migration m WHERE m.migration_version = %[4]d;
    IF recorded_checksum = '%[6]s' THEN
      RAISE EXCEPTION 'pgengram: %[5]s is already applied' USING ERRCODE = 'PE008';
    ELSIF recorded_checksum IS NOT NULL THEN
      RAISE EXCEPTION 'pgengram: version %[4]d is already applied, with other contents than %[5]s';
    END IF;
    SELECT count(*) = %[4]d - 1 AND max(m.migration_version) = %[4]d - 1 INTO is_next FROM engram.schema_migration m;
    RESET ROLE;
  END IF;
  IF is_next IS NOT TRUE THEN
    RAISE EXCEPTION 'pgengram: apply the files in order: %[5]s must directly follow the versions already applied, with none missing';
  END IF;
END $$;
-- The migration.
`
	// ledgerEntry checks the role again, in the statement that records the
	// file: without ON_ERROR_STOP psql goes on after the checks above.
	ledgerEntry = `
-- The ledger entry, with the checksum of the original %s.sql.
RESET ROLE;
SET LOCAL ROLE pgengram_owner;
DO $$ BEGIN
  IF current_user <> 'pgengram_owner' THEN
    RAISE EXCEPTION 'pgengram: this file was not applied in one transaction and is not recorded'
      USING HINT = 'See "Install" and "Upgrade" in the guide for host applications.';
  END IF;
  INSERT INTO engram.schema_migration (migration_version, migration_name, migration_checksum)
  VALUES (%d, '%s', '%s');
END $$;
RESET ROLE;
`
)

// Export writes every migration into the directory, which must exist: one file
// for PostgreSQL 16 and later, one for 14 and 15, a manifest with checksums of
// both, and a README. It returns the names of the files.
func Export(directory string, migrationSet []Migration) ([]string, error) {
	var fileNames []string
	write := func(fileName, contents string) error {
		fileNames = append(fileNames, fileName)
		return os.WriteFile(filepath.Join(directory, fileName), []byte(contents), 0o644)
	}
	var manifest strings.Builder
	for _, migration := range migrationSet {
		baseName := fmt.Sprintf("%03d_%s", migration.Version, migration.Name)
		fmt.Fprintf(&manifest, "%d\t%s\t%s", migration.Version, migration.Name, migration.Checksum)
		for _, target := range []struct {
			serverMajor int
			suffix      string
		}{{16, ".sql"}, {14, ".pg14.sql"}} {
			rendered, err := Render(migration, target.serverMajor)
			if err != nil {
				return nil, err
			}
			if err := write(baseName+target.suffix, rendered); err != nil {
				return nil, err
			}
			digest := sha256.Sum256([]byte(rendered))
			manifest.WriteString("\t" + hex.EncodeToString(digest[:]))
		}
		manifest.WriteString("\n")
	}
	if err := write("manifest.tsv", manifest.String()); err != nil {
		return nil, err
	}
	return fileNames, write("README.md", ExportReadme)
}
