package pgengram_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/testpg"
)

// checkoutKey returns a well-formed hashed project key for a label.
func checkoutKey(label string) string {
	digest := sha256.Sum256([]byte(label))
	return "git:" + hex.EncodeToString(digest[:])
}

// agentFixture is one personal workspace, a device and an agent login.
type agentFixture struct {
	Deployment  *testpg.Deployment
	WorkspaceID string
	DeviceID    string
	Login       *testpg.AgentLogin
	Agent       *pgengram.AgentClient
}

func newAgentFixture(t testing.TB, deployment *testpg.Deployment, workspacePolicy, agentKind string) *agentFixture {
	t.Helper()
	workspaceID := deployment.MustWorkspace(t, workspacePolicy)
	deviceID := deployment.MustDevice(t, workspaceID, "device-"+testpg.RandomToken(4), true)
	login := deployment.MustAgentLogin(t, workspaceID, deviceID, agentKind)
	agent, err := pgengram.NewAgentClient(login.Pool, deployment.DeploymentID)
	if err != nil {
		t.Fatalf("new agent client: %v", err)
	}
	return &agentFixture{Deployment: deployment, WorkspaceID: workspaceID, DeviceID: deviceID, Login: login, Agent: agent}
}

func (f *agentFixture) mustEnrol(t testing.TB, label string) (*pgengram.Client, string) {
	t.Helper()
	enrolled, err := f.Agent.EnrolProject(testContext(t), pgengram.EnrolProjectInput{ProjectKey: checkoutKey(label), ProjectTitle: label})
	if err != nil {
		t.Fatalf("enrol %s: %v", label, err)
	}
	client, err := f.Agent.ForProject(enrolled.ProjectID)
	if err != nil {
		t.Fatalf("project client: %v", err)
	}
	return client, enrolled.ProjectID
}

func standardDeployment(t testing.TB) *testpg.Deployment {
	t.Helper()
	return testpg.NewDeployment(t, testpg.Clusters(t, 1)[0], "standard")
}

func TestAgentLoginEnrolsAProjectOnceAndWritesToIt(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	ctx := testContext(t)

	identity, err := fixture.Agent.WhoAmI(ctx)
	if err != nil {
		t.Fatalf("agent whoami: %v", err)
	}
	if identity.WorkspaceID != fixture.WorkspaceID || identity.AgentKind != "claude-code" || !identity.EnrolmentAvailable {
		t.Fatalf("unexpected agent identity: %+v", identity)
	}

	first, err := fixture.Agent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: checkoutKey("alpha"), ProjectTitle: "alpha"})
	if err != nil {
		t.Fatalf("first enrolment: %v", err)
	}
	second, err := fixture.Agent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: checkoutKey("alpha"), ProjectTitle: "renamed"})
	if err != nil {
		t.Fatalf("second enrolment: %v", err)
	}
	if !first.Created || second.Created || first.ProjectID != second.ProjectID {
		t.Fatalf("enrolment must create once and then find the same project: %+v then %+v", first, second)
	}

	client, err := fixture.Agent.ForProject(first.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	projectIdentity, err := client.WhoAmI(ctx)
	if err != nil {
		t.Fatalf("project whoami through the agent login: %v", err)
	}
	if projectIdentity.ProjectID != first.ProjectID || projectIdentity.ProjectTitle != "alpha" || projectIdentity.ClientAlias != "claude-code" {
		t.Fatalf("unexpected project identity: %+v", projectIdentity)
	}
	receipt, err := client.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "case written by an agent login"})
	if err != nil {
		t.Fatalf("open case through the agent login: %v", err)
	}
	detail, err := client.GetCase(ctx, pgengram.GetCaseInput{CaseID: receipt.CaseID})
	if err != nil || detail.Case.Title != "case written by an agent login" {
		t.Fatalf("read back the case: %v %+v", err, detail)
	}
}

func TestAgentLoginSeesEachEnrolledProjectSeparately(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	ctx := testContext(t)
	alpha, _ := fixture.mustEnrol(t, "alpha")
	beta, _ := fixture.mustEnrol(t, "beta")
	marker := canary("alphaonly")
	if _, err := alpha.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "alpha " + marker}); err != nil {
		t.Fatal(err)
	}
	result, err := beta.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: marker})
	if err != nil {
		t.Fatalf("search in beta: %v", err)
	}
	encoded, _ := json.Marshal(result)
	if strings.Contains(string(encoded), marker) {
		t.Fatalf("a call naming project beta returned project alpha's content: %s", encoded)
	}
}

