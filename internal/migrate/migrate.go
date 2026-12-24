// Package migrate applies the embedded pgengram migrations with an advisory
// lock, ordered versions, checksums, rollback on error and refusal of unknown
// or newer schemas.
package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// advisoryLockKey serialises concurrent installers on one database, this one
// and the rendered files.
const advisoryLockKey int64 = 0x7067656e6772616d // "pgengram"

// MinimumServerVersionNum is PostgreSQL 16, the lowest supported major.
const MinimumServerVersionNum = 160000

// Migration is one versioned SQL file.
type Migration struct {
	Version  int
	Name     string
	SQL      string
	Checksum string
}

var migrationFileNamePattern = regexp.MustCompile(`^(\d{3})_([a-z0-9_]+)\.sql$`)

// Load reads and orders every migration in the file system.
func Load(migrationFiles fs.FS) ([]Migration, error) {
	entries, err := fs.ReadDir(migrationFiles, ".")
	if err != nil {
		return nil, fmt.Errorf("read migrations: %w", err)
	}
	var loaded []Migration
	for _, entry := range entries {
		match := migrationFileNamePattern.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		body, err := fs.ReadFile(migrationFiles, entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", entry.Name(), err)
		}
		version, _ := strconv.Atoi(match[1])
		digest := sha256.Sum256(body)
		loaded = append(loaded, Migration{Version: version, Name: match[2], SQL: string(body), Checksum: hex.EncodeToString(digest[:])})
	}
	sort.Slice(loaded, func(i, j int) bool { return loaded[i].Version < loaded[j].Version })
	for index, migration := range loaded {
		if migration.Version != index+1 {
			return nil, fmt.Errorf("migration versions must be contiguous from 001; found %03d at position %d", migration.Version, index+1)
		}
	}
	return loaded, nil
}

// LatestVersion returns the highest version in the set, or 0.
func LatestVersion(migrationSet []Migration) int {
	if len(migrationSet) == 0 {
		return 0
	}
	return migrationSet[len(migrationSet)-1].Version
}

// ErrInstallerCapability reports that the connected role cannot install safely.
var ErrInstallerCapability = errors.New("installer capability check failed")

// ErrSchemaMismatch reports an unknown, newer or modified applied migration.
var ErrSchemaMismatch = errors.New("database schema does not match this binary")

// ErrMissingMigration reports a gap: a version that was never applied, below
// one that was.
var ErrMissingMigration = errors.New("a migration is missing below one already applied")

// CheckInstallerCapabilities verifies the server version and that the
// connected role can create roles and schemas. It never relaxes a control.
func CheckInstallerCapabilities(ctx context.Context, conn *pgx.Conn) error {
	var serverVersionNum int
	var isSuperuser, canCreateRole, canCreateInDatabase bool
	err := conn.QueryRow(ctx, `
		SELECT pg_catalog.current_setting('server_version_num')::int,
		       r.rolsuper, r.rolcreaterole,
		       pg_catalog.has_database_privilege(pg_catalog.current_database(), 'CREATE')
		  FROM pg_catalog.pg_roles r WHERE r.rolname = current_user`).
		Scan(&serverVersionNum, &isSuperuser, &canCreateRole, &canCreateInDatabase)
	if err != nil {
		return fmt.Errorf("inspect installer role: %w", err)
	}
	if serverVersionNum < MinimumServerVersionNum {
		return fmt.Errorf("%w: PostgreSQL 16 or newer is required (server_version_num=%d)", ErrInstallerCapability, serverVersionNum)
	}
	if !isSuperuser && !(canCreateRole && canCreateInDatabase) {
		return fmt.Errorf("%w: installer needs superuser, or CREATEROLE plus CREATE on the database", ErrInstallerCapability)
	}
	return nil
}

