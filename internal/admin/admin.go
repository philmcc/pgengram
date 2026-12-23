// Package admin wraps the trusted engram_admin SQL functions. It is used by
// the administrator CLI commands and by tests; it is never reachable from
// the MCP server or an agent runtime credential.
package admin

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Querier is satisfied by *pgx.Conn, pgx.Tx and *pgxpool.Pool.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Administrator issues and revokes scoped access over an installer connection.
type Administrator struct {
	installerConnection Querier
}

// New returns an Administrator bound to a trusted installer connection.
func New(installerConnection Querier) *Administrator {
	return &Administrator{installerConnection: installerConnection}
}

// InitDeployment creates the deployment singleton. mode is "standard" or "strict".
func (a *Administrator) InitDeployment(ctx context.Context, deploymentMode string) (string, error) {
	return a.scanID(ctx, `SELECT engram_admin.init_deployment($1)::text`, deploymentMode)
}

// DeploymentID returns the existing deployment identifier.
func (a *Administrator) DeploymentID(ctx context.Context) (string, error) {
	return a.scanID(ctx, `SELECT deployment_id::text FROM engram.deployment`)
}

// CreateWorkspace provisions a workspace with an immutable policy.
func (a *Administrator) CreateWorkspace(ctx context.Context, workspaceName, workspacePolicy string) (string, error) {
	return a.scanID(ctx, `SELECT engram_admin.create_workspace($1, $2)::text`, workspaceName, workspacePolicy)
}

// CreateProject provisions a project inside a workspace.
func (a *Administrator) CreateProject(ctx context.Context, workspaceID, externalKey, projectTitle string) (string, error) {
	return a.scanID(ctx, `SELECT engram_admin.create_project($1::uuid, $2, $3)::text`, workspaceID, externalKey, projectTitle)
}

// RegisterDevice registers a computer in a workspace.
func (a *Administrator) RegisterDevice(ctx context.Context, workspaceID, deviceAlias string, allowsBorrowedReads bool) (string, error) {
	return a.scanID(ctx, `SELECT engram_admin.register_device($1::uuid, $2, $3)::text`, workspaceID, deviceAlias, allowsBorrowedReads)
}

// IssueDeviceLoginParams describes one scoped runtime credential.
type IssueDeviceLoginParams struct {
	WorkspaceID  string
	ProjectID    string
	DeviceID     string
	ClientAlias  string
	Capabilities []string
	ExpiresAt    *time.Time
}

// IssuedDeviceLogin is returned once; the password is not recoverable later.
type IssuedDeviceLogin struct {
	LoginName   string `json:"login_name"`
	PrincipalID string `json:"principal_id"`
	Password    string `json:"-"`
	// PasswordSentInClearText is true when the server refused a password
	// verifier and the generated password was sent to it in clear text.
	PasswordSentInClearText bool `json:"password_sent_in_clear_text,omitempty"`
}

// IssueDeviceLogin creates an opaque login for one device, client and project.
func (a *Administrator) IssueDeviceLogin(ctx context.Context, params IssueDeviceLoginParams) (*IssuedDeviceLogin, error) {
	password, err := GenerateLoginPassword()
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("generate salt: %w", err)
	}
	verifier, err := ScramSHA256Verifier(password, salt)
	if err != nil {
		return nil, err
	}
	issue := func(secret string) ([]byte, error) {
		var resultJSON []byte
		err := a.installerConnection.QueryRow(ctx,
			`SELECT engram_admin.issue_device_login($1::uuid, $2::uuid, $3::uuid, $4, $5::text[], $6, $7)`,
			params.WorkspaceID, params.ProjectID, params.DeviceID, params.ClientAlias, params.Capabilities, secret, params.ExpiresAt).
			Scan(&resultJSON)
		return resultJSON, err
	}
	resultJSON, sentInClearText, err := issueWithVerifierThenPlain(issue, verifier, password)
	if err != nil {
		return nil, fmt.Errorf("issue device login: %w", err)
	}
	issued := &IssuedDeviceLogin{Password: password, PasswordSentInClearText: sentInClearText}
	if err := json.Unmarshal(resultJSON, issued); err != nil {
		return nil, fmt.Errorf("decode issued login: %w", err)
	}
	return issued, nil
}