func TestAgentLoginCannotReachAnExplicitProjectEvenWithItsID(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	explicit := deployment.MustProject(t, fixture.WorkspaceID, "finance", "finance")
	owner := deployment.MustLogin(t, explicit, fixture.DeviceID, "owner-client")
	ownerClient := clientFor(t, deployment, owner)
	marker := canary("finance")
	if _, err := ownerClient.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "private " + marker}); err != nil {
		t.Fatal(err)
	}

	intruder, err := fixture.Agent.ForProject(explicit.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := intruder.WhoAmI(ctx); !errors.Is(err, pgengram.ErrAccessDenied) {
		t.Fatalf("whoami on an explicit project must be denied, got %v", err)
	}
	if _, err := intruder.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: marker}); !errors.Is(err, pgengram.ErrAccessDenied) {
		t.Fatalf("search on an explicit project must be denied, got %v", err)
	}
	if _, err := intruder.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "x"}); !errors.Is(err, pgengram.ErrAccessDenied) {
		t.Fatalf("write to an explicit project must be denied, got %v", err)
	}
	// Enrolling under the explicit project's own key must not reveal or reuse it.
	if _, err := fixture.Agent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: "finance", ProjectTitle: "finance"}); err == nil {
		t.Fatal("a non-hashed key must be refused")
	}
}

func TestAgentLoginCannotReachAnotherWorkspaceWithTheSameProjectKey(t *testing.T) {
	deployment := standardDeployment(t)
	personal := newAgentFixture(t, deployment, "personal", "claude-code")
	employer := newAgentFixture(t, deployment, "restricted", "claude-code")
	ctx := testContext(t)

	personalClient, personalProjectID := personal.mustEnrol(t, "same-repository")
	employerClient, employerProjectID := employer.mustEnrol(t, "same-repository")
	if personalProjectID == employerProjectID {
		t.Fatal("the same key in two workspaces must be two projects")
	}
	marker := canary("employer")
	if _, err := employerClient.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "employer " + marker}); err != nil {
		t.Fatal(err)
	}
	result, err := personalClient.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: marker})
	if err != nil {
		t.Fatal(err)
	}
	if encoded, _ := json.Marshal(result); strings.Contains(string(encoded), marker) {
		t.Fatalf("personal login read employer content: %s", encoded)
	}
	crossing, _ := personal.Agent.ForProject(employerProjectID)
	if _, err := crossing.WhoAmI(ctx); !errors.Is(err, pgengram.ErrAccessDenied) {
		t.Fatalf("naming another workspace's project must be denied, got %v", err)
	}
	if _, err := crossing.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "x"}); !errors.Is(err, pgengram.ErrAccessDenied) {
		t.Fatalf("writing to another workspace's project must be denied, got %v", err)
	}
}

func TestAgentLoginCannotUseAProjectItHasNotEnrolled(t *testing.T) {
	deployment := standardDeployment(t)
	first := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	_, projectID := first.mustEnrol(t, "alpha")

	// A second agent login in the same workspace that never enrolled alpha.
	secondLogin := deployment.MustAgentLogin(t, first.WorkspaceID, first.DeviceID, "codex")
	secondAgent, _ := pgengram.NewAgentClient(secondLogin.Pool, deployment.DeploymentID)
	stranger, _ := secondAgent.ForProject(projectID)
	if _, err := stranger.WhoAmI(ctx); !errors.Is(err, pgengram.ErrAccessDenied) {
		t.Fatalf("an agent login with no grant must be denied, got %v", err)
	}
	// Once it enrols the same checkout it shares the project.
	enrolled, err := secondAgent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: checkoutKey("alpha"), ProjectTitle: "alpha"})
	if err != nil || enrolled.ProjectID != projectID || enrolled.Created {
		t.Fatalf("second agent must join the same project: %+v %v", enrolled, err)
	}
	if _, err := stranger.WhoAmI(ctx); err != nil {
		t.Fatalf("after enrolment the second agent must reach it: %v", err)
	}
}

