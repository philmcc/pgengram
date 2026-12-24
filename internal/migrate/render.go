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
// are text rules, not a parser: a migration writes such a grant as one
// statement or as one string that EXECUTE runs.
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

// Render returns the migration as a file for psql: its SQL, followed by its
// entry in the ledger with the checksum of the original. For PostgreSQL 16 and
// later the SQL is unchanged. For 14 and 15 the SET and INHERIT options of role
// grants are removed, and any option it cannot remove is an error. A role is
// then inherited by a login with INHERIT only, and every member may SET ROLE.
func Render(migration Migration, serverMajor int) (string, error) {
	if serverMajor < MinimumRenderedMajor {
		return "", fmt.Errorf("PostgreSQL %d is not supported: %d is the lowest", serverMajor, MinimumRenderedMajor)
	}
	body := migration.SQL
	if serverMajor < 16 {
		body = removableGrantOptions.ReplaceAllString(body, "$1$2")
		for _, grant := range grantWithOptions.FindAllString(lineComment.ReplaceAllString(body, ""), -1) {
			if !knownGrantOption.MatchString(grant) {
				return "", fmt.Errorf("migration %03d_%s has a grant that cannot be written for PostgreSQL %d: %q",
					migration.Version, migration.Name, serverMajor, grant)
			}
		}
	}
	return body + fmt.Sprintf(`
-- The ledger entry, with the checksum of the original %03d_%s.sql.
RESET ROLE;
SET LOCAL ROLE pgengram_owner;
DO $$ BEGIN
  IF current_user <> 'pgengram_owner' THEN
    RAISE EXCEPTION 'pgengram: this file was not applied in one transaction, so its objects have the wrong owner'
      USING HINT = 'Drop the schemas engram, engram_admin and engram_host, or restore the database, and use psql --single-transaction.';
  END IF;
END $$;
INSERT INTO engram.schema_migration (migration_version, migration_name, migration_checksum)
VALUES (%d, '%s', '%s');
RESET ROLE;
`, migration.Version, migration.Name, migration.Version, migration.Name, migration.Checksum), nil
}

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
