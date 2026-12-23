package pgengram_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/admin"
	"github.com/philmcc/pgengram/internal/testpg"
)

// newRequestID returns a random UUIDv4 string.
func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// canary returns a unique random marker that tests search for in foreign output.
// It is one alphanumeric token, so two canaries never share a search word.
func canary(label string) string {
	var compact []rune
	for _, character := range label {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') || (character >= '0' && character <= '9') {
			compact = append(compact, character)
		}
	}
	return "canary" + string(compact) + testpg.RandomToken(8)
}

func testContext(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func clientFor(t testing.TB, deployment *testpg.Deployment, login *testpg.RuntimeLogin) *pgengram.Client {
	t.Helper()
	client, err := pgengram.New(login.Pool, pgengram.Binding{DeploymentID: deployment.DeploymentID, ProjectID: login.Scope.ProjectID})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return client
}

// singleProject provisions one personal workspace, project, device and a
// read/write/verify login, the common starting point of ledger tests.
type singleProject struct {
	Deployment *testpg.Deployment
	Scope      testpg.Scope
	DeviceID   string
	Login      *testpg.RuntimeLogin
	Client     *pgengram.Client
}

func newSingleProject(t testing.TB) *singleProject {
	t.Helper()
	cluster := testpg.Clusters(t, 1)[0]
	deployment := testpg.NewDeployment(t, cluster, "standard")
	workspaceID := deployment.MustWorkspace(t, "personal")
	scope := deployment.MustProject(t, workspaceID, "compiler", "Compiler")
	deviceID := deployment.MustDevice(t, workspaceID, "laptop", true)
	login := deployment.MustLogin(t, scope, deviceID, "claude-code", "read", "write", "verify")
	return &singleProject{Deployment: deployment, Scope: scope, DeviceID: deviceID, Login: login, Client: clientFor(t, deployment, login)}
}

func mustOpenCase(t testing.TB, ctx context.Context, client *pgengram.Client, title string) *pgengram.CaseReceipt {
	t.Helper()
	receipt, err := client.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: title,
		Subject: &pgengram.SubjectRef{Kind: "repo", Key: "fixture"}})
	if err != nil {
		t.Fatalf("open case: %v", err)
	}
	return receipt
}

// isSQLState reports whether err is a PostgreSQL error with this SQLSTATE.
func isSQLState(err error, sqlState string) bool {
	var databaseError *pgconn.PgError
	return errors.As(err, &databaseError) && databaseError.Code == sqlState
}

// pgxConnect opens one plain connection, for tests that expect login failure.
func pgxConnect(ctx context.Context, dsn string) (*pgx.Conn, error) {
	return pgx.Connect(ctx, dsn)
}

// adminAgentParams is the default agent login request for a workspace device.
func adminAgentParams(workspaceID, deviceID string) admin.IssueAgentLoginParams {
	return admin.IssueAgentLoginParams{WorkspaceID: workspaceID, DeviceID: deviceID, AgentKind: "claude-code",
		Capabilities: []string{"read", "write"}}
}