func TestSettingThePinnedProjectByHandGainsNothing(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	alpha, alphaID := fixture.mustEnrol(t, "alpha")
	_, betaID := fixture.mustEnrol(t, "beta")
	explicit := deployment.MustProject(t, fixture.WorkspaceID, "closed", "closed")
	marker := canary("pinned")
	if _, err := alpha.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "alpha " + marker}); err != nil {
		t.Fatal(err)
	}

	connection, err := fixture.Login.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()

	// Session-level pin to alpha, then a call that names beta: the call's own
	// argument must win, so alpha's content stays out.
	if _, err := connection.Exec(ctx, `SELECT set_config('engram.pinned_project', $1, false)`, alphaID); err != nil {
		t.Fatal(err)
	}
	var resultJSON []byte
	err = connection.QueryRow(ctx, `SELECT engram.search_memory($1::uuid, $2::uuid, $3::jsonb)`,
		deployment.DeploymentID, betaID, fmt.Sprintf(`{"query": %q}`, marker)).Scan(&resultJSON)
	if err != nil {
		t.Fatalf("search naming beta: %v", err)
	}
	if strings.Contains(string(resultJSON), marker) {
		t.Fatalf("a hand-set pin leaked another project's content: %s", resultJSON)
	}
	// Pin to an explicit project: still denied.
	if _, err := connection.Exec(ctx, `SELECT set_config('engram.pinned_project', $1, false)`, explicit.ProjectID); err != nil {
		t.Fatal(err)
	}
	err = connection.QueryRow(ctx, `SELECT engram.whoami($1::uuid, $2::uuid)`, deployment.DeploymentID, explicit.ProjectID).Scan(&resultJSON)
	if !isSQLState(err, "PE001") {
		t.Fatalf("explicit project must stay denied with a hand-set pin, got %v", err)
	}
	// The login holds no table privilege, so the pin cannot be used directly.
	var visibleRows int
	err = connection.QueryRow(ctx, `SELECT count(*) FROM engram.work_case`).Scan(&visibleRows)
	if !isSQLState(err, "42501") {
		t.Fatalf("direct table access must be refused, got rows=%d err=%v", visibleRows, err)
	}

	// A per-project login that pins another project gains nothing either.
	perProject := deployment.MustLogin(t, explicit, fixture.DeviceID, "per-project")
	perProjectConnection, err := perProject.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer perProjectConnection.Release()
	if _, err := perProjectConnection.Exec(ctx, `SELECT set_config('engram.pinned_project', $1, false)`, alphaID); err != nil {
		t.Fatal(err)
	}
	err = perProjectConnection.QueryRow(ctx, `SELECT engram.search_memory($1::uuid, $2::uuid, $3::jsonb)`,
		deployment.DeploymentID, alphaID, fmt.Sprintf(`{"query": %q}`, marker)).Scan(&resultJSON)
	if !isSQLState(err, "PE002") {
		t.Fatalf("a per-project login naming another project must get a scope mismatch, got %v", err)
	}
	err = perProjectConnection.QueryRow(ctx, `SELECT engram.search_memory($1::uuid, $2::uuid, $3::jsonb)`,
		deployment.DeploymentID, explicit.ProjectID, fmt.Sprintf(`{"query": %q}`, marker)).Scan(&resultJSON)
	if err != nil || strings.Contains(string(resultJSON), marker) {
		t.Fatalf("per-project login must search only its own project: %v %s", err, resultJSON)
	}
}

func TestEnrolmentIsRefusedForPerProjectLoginsAndInStrictDeployments(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	explicit := deployment.MustProject(t, fixture.WorkspaceID, "explicit", "explicit")
	perProject := deployment.MustLogin(t, explicit, fixture.DeviceID, "per-project")
	perProjectAgent, _ := pgengram.NewAgentClient(perProject.Pool, deployment.DeploymentID)
	if _, err := perProjectAgent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: checkoutKey("x"), ProjectTitle: "x"}); !errors.Is(err, pgengram.ErrAccessDenied) {
		t.Fatalf("a per-project login must not enrol, got %v", err)
	}
	if _, err := perProjectAgent.WhoAmI(ctx); !errors.Is(err, pgengram.ErrAccessDenied) {
		t.Fatalf("a per-project login is not an agent login, got %v", err)
	}

	strict := testpg.NewDeployment(t, testpg.Clusters(t, 1)[0], "strict")
	strictWorkspace := strict.MustWorkspace(t, "restricted")
	strictDevice := strict.MustDevice(t, strictWorkspace, "device", false)
	_, err := strict.Administrator.IssueAgentLogin(ctx, adminAgentParams(strictWorkspace, strictDevice))
	if err == nil || !strings.Contains(err.Error(), "strict") {
		t.Fatalf("issuing an agent login in a strict deployment must be refused, got %v", err)
	}
}

func TestRevokedOrExpiredAgentLoginIsDenied(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, _ := fixture.mustEnrol(t, "alpha")
	if _, err := deployment.Administrator.RevokeAgentLogin(ctx, fixture.Login.LoginName); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := client.WhoAmI(ctx); err == nil {
		t.Fatal("a revoked agent login must not be served")
	}
	fresh, err := pgxConnect(ctx, fixture.Login.DSN)
	if err == nil {
		fresh.Close(ctx)
		t.Fatal("a revoked agent login must not be able to connect")
	}

	// Revoking the device stops a second agent login on it.
	other := newAgentFixture(t, deployment, "personal", "codex")
	otherClient, _ := other.mustEnrol(t, "beta")
	if _, err := deployment.Administrator.RevokeDevice(ctx, other.WorkspaceID, other.DeviceID); err != nil {
		t.Fatalf("revoke device: %v", err)
	}
	if _, err := otherClient.WhoAmI(ctx); err == nil {
		t.Fatal("an agent login on a revoked device must not be served")
	}

	// An expired mapping is denied even while the role can still connect.
	expiring := newAgentFixture(t, deployment, "personal", "claude-code")
	expiringClient, _ := expiring.mustEnrol(t, "gamma")
	if _, err := deployment.AdminPool.Exec(ctx, `UPDATE engram.agent_login SET expires_at = now() - interval '1 minute' WHERE login_name = $1`, expiring.Login.LoginName); err != nil {
		t.Fatal(err)
	}
	if _, err := expiringClient.WhoAmI(ctx); !errors.Is(err, pgengram.ErrAccessDenied) {
		t.Fatalf("an expired agent login must be denied, got %v", err)
	}
	if _, err := expiring.Agent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: checkoutKey("delta"), ProjectTitle: "delta"}); !errors.Is(err, pgengram.ErrAccessDenied) {
		t.Fatalf("an expired agent login must not enrol, got %v", err)
	}
}

