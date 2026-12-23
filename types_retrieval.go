package pgengram

import (
	"context"
	"time"
)

// Applicability is the verdict of comparing a recorded source revision with
// the current checkout. It is a signal for the reader: no verdict authorises
// re-running an old recommendation without checking.
type Applicability struct {
	// Verdict is one of: same_revision, paths_unchanged, paths_changed,
	// changed_unscoped, reverted, diverged, unknown_commit, unknown.
	Verdict        string   `json:"verdict"`
	RecordedCommit string   `json:"recorded_commit,omitempty"`
	Head           string   `json:"head,omitempty"`
	ChangedPaths   []string `json:"changed_paths,omitempty"`
	// StillApplies is true only when the recorded evidence describes the
	// current code: the same revision, or an ancestor whose recorded paths
	// did not change.
	StillApplies bool   `json:"still_applies"`
	Detail       string `json:"detail,omitempty"`
}

// ResumeWorkInput selects what to resume. Exactly one of CaseID, Subject or
// Query is normally given. Only CaseID, or a Subject that matches a single
// open case, returns stored detail; a Query returns candidate titles only.
type ResumeWorkInput struct {
	CaseID   string      `json:"case_id,omitempty" jsonschema:"resume this exact case"`
	Subject  *SubjectRef `json:"subject,omitempty" jsonschema:"resume the single open case about this exact subject"`
	Query    string      `json:"query,omitempty" jsonschema:"describe the task; returns titles of matching open cases to choose from, never their content"`
	Head     string      `json:"head,omitempty" jsonschema:"current git commit; set by the server from the bound checkout"`
	MaxBytes int         `json:"max_bytes,omitempty" jsonschema:"brief size budget in bytes (default 3200, hard cap 8192)"`
}

// NextAction is the single next step recorded on a case.
type NextAction struct {
	Text          string   `json:"text,omitempty"`
	RecordedAtSeq int      `json:"recorded_at_seq,omitempty"`
	SourceCommit  string   `json:"source_commit,omitempty"`
	SourcePaths   []string `json:"source_paths,omitempty"`
	// SourcePathsInherited: the next step listed no paths, so these come from
	// the most recent earlier event of the case that did.
	SourcePathsInherited bool           `json:"source_paths_inherited,omitempty"`
	Suppressed           bool           `json:"suppressed,omitempty"`
	Reason               string         `json:"suppressed_reason,omitempty"`
	Historical           string         `json:"historical_text,omitempty"`
	Applicability        *Applicability `json:"applicability,omitempty"`
}

// TraceEntry is one step of the small process trace: what was tried, what was
// observed, at which source revision, why it was rejected and the next check.
type TraceEntry struct {
	Seq            int       `json:"seq"`
	Kind           string    `json:"kind"`
	Summary        string    `json:"summary"`
	Action         string    `json:"action,omitempty"`
	ObservedResult string    `json:"observed_result,omitempty"`
	Command        string    `json:"command,omitempty"`
	TestID         string    `json:"test_id,omitempty"`
	Result         string    `json:"result,omitempty"`
	Reason         string    `json:"reason,omitempty"`
	NextCheck      string    `json:"next_check,omitempty"`
	SourceCommit   string    `json:"source_commit,omitempty"`
	RecordedAt     time.Time `json:"recorded_at"`
	Actor          string    `json:"actor,omitempty"`
}

// StalenessWarning tells the reader what to revalidate before relying on a record.
type StalenessWarning struct {
	Kind           string `json:"kind"`
	ClaimID        string `json:"claim_id,omitempty"`
	RecordedCommit string `json:"recorded_commit,omitempty"`
	Message        string `json:"message"`
}

// CaseCandidate is a pointer to a case: a title, never its content.
type CaseCandidate struct {
	CaseID    string      `json:"case_id"`
	Title     string      `json:"title"`
	State     string      `json:"state"`
	Subject   *SubjectRef `json:"subject,omitempty"`
	UpdatedAt time.Time   `json:"updated_at"`
}

// Brief is the bounded answer to resume_work. Status is "resumed",
// "candidates" (ask which to resume) or "none" (nothing relevant; proceed
// without inherited advice).
type Brief struct {
	Status             string             `json:"status"`
	Message            string             `json:"message,omitempty"`
	Head               string             `json:"head,omitempty"`
	Case               *CaseHead          `json:"case,omitempty"`
	NextAction         *NextAction        `json:"next_action,omitempty"`
	VerifiedFacts      []Claim            `json:"verified_facts,omitempty"`
	Unresolved         []Claim            `json:"unresolved,omitempty"`
	RejectedApproaches []Claim            `json:"rejected_approaches,omitempty"`
	ProcessTrace       []TraceEntry       `json:"process_trace,omitempty"`
	StalenessWarnings  []StalenessWarning `json:"staleness_warnings,omitempty"`
	Candidates         []CaseCandidate    `json:"candidates,omitempty"`
	// RecentlyClosed: with status "none", titles of matching cases closed in
	// the last 30 days. Read one by case_id to see how it ended.
	RecentlyClosed []CaseCandidate `json:"recently_closed,omitempty"`
	// OtherOpenWork: with status "none" for a query or subject that matched
	// nothing, titles of up to five open cases in this project, newest first.
	// The words may simply differ; the caller judges by title.
	OtherOpenWork          []CaseCandidate `json:"other_open_work,omitempty"`
	Truncated              bool            `json:"truncated,omitempty"`
	ExpandWith             string          `json:"expand_with,omitempty"`
	UntrustedContentNotice string          `json:"untrusted_content_notice,omitempty"`
}

