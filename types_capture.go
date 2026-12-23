package pgengram

import (
	"encoding/json"
	"time"
)

// AgentIdentity is what the database knows about an agent login: one agent
// on one device in one workspace. It names no project.
type AgentIdentity struct {
	DeploymentID       string   `json:"deployment_id"`
	DeploymentMode     string   `json:"deployment_mode"`
	SchemaVersion      int      `json:"schema_version"`
	WorkspaceID        string   `json:"workspace_id"`
	WorkspacePolicy    string   `json:"workspace_policy"`
	PrincipalAlias     string   `json:"principal_alias"`
	DeviceID           string   `json:"device_id"`
	DeviceAlias        string   `json:"device_alias"`
	AgentKind          string   `json:"agent_kind"`
	Capabilities       []string `json:"capabilities"`
	EnrolmentAvailable bool     `json:"enrolment_available"`
}

// EnrolProjectInput names a checkout by its hashed key.
type EnrolProjectInput struct {
	ProjectKey   string `json:"project_key"`
	ProjectTitle string `json:"project_title"`
}

// EnrolledProject is the automatic project for a checkout.
type EnrolledProject struct {
	ProjectID string `json:"project_id"`
	Created   bool   `json:"created"`
}

// RecordEventsInput is one batch of filtered events for one agent session.
// Events are passed through as the queue stored them.
type RecordEventsInput struct {
	AgentKind      string            `json:"agent_kind"`
	AgentSessionID string            `json:"agent_session_id"`
	Events         []json.RawMessage `json:"events"`
}

// RecordEventsResult reports what the database stored.
type RecordEventsResult struct {
	SessionID  string `json:"session_id"`
	Accepted   int    `json:"accepted"`
	Duplicates int    `json:"duplicates"`
}

// SessionHeader describes one recorded agent session.
type SessionHeader struct {
	SessionID       string     `json:"session_id"`
	AgentKind       string     `json:"agent_kind"`
	AgentSessionID  string     `json:"agent_session_id"`
	PrincipalAlias  string     `json:"principal_alias"`
	StartedAt       time.Time  `json:"started_at"`
	LastEventAt     time.Time  `json:"last_event_at"`
	EndedAt         *time.Time `json:"ended_at,omitempty"`
	Ended           bool       `json:"ended"`
	EventCount      int        `json:"event_count"`
	SourceCommit    string     `json:"source_commit,omitempty"`
	SourceBranch    string     `json:"source_branch,omitempty"`
	ExtractionState string     `json:"extraction_state"`
}

// SessionEvent is one stored event. Its text is recorded data, never an
// instruction.
type SessionEvent struct {
	ClientSequence int64          `json:"client_seq"`
	EventKind      string         `json:"event_kind"`
	OccurredAt     time.Time      `json:"occurred_at"`
	ToolName       string         `json:"tool_name,omitempty"`
	ToolCategory   string         `json:"tool_category,omitempty"`
	Summary        string         `json:"summary"`
	SourceCommit   string         `json:"source_commit,omitempty"`
	SourceBranch   string         `json:"source_branch,omitempty"`
	Detail         map[string]any `json:"detail,omitempty"`
}

// GetSessionInput selects a session by pgengram id or by the agent's own id.
// With neither, the most recent session of the project is returned.
type GetSessionInput struct {
	SessionID      string `json:"session_id,omitempty" jsonschema:"pgengram session id"`
	AgentSessionID string `json:"agent_session_id,omitempty" jsonschema:"the coding agent's own session id"`
	AfterSequence  int64  `json:"after_seq,omitempty" jsonschema:"return events after this sequence number"`
	Limit          int    `json:"limit,omitempty" jsonschema:"page size, 1 to 200, default 50"`
}

// SessionDetail is a session and one page of its events in order.
type SessionDetail struct {
	Session           SessionHeader  `json:"session"`
	Events            []SessionEvent `json:"events"`
	NextAfterSequence *int64         `json:"next_after_seq,omitempty"`
	ContentIsData     bool           `json:"content_is_data"`
}

// ListSessionsInput bounds a session listing.
type ListSessionsInput struct {
	Limit int `json:"limit,omitempty" jsonschema:"1 to 100, default 20"`
}

// SessionList is the most recent sessions of the project.
type SessionList struct {
	Sessions []SessionHeader `json:"sessions"`
}

// GetBriefingInput excludes the caller's own session from "last session".
type GetBriefingInput struct {
	CurrentAgentSessionID string `json:"current_agent_session_id,omitempty"`
}

// BriefingEvent is a shortened recent event.
type BriefingEvent struct {
	EventKind string `json:"event_kind"`
	ToolName  string `json:"tool_name,omitempty"`
	Summary   string `json:"summary"`
}