func TestARevokedProjectGrantIsNotRestoredByEnrollingAgain(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, projectID := fixture.mustEnrol(t, "alpha")
	if _, err := deployment.AdminPool.Exec(ctx, `UPDATE engram.grant_entry SET revoked_at = now() WHERE project_id = $1 AND principal_id = $2`,
		projectID, fixture.Login.PrincipalID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Agent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: checkoutKey("alpha"), ProjectTitle: "alpha"}); err != nil {
		t.Fatalf("enrolling again must not fail: %v", err)
	}
	if _, err := client.WhoAmI(ctx); !errors.Is(err, pgengram.ErrAccessDenied) {
		t.Fatalf("a grant the owner revoked must stay revoked, got %v", err)
	}
}

func TestAgentLoginMayCreateAtMostFiftyProjectsADay(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	for index := 0; index < 50; index++ {
		if _, err := fixture.Agent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: checkoutKey(fmt.Sprintf("p%d", index)), ProjectTitle: "p"}); err != nil {
			t.Fatalf("enrolment %d: %v", index+1, err)
		}
	}
	_, err := fixture.Agent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: checkoutKey("one-too-many"), ProjectTitle: "p"})
	var validation *pgengram.ValidationError
	if !errors.As(err, &validation) {
		t.Fatalf("the 51st new project in a day must be refused as a validation error, got %v", err)
	}
	// An already enrolled project is still reachable and re-enrolment still works.
	if _, err := fixture.Agent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: checkoutKey("p0"), ProjectTitle: "p"}); err != nil {
		t.Fatalf("re-enrolling an existing project must not count against the limit: %v", err)
	}
}

func TestAdoptProjectKeepsItsCasesAndMakesItReachable(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	existing := deployment.MustProject(t, fixture.WorkspaceID, "legacy-key", "legacy project")
	owner := deployment.MustLogin(t, existing, fixture.DeviceID, "owner-client")
	ownerClient := clientFor(t, deployment, owner)
	marker := canary("legacy")
	if _, err := ownerClient.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "history " + marker}); err != nil {
		t.Fatal(err)
	}

	adopted, err := deployment.Administrator.AdoptProject(ctx, fixture.WorkspaceID, existing.ProjectID, checkoutKey("legacy-checkout"))
	if err != nil || adopted.EnrolmentMode != "automatic" || adopted.PreviousExternalKey != "legacy-key" {
		t.Fatalf("adopt: %+v %v", adopted, err)
	}
	enrolled, err := fixture.Agent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: checkoutKey("legacy-checkout"), ProjectTitle: "ignored"})
	if err != nil || enrolled.ProjectID != existing.ProjectID || enrolled.Created {
		t.Fatalf("the agent must land on the adopted project: %+v %v", enrolled, err)
	}
	agentClient, _ := fixture.Agent.ForProject(enrolled.ProjectID)
	result, err := agentClient.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: marker})
	if err != nil {
		t.Fatal(err)
	}
	if encoded, _ := json.Marshal(result); !strings.Contains(string(encoded), marker) {
		t.Fatalf("the adopted project's history must be readable by the agent login: %s", encoded)
	}
	if _, err := ownerClient.WhoAmI(ctx); err != nil {
		t.Fatalf("the existing per-project login must keep working after adoption: %v", err)
	}
	if _, err := deployment.Administrator.AdoptProject(ctx, fixture.WorkspaceID, existing.ProjectID, "not-a-hash"); err == nil {
		t.Fatal("a malformed key must be refused")
	}
}

func TestAgentLoginInARestrictedWorkspaceHasReadAndWriteButNotVerifyByDefault(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "restricted", "claude-code")
	ctx := testContext(t)
	client, _ := fixture.mustEnrol(t, "employer-repository")
	identity, err := client.WhoAmI(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(identity.Capabilities, ",") != "read,write" || identity.BorrowedReadsEnabled || identity.WorkspacePolicy != "restricted" {
		t.Fatalf("unexpected capabilities or sharing for a restricted agent login: %+v", identity)
	}
}
