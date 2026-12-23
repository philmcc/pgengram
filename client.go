package pgengram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
)

// MinimumSchemaVersion and MaximumSchemaVersion bound the database schema
// versions this library can talk to. A newer or older schema is refused.
const (
	MinimumSchemaVersion = 5
	MaximumSchemaVersion = 12
	// MinimumAgentSchemaVersion is the first schema with agent logins.
	MinimumAgentSchemaVersion = 7
)

// Pool is the subset of *pgxpool.Pool the client needs. The caller owns the
// pool, its credentials and its lifecycle.
type Pool interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Client calls the engram SQL routines under one expected binding.
type Client struct {
	pool    Pool
	binding Binding
}

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// New returns a Client over an injected pool. The binding states the
// deployment and project the caller believes it is using; every call fails
// with ErrScopeMismatch if the credential's real scope differs.
func New(pool Pool, binding Binding) (*Client, error) {
	if pool == nil {
		return nil, errors.New("pgengram: pool is required")
	}
	if !uuidPattern.MatchString(binding.DeploymentID) || !uuidPattern.MatchString(binding.ProjectID) {
		return nil, &ValidationError{Message: "binding needs a deployment UUID and a project UUID"}
	}
	return &Client{pool: pool, binding: binding}, nil
}

// Binding returns the expected binding of this client.
func (c *Client) Binding() Binding { return c.binding }

// WhoAmI performs the identity handshake and checks schema compatibility.
func (c *Client) WhoAmI(ctx context.Context) (*Identity, error) {
	var resultJSON []byte
	err := c.pool.QueryRow(ctx, `SELECT engram.whoami($1::uuid, $2::uuid)`, c.binding.DeploymentID, c.binding.ProjectID).Scan(&resultJSON)
	if err != nil {
		return nil, translateError(err)
	}
	identity := &Identity{}
	if err := json.Unmarshal(resultJSON, identity); err != nil {
		return nil, fmt.Errorf("pgengram: decode identity: %w", err)
	}
	if identity.SchemaVersion < MinimumSchemaVersion || identity.SchemaVersion > MaximumSchemaVersion {
		return nil, fmt.Errorf("%w: database is at version %d, this library supports %d to %d",
			ErrSchemaIncompatible, identity.SchemaVersion, MinimumSchemaVersion, MaximumSchemaVersion)
	}
	return identity, nil
}

// OpenCase opens a work case in the bound project.
func (c *Client) OpenCase(ctx context.Context, input OpenCaseInput) (*CaseReceipt, error) {
	receipt := &CaseReceipt{}
	return receipt, c.call(ctx, "open_case", input, receipt)
}

// Checkpoint appends one typed event to a case under an expected revision.
// A stale revision returns a *ConflictError carrying the current revision.
func (c *Client) Checkpoint(ctx context.Context, input CheckpointInput) (*CaseReceipt, error) {
	receipt := &CaseReceipt{}
	return receipt, c.call(ctx, "checkpoint", input, receipt)
}

// RecordClaim records a new claim with its evidence.
func (c *Client) RecordClaim(ctx context.Context, input RecordClaimInput) (*ClaimReceipt, error) {
	receipt := &ClaimReceipt{}
	return receipt, c.call(ctx, "record_claim", input, receipt)
}

// ReviseClaim appends a revision to a claim under an expected revision.
func (c *Client) ReviseClaim(ctx context.Context, input ReviseClaimInput) (*ClaimReceipt, error) {
	receipt := &ClaimReceipt{}
	return receipt, c.call(ctx, "revise_claim", input, receipt)
}

// GetCase reads one case in the bound project.
func (c *Client) GetCase(ctx context.Context, input GetCaseInput) (*CaseDetail, error) {
	detail := &CaseDetail{}
	return detail, c.call(ctx, "get_case", input, detail)
}

// apiFunctions is the closed set of routines the client may call. The name is
// never taken from caller input.
var apiFunctions = map[string]string{
	"open_case":                `SELECT engram.open_case($1::uuid, $2::uuid, $3::jsonb)`,
	"checkpoint":               `SELECT engram.checkpoint($1::uuid, $2::uuid, $3::jsonb)`,
	"record_claim":             `SELECT engram.record_claim($1::uuid, $2::uuid, $3::jsonb)`,
	"revise_claim":             `SELECT engram.revise_claim($1::uuid, $2::uuid, $3::jsonb)`,
	"get_case":                 `SELECT engram.get_case($1::uuid, $2::uuid, $3::jsonb)`,
	"get_timeline":             `SELECT engram.get_timeline($1::uuid, $2::uuid, $3::jsonb)`,
	"resume_work":              `SELECT engram.resume_work($1::uuid, $2::uuid, $3::jsonb)`,
	"search_memory":            `SELECT engram.search_memory($1::uuid, $2::uuid, $3::jsonb)`,
	"record_events":            `SELECT engram.record_events($1::uuid, $2::uuid, $3::jsonb)`,
	"get_session":              `SELECT engram.get_session($1::uuid, $2::uuid, $3::jsonb)`,
	"list_sessions":            `SELECT engram.list_sessions($1::uuid, $2::uuid, $3::jsonb)`,
	"get_briefing":             `SELECT engram.get_briefing($1::uuid, $2::uuid, $3::jsonb)`,
	"list_patterns":            `SELECT engram.list_patterns($1::uuid, $2::uuid, $3::jsonb)`,
	"list_activity":            `SELECT engram.list_activity($1::uuid, $2::uuid, $3::jsonb)`,
	"list_projects":            `SELECT engram.list_projects($1::uuid, $2::uuid, $3::jsonb)`,
	"search_projects":          `SELECT engram.search_projects($1::uuid, $2::uuid, $3::jsonb)`,
	"next_unextracted_session": `SELECT engram.next_unextracted_session($1::uuid, $2::uuid, $3::jsonb)`,
	"record_extraction":        `SELECT engram.record_extraction($1::uuid, $2::uuid, $3::jsonb)`,
	"list_proposals":           `SELECT engram.list_proposals($1::uuid, $2::uuid, $3::jsonb)`,
}

const maximumTransientAttempts = 3

// call runs one routine as a single statement (one implicit transaction).
// Mutations carry a request id, so retrying a transient failure or a lost
// reply with the same input is safe: the database returns the original result.
func (c *Client) call(ctx context.Context, operation string, input any, output any) error {
	inputJSON, err := json.Marshal(input)
	if err != nil {
		return &ValidationError{Message: "input could not be encoded"}
	}
	statement := apiFunctions[operation]
	var lastError error
	for attempt := 1; attempt <= maximumTransientAttempts; attempt++ {
		var resultJSON []byte
		lastError = c.pool.QueryRow(ctx, statement, c.binding.DeploymentID, c.binding.ProjectID, string(inputJSON)).Scan(&resultJSON)
		if lastError == nil {
			if err := json.Unmarshal(resultJSON, output); err != nil {
				return fmt.Errorf("pgengram: decode %s result: %w", operation, err)
			}
			return nil
		}
		if !isTransient(lastError) || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt*25) * time.Millisecond):
		}
	}
	return translateError(lastError)
}