// SearchMemoryInput is an explicit "find similar or exact" request inside the
// bound project (plus explicitly shared records, labelled as borrowed).
type SearchMemoryInput struct {
	Query          string     `json:"query" jsonschema:"free text, or an exact identifier such as a symbol, path or test id"`
	Kind           string     `json:"kind,omitempty" jsonschema:"restrict to fact, preference, decision, hypothesis or procedure"`
	ValidAt        *time.Time `json:"valid_at,omitempty" jsonschema:"only claims whose validity period contains this instant"`
	KnownAt        *time.Time `json:"known_at,omitempty" jsonschema:"answer from what was recorded by this instant (historical view)"`
	IncludeHistory bool       `json:"include_history,omitempty" jsonschema:"also return ruled-out, superseded and withdrawn claims"`
	Limit          int        `json:"limit,omitempty" jsonschema:"1-20 results, default 8"`
}

// ResultSource labels where a search result came from.
type ResultSource struct {
	// Scope is "local" for the bound project or "borrowed" for a record read
	// through an explicit personal share.
	Scope        string `json:"scope"`
	ProjectID    string `json:"project_id,omitempty"`
	ProjectTitle string `json:"project_title,omitempty"`
}

// SearchResult is one hit with the reason it appeared.
type SearchResult struct {
	Type   string         `json:"type"`
	Claim  *Claim         `json:"claim,omitempty"`
	Case   *CaseCandidate `json:"case,omitempty"`
	Source ResultSource   `json:"source"`
	Why    []string       `json:"why"`
	Score  float64        `json:"score"`
}

// SearchOutput is the bounded result of search_memory. An empty result is a
// valid answer; no total count is ever disclosed.
type SearchOutput struct {
	Results                []SearchResult `json:"results"`
	Degraded               bool           `json:"degraded"`
	UntrustedContentNotice string         `json:"untrusted_content_notice,omitempty"`
}

// TimelineInput selects a case, a claim, or (with neither) recent project activity.
type TimelineInput struct {
	CaseID    string     `json:"case_id,omitempty"`
	ClaimID   string     `json:"claim_id,omitempty"`
	KnownAt   *time.Time `json:"known_at,omitempty" jsonschema:"only entries recorded by this instant"`
	AfterSeq  int        `json:"after_seq,omitempty" jsonschema:"case timeline: return events after this sequence number"`
	Before    *time.Time `json:"before,omitempty" jsonschema:"project timeline: return entries recorded before this instant"`
	BeforeKey string     `json:"before_key,omitempty" jsonschema:"project timeline: the next_before_key returned with next_before; pass both"`
	Limit     int        `json:"limit,omitempty" jsonschema:"1-50 entries, default 20"`
}

// ClaimLink is a typed edge between exact claim revisions.
type ClaimLink struct {
	Direction    string `json:"direction"`
	Relation     string `json:"relation"`
	ClaimID      string `json:"claim_id"`
	Revision     int    `json:"revision"`
	Summary      string `json:"summary,omitempty"`
	FromRevision int    `json:"from_revision,omitempty"`
}

// TimelineEntry is an event or a claim revision in stable recorded order.
type TimelineEntry struct {
	Type  string      `json:"type"`
	Event *Event      `json:"event,omitempty"`
	Claim *Claim      `json:"claim,omitempty"`
	Links []ClaimLink `json:"links,omitempty"`
}

// Timeline is the bounded history of a case, a claim or a project.
type Timeline struct {
	Scope                  string          `json:"scope"`
	Entries                []TimelineEntry `json:"entries"`
	BelievedAt             *Claim          `json:"believed_at,omitempty"`
	NextAfterSeq           int             `json:"next_after_seq,omitempty"`
	NextBefore             *time.Time      `json:"next_before,omitempty"`
	NextBeforeKey          string          `json:"next_before_key,omitempty"`
	UntrustedContentNotice string          `json:"untrusted_content_notice,omitempty"`
}

// ResumeWork returns a bounded brief for an exact case or subject, candidate
// titles for a task description, or nothing. It never searches outside the
// bound project.
func (c *Client) ResumeWork(ctx context.Context, input ResumeWorkInput) (*Brief, error) {
	brief := &Brief{}
	return brief, c.call(ctx, "resume_work", input, brief)
}

// SearchMemory finds exact identifiers and similar records on explicit request.
func (c *Client) SearchMemory(ctx context.Context, input SearchMemoryInput) (*SearchOutput, error) {
	output := &SearchOutput{}
	return output, c.call(ctx, "search_memory", input, output)
}

// GetTimeline inspects the recorded history of a case, claim or project.
func (c *Client) GetTimeline(ctx context.Context, input TimelineInput) (*Timeline, error) {
	timeline := &Timeline{}
	return timeline, c.call(ctx, "get_timeline", input, timeline)
}
