// Package capture defines the events pgengram records from coding agents.
// An adapter turns one agent's hook payload into a RawEvent. The recorder
// filters it into an Event, which is what the local queue holds and the
// database stores. Nothing in an Event is ever executed.
package capture

import "time"

// Event kinds stored in engram.session_event.event_kind.
const (
	KindSessionStarted  = "session_started"
	KindPrompt          = "prompt"
	KindToolSucceeded   = "tool_succeeded"
	KindToolFailed      = "tool_failed"
	KindTurnEnded       = "turn_ended"
	KindCompacted       = "compacted"
	KindSubagentStarted = "subagent_started"
	KindSubagentEnded   = "subagent_ended"
	KindSessionEnded    = "session_ended"
	KindOther           = "other"
)

// Tool categories stored in engram.session_event.tool_category.
const (
	CategoryShell  = "shell"
	CategoryEdit   = "edit"
	CategoryRead   = "read"
	CategorySearch = "search"
	CategoryMCP    = "mcp"
	CategoryWeb    = "web"
	CategoryOther  = "other"
)

// Limits from the design. Sizes are in characters unless named bytes.
const (
	MaximumSummaryCharacters         = 2000
	MaximumDetailBytes               = 8192
	MaximumPromptCharacters          = 4000
	MaximumFailureOutputLines        = 20
	MaximumFailureOutputCharacters   = 2000
	MaximumToolArgumentCharacters    = 1000
	MaximumLastMessageCharacters     = 4000
	MaximumEventsPerBatch            = 200
	DisableCaptureEnvironmentName    = "PGENGRAM_CAPTURE"
	DisableCaptureEnvironmentValue   = "off"
	RedactedPlaceholder              = "[redacted]"
	IgnoreFileName                   = ".pgengram-ignore"
	MaximumAgentSessionIDCharacters  = 200
	MaximumToolNameCharacters        = 200
	MaximumOriginalEventNameLength   = 100
	MaximumProjectTitleCharacters    = 300
	FingerprintHexadecimalCharacters = 16
)

// RawEvent is what an adapter extracts from one agent payload. It is
// unfiltered and never leaves the recorder process.
type RawEvent struct {
	AgentKind            string
	AgentSessionID       string
	EventKind            string
	OriginalEventName    string
	OccurredAt           time.Time
	WorkingDirectory     string
	ToolName             string
	ToolCategory         string
	PromptText           string
	CommandLine          string
	CommandOutput        string
	ExitStatus           *int
	DurationMilliseconds *int64
	FilePath             string
	// OtherFilePaths are the further files of an edit that changed several.
	OtherFilePaths []string
	LinesAdded     *int
	LinesRemoved   *int
	// ToolArguments is the tool input as compact JSON.
	ToolArguments        string
	ResultByteCount      *int
	LastAssistantMessage string
	// UncommittedFiles and UnpushedCommits describe the checkout when a turn
	// ended. Nil means unknown.
	UncommittedFiles *int
	UnpushedCommits  *int
	// IsClosingMessageDraft marks an event that only carries a reply in
	// LastAssistantMessage, to be kept until the turn ends.
	IsClosingMessageDraft bool
	// RemembersPrompt is set for an agent that repeats the prompt with every
	// model call, and PromptMayBeRepeated on the calls that may be repeats.
	RemembersPrompt     bool
	PromptMayBeRepeated bool
}

// Event is the filtered record that is queued locally and sent to the
// database.
type Event struct {
	AgentKind          string         `json:"agent_kind"`
	AgentSessionID     string         `json:"agent_session_id"`
	ClientSequence     int64          `json:"client_seq"`
	EventKind          string         `json:"event_kind"`
	OccurredAt         time.Time      `json:"occurred_at"`
	ProjectKey         string         `json:"project_key"`
	ProjectTitle       string         `json:"project_title"`
	SourceCommit       string         `json:"source_commit,omitempty"`
	SourceBranch       string         `json:"source_branch,omitempty"`
	ToolName           string         `json:"tool_name,omitempty"`
	ToolCategory       string         `json:"tool_category,omitempty"`
	Summary            string         `json:"summary"`
	CommandFingerprint string         `json:"command_fingerprint,omitempty"`
	ErrorFingerprint   string         `json:"error_fingerprint,omitempty"`
	Detail             map[string]any `json:"detail,omitempty"`
}
