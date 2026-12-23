// Package agentruntime opens the database session of an installed agent
// login: the credential comes from the credential store by handle, the
// identity from the database, and a project is reached only by enrolling the
// checkout the caller is working in.
package agentruntime

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/agentstore"
	"github.com/philmcc/pgengram/internal/capture/projectkey"
	"github.com/philmcc/pgengram/internal/credstore"
	"github.com/philmcc/pgengram/internal/pgconnect"
)

// ErrCredentialUnusable reports a credential that may not be used for the
// stored target.
var ErrCredentialUnusable = errors.New("credential cannot be used")

// ErrProfileMismatch reports that the database identity is not the one this
// profile was installed for.
var ErrProfileMismatch = errors.New("the stored agent profile does not match this credential")

// Connection is an open session of one installed agent login.
type Connection struct {
	Profile  *agentstore.Profile
	Pool     *pgxpool.Pool
	Agent    *pgengram.AgentClient
	Identity *pgengram.AgentIdentity
	Target   pgconnect.Target
}

// Open connects as the installed agent of this kind and verifies that the
// database agrees with the stored profile.
func Open(ctx context.Context, store *agentstore.Store, agentKind string) (*Connection, error) {
	pgconnect.ScrubAmbientEnvironment()
	profile, err := store.LoadProfile(agentKind)
	if err != nil {
		return nil, err
	}
	return OpenProfile(ctx, profile)
}

// OpenProfile connects with a loaded profile.
func OpenProfile(ctx context.Context, profile *agentstore.Profile) (*Connection, error) {
	credentials, err := credstore.Open(profile.CredentialProvider)
	if err != nil {
		return nil, err
	}
	connectionURL, err := credentials.Get(profile.CredentialHandle)
	if err != nil {
		return nil, err
	}
	options := pgconnect.Options{AllowLoopbackWithoutTLS: profile.LocalOnly}
	target, err := pgconnect.Inspect(connectionURL, options)
	if err != nil {
		return nil, err
	}
	if credentials.LocalOnly() && target.HostClass != "loopback" {
		return nil, fmt.Errorf("%w: a file-stored credential is local-only and may not reach a remote database", ErrCredentialUnusable)
	}
	pool, _, err := pgconnect.OpenRuntimePool(ctx, connectionURL, options)
	if err != nil {
		return nil, err
	}
	agent, err := pgengram.NewAgentClient(pool, profile.DeploymentID)
	if err != nil {
		pool.Close()
		return nil, err
	}
	identity, err := agent.WhoAmI(ctx)
	if err != nil {
		pool.Close()
		return nil, err
	}
	if identity.WorkspaceID != profile.WorkspaceID || identity.DeviceID != profile.DeviceID || identity.AgentKind != profile.AgentKind {
		pool.Close()
		return nil, ErrProfileMismatch
	}
	return &Connection{Profile: profile, Pool: pool, Agent: agent, Identity: identity, Target: target}, nil
}

// Close releases the pool.
func (c *Connection) Close() {
	if c.Pool != nil {
		c.Pool.Close()
	}
}

// Project is the enrolled project of one working directory.
type Project struct {
	Resolved  *projectkey.Resolved
	ProjectID string
	Client    *pgengram.Client
}

// ErrIgnored reports a checkout that opted out with an ignore file.
var ErrIgnored = errors.New("this folder opted out of pgengram with an ignore file")

// EnrolWorkingDirectory resolves the checkout key of workingDirectory and
// finds or creates its automatic project.
func (c *Connection) EnrolWorkingDirectory(ctx context.Context, store *agentstore.Store, workingDirectory string) (*Project, error) {
	resolved, err := projectkey.OpenCache(store.ProjectKeyCachePath()).Resolve(ctx, workingDirectory, c.Profile.DeviceID)
	if err != nil {
		return nil, fmt.Errorf("resolve project: %w", err)
	}
	if resolved.Ignored {
		return nil, ErrIgnored
	}
	// Exclusions are checked before the database hears of the project: an
	// excluded repository must not even be enrolled.
	settings, err := store.LoadSettings()
	if err != nil {
		return nil, fmt.Errorf("read capture settings: %w", err)
	}
	if settings.IsPathExcluded(workingDirectory) || settings.IsRepositoryExcluded(resolved.RepositoryRoot) {
		return nil, ErrIgnored
	}
	enrolled, err := c.Agent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: resolved.ExternalKey, ProjectTitle: resolved.Title})
	if err != nil {
		return nil, err
	}
	client, err := c.Agent.ForProject(enrolled.ProjectID)
	if err != nil {
		return nil, err
	}
	return &Project{Resolved: resolved, ProjectID: enrolled.ProjectID, Client: client}, nil
}
