package cli

import (
	"os"

	"github.com/philmcc/pgengram/internal/migrate"
	"github.com/philmcc/pgengram/migrations"
)

// runSchemaExport writes the schema as SQL files for psql, for a host
// application that installs pgengram with its own upgrades. It needs no
// database.
func (c *invocation) runSchemaExport(arguments []string) error {
	flags := c.flagSet("schema export")
	directory := flags.String("dir", "", "new or empty directory for the files")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	if *directory == "" {
		return usagef("schema export: --dir is required")
	}
	if err := os.MkdirAll(*directory, 0o755); err != nil {
		return err
	}
	// Files of two versions in one directory would be applied together.
	existing, err := os.ReadDir(*directory)
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		return usagef("schema export: the --dir directory is not empty; choose a new or empty one")
	}
	migrationSet, err := migrate.Load(migrations.Files)
	if err != nil {
		return err
	}
	fileNames, err := migrate.Export(*directory, migrationSet)
	if err != nil {
		return err
	}
	return c.emit(map[string]any{"directory": *directory, "schema_version": migrate.LatestVersion(migrationSet), "files": len(fileNames)})
}
