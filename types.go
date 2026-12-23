package pgengram

import (
	"encoding/json"
	"time"
)

// Binding is the scope a caller expects its credential to have. It is used
// for mismatch detection only: it can never select or widen access.
type Binding struct {
	DeploymentID string `json:"deployment_id"`
	ProjectID    string `json:"project_id"`
}

// Identity is the scope resolved by the database for the authenticated login.
type Identity struct {
	DeploymentID         string   `json:"deployment_id"`
	DeploymentMode       string   `json:"deployment_mode"`
	SchemaVersion        int      `json:"schema_version"`
	WorkspaceID          string   `json:"workspace_id"`
	WorkspacePolicy      string   `json:"workspace_policy"`
	ProjectID            string   `json:"project_id"`
	ProjectExternalKey   string   `json:"project_external_key"`
	ProjectTitle         string   `json:"project_title"`
	PrincipalAlias       string   `json:"principal_alias"`
	DeviceAlias          string   `json:"device_alias"`
	ClientAlias          string   `json:"client_alias"`
	Capabilities         []string `json:"capabilities"`
	ReadOnly             bool     `json:"read_only"`
	BorrowedReadsEnabled bool     `json:"borrowed_reads_enabled"`
}

// SubjectRef names what a case or claim concerns, for example
// {Kind: "test", Key: "report.TestBuildLargeInput"}.
type SubjectRef struct {
	Kind string `json:"kind" jsonschema:"subject type such as repo, path, test, symbol or query"`
	Key  string `json:"key" jsonschema:"stable external identifier of the subject"`
}

// Provenance is caller-reported context. Only the authenticated actor and
// device recorded by the database are authoritative.
type Provenance struct {
	SourceCommit string   `json:"source_commit,omitempty" jsonschema:"git commit (7-64 lower-case hex) the work was observed at"`
	SourceBranch string   `json:"source_branch,omitempty" jsonschema:"git branch name"`
	Session      string   `json:"session,omitempty" jsonschema:"short label for the agent session"`
	Paths        []string `json:"paths,omitempty" jsonschema:"repository paths this record depends on"`
}