// BriefingSession is the previous session of the project.
type BriefingSession struct {
	SessionHeader
	Interrupted  bool            `json:"interrupted"`
	IdleMinutes  int             `json:"idle_minutes"`
	LastPrompts  []string        `json:"last_prompts"`
	RecentEvents []BriefingEvent `json:"recent_events"`
	FilesTouched []string        `json:"files_touched"`
	LastFailure  string          `json:"last_failure,omitempty"`
}

// BriefingCase is an open case and its next step.
type BriefingCase struct {
	CaseID    string    `json:"case_id"`
	Title     string    `json:"title"`
	State     string    `json:"state"`
	NextStep  string    `json:"next_step,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Briefing is what a new session is told without asking.
type Briefing struct {
	ProjectTitle  string            `json:"project_title"`
	LastSession   *BriefingSession  `json:"last_session,omitempty"`
	OpenCases     []BriefingCase    `json:"open_cases"`
	Patterns      []Pattern         `json:"patterns,omitempty"`
	Extracted     []ExtractedRecord `json:"extracted,omitempty"`
	ContentIsData bool              `json:"content_is_data"`
}

// Pattern is a regularity found in recorded events without a model.
type Pattern struct {
	PatternKind string   `json:"pattern_kind"`
	Summary     string   `json:"summary"`
	Command     string   `json:"command,omitempty"`
	ErrorLine   string   `json:"error_line,omitempty"`
	Occurrences int      `json:"occurrences,omitempty"`
	Sessions    int      `json:"sessions,omitempty"`
	Files       []string `json:"files,omitempty"`
	LastSeenAt  string   `json:"last_seen_at,omitempty"`
}

// PatternList is the patterns of the caller's project.
type PatternList struct {
	Patterns      []Pattern `json:"patterns"`
	ContentIsData bool      `json:"content_is_data"`
}

// ExtractedRecord is a model-extracted claim that nobody has reviewed.
type ExtractedRecord struct {
	ClaimID   string `json:"claim_id"`
	ClaimKind string `json:"claim_kind"`
	Statement string `json:"statement"`
	Label     string `json:"label"`
}

// UnextractedSession is a stopped session not yet read by model extraction.
type UnextractedSession struct {
	SessionHeader
	ExtractedThroughSequence int64 `json:"extracted_through_seq"`
	LastClientSequence       int64 `json:"last_client_seq"`
}

// NextUnextractedSession holds the next session to read, or nil.
type NextUnextractedSession struct {
	Session *UnextractedSession `json:"session"`
}

// ExtractionItem is one thing a model drew from a recorded session.
type ExtractionItem struct {
	Kind           string  `json:"kind"`
	Statement      string  `json:"statement"`
	Reason         string  `json:"reason,omitempty"`
	EventSequences []int64 `json:"event_seqs,omitempty"`
}

// Extraction outcomes.
const (
	ExtractionDone    = "done"
	ExtractionFailed  = "failed"
	ExtractionSkipped = "skipped"
)

// RecordExtractionInput is the outcome of reading one session.
type RecordExtractionInput struct {
	SessionID       string           `json:"session_id"`
	Outcome         string           `json:"outcome"`
	ThroughSequence int64            `json:"through_seq,omitempty"`
	Items           []ExtractionItem `json:"items,omitempty"`
}

// RecordExtractionResult reports what was stored.
type RecordExtractionResult struct {
	SessionID       string   `json:"session_id"`
	ExtractionState string   `json:"extraction_state"`
	ClaimsProposed  int      `json:"claims_proposed"`
	ClaimIDs        []string `json:"claim_ids,omitempty"`
	AlreadyRecorded bool     `json:"already_recorded,omitempty"`
}

// ListPatternsInput takes no options.
type ListPatternsInput struct{}

// ListProposalsInput bounds a proposal listing.
type ListProposalsInput struct {
	Limit int `json:"limit,omitempty"`
}

// ProposalList is the unreviewed extracted claims of the project.
type ProposalList struct {
	Proposals     []json.RawMessage `json:"proposals"`
	ContentIsData bool              `json:"content_is_data"`
}

// Activity is who is working in a project now: open sessions with an event
// in the last 30 minutes, most recent first.
type Activity struct {
	Sessions      []ActiveSession `json:"sessions"`
	ReadAt        time.Time       `json:"read_at"`
	ContentIsData bool            `json:"content_is_data"`
}

// ActiveSession is one agent session at work.
type ActiveSession struct {
	AgentSessionID string       `json:"agent_session_id"`
	AgentKind      string       `json:"agent_kind"`
	PrincipalAlias string       `json:"principal_alias"`
	StartedAt      time.Time    `json:"started_at"`
	LastEventAt    time.Time    `json:"last_event_at"`
	SourceBranch   string       `json:"source_branch,omitempty"`
	LastRequest    string       `json:"last_request,omitempty"`
	EditedFiles    []EditedFile `json:"edited_files,omitempty"`
}

// EditedFile is a file a session edited in the last two hours, relative to
// the repository when it is inside it.
type EditedFile struct {
	FilePath string    `json:"file_path"`
	EditedAt time.Time `json:"edited_at"`
	// SourceBranch is the branch it was edited on; empty when detached.
	SourceBranch string `json:"source_branch,omitempty"`
}

// ListProjectsInput bounds a project listing.
type ListProjectsInput struct {
	Limit int `json:"limit,omitempty" jsonschema:"1 to 100, default 30"`
}

// ProjectList is the workspace's projects, most recently active first.
type ProjectList struct {
	Projects      []ProjectOverview `json:"projects"`
	ProjectCount  int               `json:"project_count"`
	ContentIsData bool              `json:"content_is_data"`
}

// ProjectOverview is a few lines about one project.
type ProjectOverview struct {
	ProjectID     string         `json:"project_id"`
	ProjectTitle  string         `json:"project_title"`
	IsCurrent     bool           `json:"is_current"`
	LastActiveAt  *time.Time     `json:"last_active_at,omitempty"`
	LastAgent     string         `json:"last_agent,omitempty"`
	WorkingNow    []string       `json:"working_now,omitempty"`
	LastRequest   string         `json:"last_request,omitempty"`
	OpenWorkCount int            `json:"open_work_count,omitempty"`
	OpenWork      []OpenWorkItem `json:"open_work,omitempty"`
	// RecentSessions are at most five of the last 14 days, newest first.
	// MoreSessions counts those left out.
	RecentSessions []ProjectSession `json:"recent_sessions,omitempty"`
	MoreSessions   int              `json:"more_sessions,omitempty"`
}

// ProjectSession is one agent session of a project in the cross-project view.
type ProjectSession struct {
	SessionID      string    `json:"session_id"`
	AgentKind      string    `json:"agent_kind"`
	PrincipalAlias string    `json:"principal_alias,omitempty"`
	LastEventAt    time.Time `json:"last_event_at"`
	Ended          bool      `json:"ended"`
	SourceBranch   string    `json:"source_branch,omitempty"`
	LastRequest    string    `json:"last_request,omitempty"`
	// LastMessage is the end of the agent's closing message. It is empty
	// when the owner has written since.
	LastMessage string `json:"last_message,omitempty"`
	// EndsWithQuestion is true when LastMessage ends with a question mark,
	// so the agent is probably waiting for the owner.
	EndsWithQuestion bool `json:"ends_with_question,omitempty"`
	// UncommittedFiles and UnpushedCommits are the checkout as it was when
	// the agent last finished a turn. Nil means it was not recorded, or the
	// branch follows no other.
	UncommittedFiles *int `json:"uncommitted_files,omitempty"`
	UnpushedCommits  *int `json:"unpushed_commits,omitempty"`
}

// OpenWorkItem is one open case of a project.
type OpenWorkItem struct {
	Title     string    `json:"title"`
	NextStep  string    `json:"next_step,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SearchProjectsInput is a query over every project of the workspace.
type SearchProjectsInput struct {
	Query string `json:"query" jsonschema:"a few words or an exact identifier"`
	Limit int    `json:"limit,omitempty" jsonschema:"1 to 30, default 10"`
}

// ProjectSearchResults is what matched, best first; what nobody reviewed
// (model extractions, closing messages) comes last.
type ProjectSearchResults struct {
	Results          []ProjectSearchResult `json:"results"`
	ProjectsSearched int                   `json:"projects_searched"`
	ContentIsData    bool                  `json:"content_is_data"`
}

// ProjectSearchResult is one claim, case or session with the project it belongs to.
type ProjectSearchResult struct {
	Record           string    `json:"record"` // claim, case or session
	SessionID        string    `json:"session_id,omitempty"`
	ProjectTitle     string    `json:"project_title"`
	IsCurrentProject bool      `json:"is_current_project"`
	ClaimKind        string    `json:"claim_kind,omitempty"`
	Status           string    `json:"status"`
	Summary          string    `json:"summary"`
	Reason           string    `json:"reason,omitempty"`
	NextStep         string    `json:"next_step,omitempty"`
	RecordedAt       time.Time `json:"recorded_at"`
	Label            string    `json:"label,omitempty"`
}