// RevocationResult reports what a revocation disabled. SessionsTerminated is
// -1 when the administrator lacks the privilege to terminate live sessions.
type RevocationResult struct {
	LoginsRevoked      int `json:"logins_revoked"`
	SessionsTerminated int `json:"sessions_terminated"`
}

// RevokeDeviceLogin disables one login and terminates its sessions.
func (a *Administrator) RevokeDeviceLogin(ctx context.Context, loginName string) (*RevocationResult, error) {
	return a.scanRevocation(ctx, `SELECT engram_admin.revoke_device_login($1::name)`, loginName)
}

// RevokeDevice disables every login of a device and terminates its sessions.
func (a *Administrator) RevokeDevice(ctx context.Context, workspaceID, deviceID string) (*RevocationResult, error) {
	return a.scanRevocation(ctx, `SELECT engram_admin.revoke_device($1::uuid, $2::uuid)`, workspaceID, deviceID)
}

// GrantShare lets recipientProjectID read sourceProjectID's explicitly
// shareable records of one content class. Directed and non-transitive.
func (a *Administrator) GrantShare(ctx context.Context, workspaceID, sourceProjectID, recipientProjectID, contentClass string, expiresAt *time.Time) (string, error) {
	return a.scanID(ctx, `SELECT engram_admin.grant_share($1::uuid, $2::uuid, $3::uuid, $4, $5)::text`,
		workspaceID, sourceProjectID, recipientProjectID, contentClass, expiresAt)
}

// RevokeShare ends a share; it reports whether an active share was revoked.
func (a *Administrator) RevokeShare(ctx context.Context, shareID string) (bool, error) {
	var wasRevoked bool
	err := a.installerConnection.QueryRow(ctx, `SELECT engram_admin.revoke_share($1::uuid)`, shareID).Scan(&wasRevoked)
	return wasRevoked, err
}

func (a *Administrator) scanID(ctx context.Context, sql string, args ...any) (string, error) {
	var identifier string
	if err := a.installerConnection.QueryRow(ctx, sql, args...).Scan(&identifier); err != nil {
		return "", err
	}
	return identifier, nil
}

func (a *Administrator) scanRevocation(ctx context.Context, sql string, args ...any) (*RevocationResult, error) {
	var resultJSON []byte
	if err := a.installerConnection.QueryRow(ctx, sql, args...).Scan(&resultJSON); err != nil {
		return nil, err
	}
	result := &RevocationResult{}
	if err := json.Unmarshal(resultJSON, result); err != nil {
		return nil, err
	}
	return result, nil
}

// IssueAgentLoginParams describes a credential for one agent on one device,
// scoped to one workspace.
type IssueAgentLoginParams struct {
	WorkspaceID  string
	DeviceID     string
	AgentKind    string
	Capabilities []string
	ExpiresAt    *time.Time
}

// IssueAgentLogin creates an opaque login that reaches every automatically
// enrolled project of one workspace.
func (a *Administrator) IssueAgentLogin(ctx context.Context, params IssueAgentLoginParams) (*IssuedDeviceLogin, error) {
	password, err := GenerateLoginPassword()
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("generate salt: %w", err)
	}
	verifier, err := ScramSHA256Verifier(password, salt)
	if err != nil {
		return nil, err
	}
	issue := func(secret string) ([]byte, error) {
		var resultJSON []byte
		err := a.installerConnection.QueryRow(ctx,
			`SELECT engram_admin.issue_agent_login($1::uuid, $2::uuid, $3, $4::text[], $5, $6)`,
			params.WorkspaceID, params.DeviceID, params.AgentKind, params.Capabilities, secret, params.ExpiresAt).
			Scan(&resultJSON)
		return resultJSON, err
	}
	resultJSON, sentInClearText, err := issueWithVerifierThenPlain(issue, verifier, password)
	if err != nil {
		return nil, fmt.Errorf("issue agent login: %w", err)
	}
	issued := &IssuedDeviceLogin{Password: password, PasswordSentInClearText: sentInClearText}
	if err := json.Unmarshal(resultJSON, issued); err != nil {
		return nil, fmt.Errorf("decode issued login: %w", err)
	}
	return issued, nil
}