// EvidenceInput either references existing evidence (EvidenceID only) or
// records a new pointer to a source (SourceType and ExternalRef required).
type EvidenceInput struct {
	EvidenceID    string     `json:"evidence_id,omitempty" jsonschema:"id of existing evidence in this project; omit to record new evidence"`
	SourceType    string     `json:"source_type,omitempty" jsonschema:"test_run, ci_run, commit, file, url, report, human_review, observation or other"`
	ExternalRef   string     `json:"external_ref,omitempty" jsonschema:"stable reference such as a test id, command, path or URL"`
	Digest        string     `json:"digest,omitempty" jsonschema:"content digest of the source if known"`
	Summary       string     `json:"summary,omitempty" jsonschema:"one line on what the source shows"`
	ObservedFrom  *time.Time `json:"observed_from,omitempty"`
	ObservedUntil *time.Time `json:"observed_until,omitempty"`
	Coverage      string     `json:"coverage,omitempty" jsonschema:"what the source covers and what it does not"`
	SourceCommit  string     `json:"source_commit,omitempty" jsonschema:"git commit the source was observed at"`
	Paths         []string   `json:"paths,omitempty"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
}

// LinkInput is a typed edge from the claim being written to another claim
// revision in the same project.
type LinkInput struct {
	ToClaim    string `json:"to_claim"`
	ToRevision int    `json:"to_revision,omitempty" jsonschema:"defaults to the target's current revision"`
	Relation   string `json:"relation" jsonschema:"supports, contradicts, motivated_by, supersedes, depends_on or verified_by"`
}

// Verification states who verified what, how, against which source version.
// It is required with status "verified" and refused otherwise.
type Verification struct {
	Method         string `json:"method" jsonschema:"how it was verified, e.g. test_passed_at_revision"`
	SourceRevision string `json:"source_revision" jsonschema:"the commit or source version the verification applies to"`
}

// OpenCaseInput opens a unit of unfinished work.
type OpenCaseInput struct {
	RequestID    string      `json:"request_id" jsonschema:"client-generated UUID; reuse it to retry safely"`
	Title        string      `json:"title"`
	Subject      *SubjectRef `json:"subject,omitempty"`
	Summary      string      `json:"summary,omitempty"`
	NextStep     string      `json:"next_step,omitempty" jsonschema:"one concrete next action"`
	NextReviewAt *time.Time  `json:"next_review_at,omitempty"`
	Provenance   *Provenance `json:"provenance,omitempty"`
}

// EventDetails is the small process trace of one attempt. Commands are
// recorded as data and are never executed by pgengram.
type EventDetails struct {
	Action         string `json:"action,omitempty" jsonschema:"what was tried"`
	ObservedResult string `json:"observed_result,omitempty" jsonschema:"what was observed"`
	Command        string `json:"command,omitempty" jsonschema:"command that was run, stored as inert text"`
	TestID         string `json:"test_id,omitempty"`
	Result         string `json:"result,omitempty" jsonschema:"for test_result: passed or failed"`
	NextCheck      string `json:"next_check,omitempty"`
}

// CheckpointEvent is one typed event appended to a case.
type CheckpointEvent struct {
	Kind           string          `json:"kind" jsonschema:"observation, attempt, test_result, hypothesis_proposed, hypothesis_ruled_out, decision, correction, outcome, note, source_reverted, case_closed, case_reopened or state_changed"`
	Summary        string          `json:"summary,omitempty"`
	Reason         string          `json:"reason,omitempty"`
	ClaimID        string          `json:"claim_id,omitempty" jsonschema:"claim this event concerns; required for hypothesis_ruled_out"`
	Evidence       []EvidenceInput `json:"evidence,omitempty" jsonschema:"required for hypothesis_ruled_out: at least one item for the observation that contradicts it, e.g. source_type observation or test_run with external_ref and summary"`
	NextStep       string          `json:"next_step,omitempty" jsonschema:"replaces the case's single next action"`
	NewState       string          `json:"new_state,omitempty" jsonschema:"with case_closed: resolved or abandoned; with state_changed: open or monitoring"`
	NextReviewAt   *time.Time      `json:"next_review_at,omitempty"`
	ObservedAt     *time.Time      `json:"observed_at,omitempty"`
	Details        *EventDetails   `json:"details,omitempty"`
	RevertedCommit string          `json:"reverted_commit,omitempty" jsonschema:"with source_reverted: the commit that was reverted"`
	AffectedClaims []string        `json:"affected_claims,omitempty" jsonschema:"with source_reverted: additional claims to flag for review"`
}

// CheckpointInput appends an event under an expected revision.
type CheckpointInput struct {
	CaseID           string          `json:"case_id"`
	RequestID        string          `json:"request_id" jsonschema:"client-generated UUID; reuse it to retry safely"`
	ExpectedRevision int             `json:"expected_revision" jsonschema:"the case revision you last read"`
	Event            CheckpointEvent `json:"event"`
	Provenance       *Provenance     `json:"provenance,omitempty"`
}

// CaseReceipt identifies the result of open_case or checkpoint.
type CaseReceipt struct {
	CaseID   string `json:"case_id"`
	Revision int    `json:"revision"`
	EventID  string `json:"event_id"`
	Replayed bool   `json:"replayed"`
}

// RecordClaimInput records a fact, preference, decision, hypothesis or procedure.
type RecordClaimInput struct {
	RequestID             string          `json:"request_id" jsonschema:"client-generated UUID; reuse it to retry safely"`
	Subject               SubjectRef      `json:"subject"`
	Predicate             string          `json:"predicate" jsonschema:"what is asserted about the subject, e.g. fails_when or chosen_fix"`
	Kind                  string          `json:"kind" jsonschema:"fact, preference, decision, hypothesis or procedure"`
	Summary               string          `json:"summary"`
	Value                 json.RawMessage `json:"value,omitempty" jsonschema:"optional structured value (JSON object)"`
	Status                string          `json:"status,omitempty" jsonschema:"proposed (default), supported or verified"`
	Evidence              []EvidenceInput `json:"evidence,omitempty"`
	ContradictingEvidence []EvidenceInput `json:"contradicting_evidence,omitempty"`
	ValidFrom             *time.Time      `json:"valid_from,omitempty"`
	ValidUntil            *time.Time      `json:"valid_until,omitempty"`
	CaseID                string          `json:"case_id,omitempty"`
	Shareable             bool            `json:"shareable,omitempty" jsonschema:"explicitly allow this record to surface in projects it is shared with"`
	Identifiers           []string        `json:"identifiers,omitempty" jsonschema:"exact code symbols, paths or ids to match without tokenisation"`
	Links                 []LinkInput     `json:"links,omitempty"`
	Verification          *Verification   `json:"verification,omitempty"`
	Provenance            *Provenance     `json:"provenance,omitempty"`
}

// ReviseClaimInput appends a revision to a claim. Reason is mandatory.
type ReviseClaimInput struct {
	ClaimID               string          `json:"claim_id"`
	RequestID             string          `json:"request_id" jsonschema:"client-generated UUID; reuse it to retry safely"`
	ExpectedRevision      int             `json:"expected_revision"`
	Reason                string          `json:"reason"`
	Status                string          `json:"status,omitempty" jsonschema:"proposed, supported, verified, disputed, ruled_out, superseded or withdrawn"`
	Summary               string          `json:"summary,omitempty"`
	Value                 json.RawMessage `json:"value,omitempty"`
	Evidence              []EvidenceInput `json:"evidence,omitempty"`
	ContradictingEvidence []EvidenceInput `json:"contradicting_evidence,omitempty"`
	ValidFrom             *time.Time      `json:"valid_from,omitempty"`
	ValidUntil            *time.Time      `json:"valid_until,omitempty"`
	Identifiers           []string        `json:"identifiers,omitempty"`
	Links                 []LinkInput     `json:"links,omitempty"`
	Verification          *Verification   `json:"verification,omitempty"`
	Shareable             *bool           `json:"shareable,omitempty"`
	Provenance            *Provenance     `json:"provenance,omitempty"`
}

// ClaimReceipt identifies the result of record_claim or revise_claim.
type ClaimReceipt struct {
	ClaimID  string `json:"claim_id"`
	Revision int    `json:"revision"`
	Replayed bool   `json:"replayed"`
}

// Evidence is a pointer to a source attached to a claim revision.
type Evidence struct {
	EvidenceID   string   `json:"evidence_id"`
	Relation     string   `json:"relation,omitempty"`
	SourceType   string   `json:"source_type"`
	ExternalRef  string   `json:"external_ref"`
	Digest       string   `json:"digest,omitempty"`
	Summary      string   `json:"summary,omitempty"`
	SourceCommit string   `json:"source_commit,omitempty"`
	SourcePaths  []string `json:"source_paths,omitempty"`
	Expired      bool     `json:"expired,omitempty"`
}

// ReviewFlag marks a conclusion for revalidation without overturning it.
type ReviewFlag struct {
	Since  time.Time `json:"since"`
	Reason string    `json:"reason"`
}

// VerificationRecord states who verified a claim revision and how.
type VerificationRecord struct {
	Method         string `json:"method"`
	SourceRevision string `json:"source_revision"`
	VerifiedBy     string `json:"verified_by"`
}

// Claim is one revision of a claim as returned by reads.
type Claim struct {
	ClaimID         string              `json:"claim_id"`
	Revision        int                 `json:"revision"`
	CurrentRevision int                 `json:"current_revision,omitempty"`
	Kind            string              `json:"kind"`
	Status          string              `json:"status"`
	Predicate       string              `json:"predicate,omitempty"`
	Subject         SubjectRef          `json:"subject,omitzero"`
	Summary         string              `json:"summary"`
	Reason          string              `json:"reason,omitempty"`
	Value           json.RawMessage     `json:"value,omitempty"`
	CaseID          string              `json:"case_id,omitempty"`
	RecordedAt      time.Time           `json:"recorded_at"`
	ValidFrom       *time.Time          `json:"valid_from,omitempty"`
	ValidUntil      *time.Time          `json:"valid_until,omitempty"`
	SourceCommit    string              `json:"source_commit,omitempty"`
	SourceBranch    string              `json:"source_branch,omitempty"`
	SourcePaths     []string            `json:"source_paths,omitempty"`
	Verification    *VerificationRecord `json:"verification,omitempty"`
	RecordedBy      string              `json:"recorded_by,omitempty"`
	NeedsReview     *ReviewFlag         `json:"needs_review,omitempty"`
	Shareable       bool                `json:"shareable,omitempty"`
	Evidence        []Evidence          `json:"evidence,omitempty"`
	// Applicability is filled by the checkout-aware layer, not the database.
	Applicability *Applicability `json:"applicability,omitempty"`
}

// CaseHead is the current projection of a case.
type CaseHead struct {
	CaseID       string      `json:"case_id"`
	Title        string      `json:"title"`
	State        string      `json:"state"`
	Revision     int         `json:"revision"`
	NextStep     string      `json:"next_step,omitempty"`
	NextReviewAt *time.Time  `json:"next_review_at,omitempty"`
	Subject      *SubjectRef `json:"subject,omitempty"`
	Owner        string      `json:"owner,omitempty"`
	CreatedAt    time.Time   `json:"created_at"`
	UpdatedAt    time.Time   `json:"updated_at"`
}

// Event is one entry of the append-only case ledger.
type Event struct {
	CaseID       string          `json:"case_id"`
	Seq          int             `json:"seq"`
	EventID      string          `json:"event_id"`
	Kind         string          `json:"kind"`
	Summary      string          `json:"summary"`
	RecordedAt   time.Time       `json:"recorded_at"`
	ObservedAt   *time.Time      `json:"observed_at,omitempty"`
	Actor        string          `json:"actor,omitempty"`
	SourceCommit string          `json:"source_commit,omitempty"`
	SourceBranch string          `json:"source_branch,omitempty"`
	Session      string          `json:"session,omitempty"`
	Payload      json.RawMessage `json:"payload,omitempty"`
}

// GetCaseInput reads one case with a bounded page of events.
type GetCaseInput struct {
	CaseID   string `json:"case_id"`
	AfterSeq int    `json:"after_seq,omitempty" jsonschema:"return events after this sequence number"`
	Limit    int    `json:"limit,omitempty" jsonschema:"1-50 events, default 20"`
}

// CaseDetail is the result of GetCase.
type CaseDetail struct {
	Case                   CaseHead `json:"case"`
	Events                 []Event  `json:"events"`
	NextAfterSeq           int      `json:"next_after_seq,omitempty"`
	Claims                 []Claim  `json:"claims"`
	UntrustedContentNotice string   `json:"untrusted_content_notice"`
}
