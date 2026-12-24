// Package testpg connects tests to the disposable clusters started by
// scripts/testpg.sh. It only ever reads the explicit cluster file named by
// PGENGRAM_TEST_CLUSTER_FILE; it never falls back to DATABASE_URL or PG*
// environment variables.
package testpg

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/philmcc/pgengram/internal/admin"
	"github.com/philmcc/pgengram/internal/migrate"
	"github.com/philmcc/pgengram/migrations"
)

// ClusterFileEnvironmentVariable names the explicit, test-only cluster file.
const ClusterFileEnvironmentVariable = "PGENGRAM_TEST_CLUSTER_FILE"

// RequireDatabaseEnvironmentVariable turns a missing cluster into a failure.
const RequireDatabaseEnvironmentVariable = "PGENGRAM_REQUIRE_DB"

// ClusterInfo describes one disposable PostgreSQL cluster.
type ClusterInfo struct {
	Name     string `json:"name"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
	Major    int    `json:"major"`
	// PoolerPort, when set, is a PgBouncer in transaction mode in front of
	// this cluster. Every login other than the cluster's own administrator
	// then connects through it, as an agent would through a provider's pooler.
	PoolerPort int `json:"pooler_port,omitempty"`
}

// DSN builds a loopback URL for a database on this cluster.
func (c ClusterInfo) DSN(userName, password, databaseName, sslMode string) string {
	port := c.Port
	if c.PoolerPort != 0 && userName != c.User {
		port = c.PoolerPort
	}
	connectionURL := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(userName, password),
		Host:     fmt.Sprintf("%s:%d", c.Host, port),
		Path:     "/" + databaseName,
		RawQuery: "sslmode=" + sslMode,
	}
	return connectionURL.String()
}

// Clusters returns the disposable clusters, skipping the test when none are
// configured unless PGENGRAM_REQUIRE_DB=1, in which case it fails.
func Clusters(t testing.TB, minimumClusterCount int) []ClusterInfo {
	t.Helper()
	clusterFilePath := os.Getenv(ClusterFileEnvironmentVariable)
	missing := func(reason string) []ClusterInfo {
		if os.Getenv(RequireDatabaseEnvironmentVariable) == "1" {
			t.Fatalf("disposable PostgreSQL is required: %s (run `make integration`)", reason)
		}
		t.Skipf("skipping database test: %s (run `make integration`)", reason)
		return nil
	}
	if clusterFilePath == "" {
		return missing(ClusterFileEnvironmentVariable + " is not set")
	}
	contents, err := os.ReadFile(clusterFilePath)
	if err != nil {
		return missing(err.Error())
	}
	var clusters []ClusterInfo
	if err := json.Unmarshal(contents, &clusters); err != nil {
		t.Fatalf("parse cluster file: %v", err)
	}
	if len(clusters) < minimumClusterCount {
		return missing(fmt.Sprintf("need %d clusters, have %d", minimumClusterCount, len(clusters)))
	}
	return clusters
}

// Deployment is one freshly migrated pgengram database.
type Deployment struct {
	Cluster       ClusterInfo
	DatabaseName  string
	AdminDSN      string
	AdminPool     *pgxpool.Pool
	Administrator *admin.Administrator
	DeploymentID  string
}

// RandomToken returns a random lowercase hex token, used for canaries and names.
func RandomToken(byteCount int) string {
	buffer := make([]byte, byteCount)
	if _, err := rand.Read(buffer); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buffer)
}

// NewDatabase creates an empty database on the cluster and drops it at cleanup.
func NewDatabase(t testing.TB, cluster ClusterInfo) (databaseName string, adminDSN string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	databaseName = "pge_test_" + RandomToken(6)
	maintenanceConnection, err := pgx.Connect(ctx, cluster.DSN(cluster.User, cluster.Password, "postgres", "disable"))
	if err != nil {
		t.Fatalf("connect to disposable cluster: %v", err)
	}
	defer maintenanceConnection.Close(ctx)
	if _, err := maintenanceConnection.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{databaseName}.Sanitize()); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		cleanupConnection, err := pgx.Connect(cleanupCtx, cluster.DSN(cluster.User, cluster.Password, "postgres", "disable"))
		if err != nil {
			return
		}
		defer cleanupConnection.Close(cleanupCtx)
		_, _ = cleanupConnection.Exec(cleanupCtx, "DROP DATABASE IF EXISTS "+pgx.Identifier{databaseName}.Sanitize()+" WITH (FORCE)")
	})
	return databaseName, cluster.DSN(cluster.User, cluster.Password, databaseName, "disable")
}

// SupportsDeviceLogins reports whether device and agent logins can be issued
// here. Below PostgreSQL 16 only a host application can use pgengram.
func (c ClusterInfo) SupportsDeviceLogins() bool { return c.Major >= 16 }

// InstallerLoginName is a login with CREATEROLE and without superuser, as an
// owner has on a managed service. All tests of a cluster share it.
const InstallerLoginName = "pge_test_installer"

// AsInstaller lets the installer login create schemas in the database, the
// least it needs, and calls install with its DSN. Test processes run side by
// side, so a lock covers creating the login, not the installation.
func AsInstaller(t testing.TB, cluster ClusterInfo, databaseName string, install func(installerDSN string)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	maintenanceConnection, err := pgx.Connect(ctx, cluster.DSN(cluster.User, cluster.Password, "postgres", "disable"))
	if err != nil {
		t.Fatalf("connect to disposable cluster: %v", err)
	}
	defer maintenanceConnection.Close(ctx)
	for _, statement := range []string{
		`SELECT pg_advisory_lock(hashtext('pgengram test installer'))`,
		`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '` + InstallerLoginName + `') THEN
		   CREATE ROLE ` + InstallerLoginName + ` LOGIN CREATEROLE INHERIT PASSWORD '` + cluster.Password + `'; END IF; END $$`,
		"GRANT CREATE ON DATABASE " + pgx.Identifier{databaseName}.Sanitize() + " TO " + InstallerLoginName,
	} {
		if _, err := maintenanceConnection.Exec(ctx, statement); err != nil {
			t.Fatalf("prepare the installer login: %v", err)
		}
	}
	maintenanceConnection.Close(ctx)
	install(cluster.DSN(InstallerLoginName, cluster.Password, databaseName, "disable"))
}

// MustExportFiles writes the SQL files for psql into a temporary directory.
func MustExportFiles(t testing.TB) (directory string) {
	t.Helper()
	migrationSet, err := migrate.Load(migrations.Files)
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}
	directory = t.TempDir()
	if _, err := migrate.Export(directory, migrationSet); err != nil {
		t.Fatalf("export the schema: %v", err)
	}
	return directory
}

// InstallFromFiles applies the exported files of the directory that are meant
// for this cluster, as a host application would: with the server's own psql, as
// a login that is not a superuser, one transaction per file.
func InstallFromFiles(t testing.TB, cluster ClusterInfo, databaseName, directory string) {
	t.Helper()
	AsInstaller(t, cluster, databaseName, func(string) {
		inContainer := func(arguments ...string) {
			t.Helper()
			command := exec.Command("docker", arguments...)
			command.Env = append(os.Environ(), "PGPASSWORD="+cluster.Password)
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("install from files: %v: %s", err, output)
			}
		}
		containerDirectory := "/tmp/" + databaseName + "_schema"
		inContainer("cp", directory, cluster.Name+":"+containerDirectory)
		inContainer("exec", "-e", "PGPASSWORD", cluster.Name, "sh", "-euc", `
			for file in "$1"/[0-9]*.sql; do
			  case "$file" in *.pg14.sql) major=14 ;; *) major=16 ;; esac
			  [ "$major" = "$4" ] || continue
			  psql -q -h 127.0.0.1 -U "$2" -d "$3" -v ON_ERROR_STOP=1 --single-transaction -f "$file"
			done
			rm -rf "$1"`, "sh", containerDirectory, InstallerLoginName, databaseName, map[bool]string{true: "16", false: "14"}[cluster.SupportsDeviceLogins()])
	})
}

// StartServer starts one more disposable server, empty and with no pgengram
// roles, and removes it at cleanup. The purpose keeps the names of two apart.
func StartServer(t testing.TB, purpose string, serverMajor int) ClusterInfo {
	t.Helper()
	stateDirectory := t.TempDir()
	run := func(arguments ...string) error {
		command := exec.Command("scripts/testpg.sh", arguments...)
		command.Env = append(os.Environ(), "PGENGRAM_TEST_PREFIX="+Clusters(t, 1)[0].Name+"-"+purpose, "PGENGRAM_TEST_STATE_DIR="+stateDirectory)
		output, err := command.CombinedOutput()
		if err != nil {
			return fmt.Errorf("testpg.sh %v: %w: %s", arguments, err, output)
		}
		return nil
	}
	t.Cleanup(func() {
		if err := run("down"); err != nil {
			t.Error(err)
		}
	})
	if err := run("up", fmt.Sprint(serverMajor), "1"); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(stateDirectory, "clusters.json"))
	if err != nil {
		t.Fatal(err)
	}
	var clusters []ClusterInfo
	if err := json.Unmarshal(contents, &clusters); err != nil || len(clusters) != 1 {
		t.Fatalf("parse cluster file: %d clusters, %v", len(clusters), err)
	}
	return clusters[0]
}

// ContainerAddress returns the address at which other containers reach the server.
func ContainerAddress(t testing.TB, cluster ClusterInfo) string {
	t.Helper()
	output, err := exec.Command("docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", cluster.Name).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(output))
}

// NewMigratedDatabase creates a database and applies every migration, from
// the exported files below PostgreSQL 16, but does not initialise the
// deployment, so DeploymentID is empty.
func NewMigratedDatabase(t testing.TB, cluster ClusterInfo) *Deployment {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	databaseName, adminDSN := NewDatabase(t, cluster)
	installerConnection, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect installer: %v", err)
	}
	if !cluster.SupportsDeviceLogins() {
		// The installer refuses such a server, so these come from the files.
		installerConnection.Close(ctx)
		InstallFromFiles(t, cluster, databaseName, MustExportFiles(t))
		adminPool := OpenPool(t, adminDSN)
		return &Deployment{Cluster: cluster, DatabaseName: databaseName, AdminDSN: adminDSN, AdminPool: adminPool,
			Administrator: admin.New(adminPool)}
	}
	migrationSet, err := migrate.Load(migrations.Files)
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}
	if _, err := migrate.Apply(ctx, installerConnection, migrationSet); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	installerConnection.Close(ctx)

	adminPool := OpenPool(t, adminDSN)
	return &Deployment{Cluster: cluster, DatabaseName: databaseName, AdminDSN: adminDSN, AdminPool: adminPool,
		Administrator: admin.New(adminPool)}
}

// NewDeployment creates a database, applies every migration and initialises
// the deployment in the given mode ("standard" or "strict").
func NewDeployment(t testing.TB, cluster ClusterInfo, deploymentMode string) *Deployment {
	t.Helper()
	deployment := NewMigratedDatabase(t, cluster)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	deploymentID, err := deployment.Administrator.InitDeployment(ctx, deploymentMode)
	if err != nil {
		t.Fatalf("init deployment: %v", err)
	}
	deployment.DeploymentID = deploymentID
	return deployment
}

// OpenPool opens a small pool that is closed at test cleanup.
func OpenPool(t testing.TB, dsn string) *pgxpool.Pool {
	t.Helper()
	poolConfig, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse test DSN: %v", err)
	}
	poolConfig.MaxConns = 4
	poolConfig.MinConns = 0
	// The same mode as pgconnect.OpenRuntimePool, so the suites exercise what
	// a real client sends, including through a pooler.
	poolConfig.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheDescribe
	pool, err := pgxpool.NewWithConfig(context.Background(), poolConfig)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Scope is a provisioned workspace and project.
type Scope struct {
	WorkspaceID string
	ProjectID   string
}

// RuntimeLogin is a real scoped PostgreSQL login with its own pool.
type RuntimeLogin struct {
	LoginName   string
	Password    string
	DSN         string
	Pool        *pgxpool.Pool
	Scope       Scope
	DeviceID    string
	PrincipalID string
}

// MustWorkspace creates a workspace with a random unique name.
func (d *Deployment) MustWorkspace(t testing.TB, workspacePolicy string) string {
	t.Helper()
	workspaceID, err := d.Administrator.CreateWorkspace(context.Background(), "ws-"+RandomToken(6), workspacePolicy)
	if err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	return workspaceID
}

// MustProject creates a project.
func (d *Deployment) MustProject(t testing.TB, workspaceID, externalKey, projectTitle string) Scope {
	t.Helper()
	projectID, err := d.Administrator.CreateProject(context.Background(), workspaceID, externalKey, projectTitle)
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return Scope{WorkspaceID: workspaceID, ProjectID: projectID}
}

// MustDevice registers a device.
func (d *Deployment) MustDevice(t testing.TB, workspaceID, deviceAlias string, allowsBorrowedReads bool) string {
	t.Helper()
	deviceID, err := d.Administrator.RegisterDevice(context.Background(), workspaceID, deviceAlias, allowsBorrowedReads)
	if err != nil {
		t.Fatalf("register device: %v", err)
	}
	return deviceID
}

// MustLogin issues a real login for the scope and opens a pool as that login.
func (d *Deployment) MustLogin(t testing.TB, scope Scope, deviceID, clientAlias string, capabilities ...string) *RuntimeLogin {
	t.Helper()
	if len(capabilities) == 0 {
		capabilities = []string{"read", "write"}
	}
	issued, err := d.Administrator.IssueDeviceLogin(context.Background(), admin.IssueDeviceLoginParams{
		WorkspaceID: scope.WorkspaceID, ProjectID: scope.ProjectID, DeviceID: deviceID,
		ClientAlias: clientAlias, Capabilities: capabilities,
	})
	if err != nil {
		t.Fatalf("issue device login: %v", err)
	}
	dsn := d.Cluster.DSN(issued.LoginName, issued.Password, d.DatabaseName, "disable")
	return &RuntimeLogin{LoginName: issued.LoginName, Password: issued.Password, DSN: dsn, Pool: OpenPool(t, dsn),
		Scope: scope, DeviceID: deviceID, PrincipalID: issued.PrincipalID}
}

// RandomUUID returns a random version 4 UUID.
func RandomUUID() string {
	token := RandomToken(16)
	return token[0:8] + "-" + token[8:12] + "-4" + token[13:16] + "-a" + token[17:20] + "-" + token[20:32]
}

// AgentLogin is a workspace-scoped agent login with an open pool.
type AgentLogin struct {
	LoginName   string
	Password    string
	DSN         string
	Pool        *pgxpool.Pool
	WorkspaceID string
	DeviceID    string
	PrincipalID string
}

// MustAgentLogin issues a real agent login and opens a pool as that login.
func (d *Deployment) MustAgentLogin(t testing.TB, workspaceID, deviceID, agentKind string, capabilities ...string) *AgentLogin {
	t.Helper()
	if len(capabilities) == 0 {
		capabilities = []string{"read", "write"}
	}
	issued, err := d.Administrator.IssueAgentLogin(context.Background(), admin.IssueAgentLoginParams{
		WorkspaceID: workspaceID, DeviceID: deviceID, AgentKind: agentKind, Capabilities: capabilities,
	})
	if err != nil {
		t.Fatalf("issue agent login: %v", err)
	}
	dsn := d.Cluster.DSN(issued.LoginName, issued.Password, d.DatabaseName, "disable")
	return &AgentLogin{LoginName: issued.LoginName, Password: issued.Password, DSN: dsn, Pool: OpenPool(t, dsn),
		WorkspaceID: workspaceID, DeviceID: deviceID, PrincipalID: issued.PrincipalID}
}

// MustPlainLogin creates a login with no pgengram role and opens a pool as it.
func (d *Deployment) MustPlainLogin(t testing.TB) *pgxpool.Pool {
	t.Helper()
	return OpenPool(t, d.createLogin(t, ""))
}

// MustHostLogin creates the login of a host application, a member of
// pgengram_host, and opens a pool as that login.
func (d *Deployment) MustHostLogin(t testing.TB) *pgxpool.Pool {
	t.Helper()
	return OpenPool(t, d.createLogin(t, "pgengram_host"))
}

// createLogin creates a login that inherits groupRole, when one is given, and
// returns its DSN.
func (d *Deployment) createLogin(t testing.TB, groupRole string) string {
	t.Helper()
	loginName, password := "test_login_"+RandomToken(8), RandomToken(16)
	statements := []string{"CREATE ROLE " + loginName + " LOGIN INHERIT PASSWORD '" + password + "'"}
	if groupRole != "" {
		statements = append(statements, "GRANT "+groupRole+" TO "+loginName)
	}
	for _, statement := range statements {
		if _, err := d.AdminPool.Exec(context.Background(), statement); err != nil {
			t.Fatalf("create login in group %q: %v", groupRole, err)
		}
	}
	return d.Cluster.DSN(loginName, password, d.DatabaseName, "disable")
}