// RevokeAgentLogin disables one agent login and its grants.
func (a *Administrator) RevokeAgentLogin(ctx context.Context, loginName string) (*RevocationResult, error) {
	return a.scanRevocation(ctx, `SELECT engram_admin.revoke_agent_login($1::name)`, loginName)
}

// AdoptedProject reports a project made reachable by agent logins.
type AdoptedProject struct {
	ProjectID           string `json:"project_id"`
	PreviousExternalKey string `json:"previous_external_key"`
	EnrolmentMode       string `json:"enrolment_mode"`
}

// AdoptProject sets an existing project to automatic enrolment under the
// hashed key of its checkout, keeping its content.
func (a *Administrator) AdoptProject(ctx context.Context, workspaceID, projectID, externalKey string) (*AdoptedProject, error) {
	var resultJSON []byte
	if err := a.installerConnection.QueryRow(ctx, `SELECT engram_admin.adopt_project($1::uuid, $2::uuid, $3)`,
		workspaceID, projectID, externalKey).Scan(&resultJSON); err != nil {
		return nil, err
	}
	adopted := &AdoptedProject{}
	if err := json.Unmarshal(resultJSON, adopted); err != nil {
		return nil, fmt.Errorf("decode adopted project: %w", err)
	}
	return adopted, nil
}

// PruneSessionEvents removes session events older than the workspace
// retention and returns the counts as JSON.
func (a *Administrator) PruneSessionEvents(ctx context.Context, workspaceID string) (json.RawMessage, error) {
	var resultJSON []byte
	if err := a.installerConnection.QueryRow(ctx, `SELECT engram_admin.prune_session_events($1::uuid)`, workspaceID).Scan(&resultJSON); err != nil {
		return nil, err
	}
	return resultJSON, nil
}

// SetEventRetention sets how many days raw session events are kept.
func (a *Administrator) SetEventRetention(ctx context.Context, workspaceID string, retentionDays int) (int, error) {
	var stored int
	err := a.installerConnection.QueryRow(ctx, `SELECT engram_admin.set_event_retention($1::uuid, $2)`, workspaceID, retentionDays).Scan(&stored)
	return stored, err
}

// SetCrossProjectReads allows or stops agent logins of a personal workspace
// listing and searching all its automatic projects.
func (a *Administrator) SetCrossProjectReads(ctx context.Context, workspaceID string, isEnabled bool) (bool, error) {
	var stored bool
	err := a.installerConnection.QueryRow(ctx, `SELECT engram_admin.set_cross_project_reads($1::uuid, $2)`, workspaceID, isEnabled).Scan(&stored)
	return stored, err
}

// FindWorkspaceByName returns the id and policy of a workspace, or
// pgx.ErrNoRows.
func (a *Administrator) FindWorkspaceByName(ctx context.Context, workspaceName string) (workspaceID, workspacePolicy string, err error) {
	err = a.installerConnection.QueryRow(ctx,
		`SELECT workspace_id::text, workspace_policy FROM engram.workspace WHERE workspace_name = $1`, workspaceName).Scan(&workspaceID, &workspacePolicy)
	return workspaceID, workspacePolicy, err
}

// FindDeviceByAlias returns the id of a live device of a workspace, or
// pgx.ErrNoRows.
func (a *Administrator) FindDeviceByAlias(ctx context.Context, workspaceID, deviceAlias string) (string, error) {
	var deviceID string
	err := a.installerConnection.QueryRow(ctx,
		`SELECT device_id::text FROM engram.device WHERE workspace_id = $1::uuid AND device_alias = $2 AND revoked_at IS NULL`,
		workspaceID, deviceAlias).Scan(&deviceID)
	return deviceID, err
}
