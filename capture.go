package pgengram

import (
	"context"
	"encoding/json"
	"fmt"
)

// AgentClient is the API of an agent login: a credential for one agent on
// one device that reaches every automatically enrolled project of one
// workspace. The database decides what it may reach; the deployment id is
// used for mismatch detection only.
type AgentClient struct {
	pool         Pool
	deploymentID string
}

// NewAgentClient returns a client for an agent login.
func NewAgentClient(pool Pool, deploymentID string) (*AgentClient, error) {
	if pool == nil || deploymentID == "" {
		return nil, &ValidationError{Message: "a pool and a deployment id are required"}
	}
	return &AgentClient{pool: pool, deploymentID: deploymentID}, nil
}

// WhoAmI returns the agent login's identity and checks the schema version.
func (c *AgentClient) WhoAmI(ctx context.Context) (*AgentIdentity, error) {
	var resultJSON []byte
	if err := c.pool.QueryRow(ctx, `SELECT engram.agent_whoami($1::uuid)`, c.deploymentID).Scan(&resultJSON); err != nil {
		return nil, translateError(err)
	}
	identity := &AgentIdentity{}
	if err := json.Unmarshal(resultJSON, identity); err != nil {
		return nil, fmt.Errorf("pgengram: decode agent identity: %w", err)
	}
	if identity.SchemaVersion < MinimumAgentSchemaVersion || identity.SchemaVersion > MaximumSchemaVersion {
		return nil, fmt.Errorf("%w: database schema %d, this build supports %d to %d for agent logins",
			ErrSchemaIncompatible, identity.SchemaVersion, MinimumAgentSchemaVersion, MaximumSchemaVersion)
	}
	return identity, nil
}

// EnrolProject finds or creates the automatic project for a checkout key and
// grants this login its capabilities on it. It is idempotent.
func (c *AgentClient) EnrolProject(ctx context.Context, input EnrolProjectInput) (*EnrolledProject, error) {
	inputJSON, err := json.Marshal(input)
	if err != nil {
		return nil, &ValidationError{Message: "input could not be encoded"}
	}
	var resultJSON []byte
	if err := c.pool.QueryRow(ctx, `SELECT engram.enrol_project($1::uuid, $2::jsonb)`, c.deploymentID, string(inputJSON)).Scan(&resultJSON); err != nil {
		return nil, translateError(err)
	}
	enrolled := &EnrolledProject{}
	if err := json.Unmarshal(resultJSON, enrolled); err != nil {
		return nil, fmt.Errorf("pgengram: decode enrolment: %w", err)
	}
	return enrolled, nil
}

// ForProject returns the ordinary project client for one enrolled project.
func (c *AgentClient) ForProject(projectID string) (*Client, error) {
	return New(c.pool, Binding{DeploymentID: c.deploymentID, ProjectID: projectID})
}

// RecordEvents appends a batch of filtered agent events to one session.
// Sending the same batch again is harmless.
func (c *Client) RecordEvents(ctx context.Context, input RecordEventsInput) (*RecordEventsResult, error) {
	result := &RecordEventsResult{}
	return result, c.call(ctx, "record_events", input, result)
}

// GetSession returns one recorded session and a page of its events.
func (c *Client) GetSession(ctx context.Context, input GetSessionInput) (*SessionDetail, error) {
	detail := &SessionDetail{}
	return detail, c.call(ctx, "get_session", input, detail)
}

// ListSessions returns the most recent recorded sessions.
func (c *Client) ListSessions(ctx context.Context, input ListSessionsInput) (*SessionList, error) {
	list := &SessionList{}
	return list, c.call(ctx, "list_sessions", input, list)
}

// GetBriefing returns what a new session should know without asking.
func (c *Client) GetBriefing(ctx context.Context, input GetBriefingInput) (*Briefing, error) {
	briefing := &Briefing{}
	return briefing, c.call(ctx, "get_briefing", input, briefing)
}

// ListPatterns returns regularities found in recorded events without a model.
func (c *Client) ListPatterns(ctx context.Context, input ListPatternsInput) (*PatternList, error) {
	list := &PatternList{}
	return list, c.call(ctx, "list_patterns", input, list)
}

// NextUnextractedSession returns the caller's next stopped session that
// model extraction has not read.
func (c *Client) NextUnextractedSession(ctx context.Context) (*NextUnextractedSession, error) {
	next := &NextUnextractedSession{}
	return next, c.call(ctx, "next_unextracted_session", struct{}{}, next)
}

// RecordExtraction stores the outcome of a model reading one session.
func (c *Client) RecordExtraction(ctx context.Context, input RecordExtractionInput) (*RecordExtractionResult, error) {
	result := &RecordExtractionResult{}
	return result, c.call(ctx, "record_extraction", input, result)
}

// ListProposals returns extracted claims nobody has reviewed.
func (c *Client) ListProposals(ctx context.Context, input ListProposalsInput) (*ProposalList, error) {
	list := &ProposalList{}
	return list, c.call(ctx, "list_proposals", input, list)
}

// ListActivity returns the agent sessions working in the project now,
// including the caller's own.
func (c *Client) ListActivity(ctx context.Context) (*Activity, error) {
	activity := &Activity{}
	return activity, c.call(ctx, "list_activity", struct{}{}, activity)
}

// ListProjects returns the projects of the workspace. The database allows it
// only for an agent login of a personal workspace whose owner switched
// cross-project reads on; otherwise it is ErrForbidden.
func (c *Client) ListProjects(ctx context.Context, input ListProjectsInput) (*ProjectList, error) {
	list := &ProjectList{}
	return list, c.call(ctx, "list_projects", input, list)
}

// SearchProjects searches claims and cases across the projects ListProjects
// covers, under the same condition.
func (c *Client) SearchProjects(ctx context.Context, input SearchProjectsInput) (*ProjectSearchResults, error) {
	results := &ProjectSearchResults{}
	return results, c.call(ctx, "search_projects", input, results)
}