// Apply brings the database to the latest embedded version and returns the
// versions it applied. Each migration runs in its own transaction.
func Apply(ctx context.Context, conn *pgx.Conn, migrationSet []Migration) ([]int, error) {
	if err := CheckInstallerCapabilities(ctx, conn); err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, `SELECT pg_catalog.pg_advisory_lock($1)`, advisoryLockKey); err != nil {
		return nil, fmt.Errorf("acquire migration lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_catalog.pg_advisory_unlock($1)`, advisoryLockKey)
	}()

	appliedChecksums, err := AppliedChecksums(ctx, conn)
	if err != nil {
		return nil, err
	}
	if err := verifyApplied(appliedChecksums, migrationSet); err != nil {
		return nil, err
	}

	var newlyApplied []int
	for _, migration := range migrationSet {
		if _, alreadyApplied := appliedChecksums[migration.Version]; alreadyApplied {
			continue
		}
		if err := applyOne(ctx, conn, migration); err != nil {
			return newlyApplied, fmt.Errorf("migration %03d_%s rolled back: %w", migration.Version, migration.Name, err)
		}
		newlyApplied = append(newlyApplied, migration.Version)
	}
	return newlyApplied, nil
}

// VerifyCurrent fails unless the database is exactly at the embedded version.
func VerifyCurrent(ctx context.Context, conn *pgx.Conn, migrationSet []Migration) error {
	appliedChecksums, err := AppliedChecksums(ctx, conn)
	if err != nil {
		return err
	}
	if err := verifyApplied(appliedChecksums, migrationSet); err != nil {
		return err
	}
	if len(appliedChecksums) != len(migrationSet) {
		return fmt.Errorf("%w: database is at %d of %d migrations", ErrSchemaMismatch, len(appliedChecksums), len(migrationSet))
	}
	return nil
}

func verifyApplied(appliedChecksums map[int]string, migrationSet []Migration) error {
	embeddedByVersion := make(map[int]Migration, len(migrationSet))
	for _, migration := range migrationSet {
		embeddedByVersion[migration.Version] = migration
	}
	latestApplied := 0
	for appliedVersion, appliedChecksum := range appliedChecksums {
		latestApplied = max(latestApplied, appliedVersion)
		embedded, known := embeddedByVersion[appliedVersion]
		if !known {
			return fmt.Errorf("%w: database has migration %03d that this binary does not know; upgrade the binary", ErrSchemaMismatch, appliedVersion)
		}
		if embedded.Checksum != appliedChecksum {
			return fmt.Errorf("%w: checksum of applied migration %03d differs from this binary", ErrSchemaMismatch, appliedVersion)
		}
	}
	for _, migration := range migrationSet {
		if _, isApplied := appliedChecksums[migration.Version]; !isApplied && migration.Version < latestApplied {
			return fmt.Errorf("%w: %03d_%s is missing and %03d is applied", ErrMissingMigration, migration.Version, migration.Name, latestApplied)
		}
	}
	return nil
}

// AppliedChecksums returns version -> checksum for applied migrations.
func AppliedChecksums(ctx context.Context, conn *pgx.Conn) (map[int]string, error) {
	applied := map[int]string{}
	var migrationTableExists bool
	if err := conn.QueryRow(ctx, `SELECT pg_catalog.to_regclass('engram.schema_migration') IS NOT NULL`).Scan(&migrationTableExists); err != nil {
		return nil, fmt.Errorf("probe migration table: %w", err)
	}
	if !migrationTableExists {
		return applied, nil
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE pgengram_owner`); err != nil {
		return nil, fmt.Errorf("assume owner role: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT migration_version, migration_checksum FROM engram.schema_migration`)
	if err != nil {
		return nil, fmt.Errorf("read applied migrations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var version int
		var checksum string
		if err := rows.Scan(&version, &checksum); err != nil {
			return nil, err
		}
		applied[version] = checksum
	}
	return applied, rows.Err()
}

func applyOne(ctx context.Context, conn *pgx.Conn, migration Migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	// No arguments: the simple protocol runs the whole multi-statement file.
	if _, err := tx.Exec(ctx, migration.SQL); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `RESET ROLE; SET LOCAL ROLE pgengram_owner`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO engram.schema_migration (migration_version, migration_name, migration_checksum) VALUES ($1, $2, $3)`,
		migration.Version, migration.Name, migration.Checksum); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
