// Package adapter turns the hook payload of each supported coding agent into
// the common capture.RawEvent. Adapters only extract: they never filter
// secrets and never truncate, because a later recorder stage does both.
package adapter

import (
	"errors"
	"sort"
	"time"

	"github.com/philmcc/pgengram/internal/capture"
)

// Agent kinds accepted by `pgengram record --agent <kind>`.
const (
	// KindClaudeCode is the agent kind of Anthropic's Claude Code.
	KindClaudeCode = "claude-code"
	// KindCodex is the agent kind of OpenAI's Codex command line agent.
	KindCodex = "codex"
	// KindAntigravity is the agent kind of Google's Antigravity.
	KindAntigravity = "antigravity"
	// KindOpenCode is the agent kind of OpenCode, fed by the pgengram plugin.
	KindOpenCode = "opencode"
	// KindGrok is the agent kind of Grok Build, desktop app and terminal.
	KindGrok = "grok"
)

// ErrMissingSessionIdentifier is returned when a payload names no session, so
// the event could not be attached to anything.
var ErrMissingSessionIdentifier = errors.New("adapter: payload has no session identifier")

// ErrNothingToRecord is returned for an event that is expected but says
// nothing worth keeping.
var ErrNothingToRecord = errors.New("adapter: nothing to record")

// Adapter maps one agent's hook payloads to capture.RawEvent values.
type Adapter interface {
	// Kind returns the agent kind this adapter handles, for example "codex".
	Kind() string
	// Normalise maps one hook payload to a RawEvent. now is used for
	// OccurredAt when the payload carries no timestamp.
	Normalise(payload []byte, now time.Time) (*capture.RawEvent, error)
}

// registeredAdaptersByKind holds the one adapter instance for each agent kind.
var registeredAdaptersByKind = map[string]Adapter{
	KindClaudeCode:  claudeCodeAdapter{},
	KindCodex:       codexAdapter{},
	KindAntigravity: antigravityAdapter{},
	KindOpenCode:    openCodeAdapter{},
	KindGrok:        grokAdapter{},
}

// For returns the adapter for agentKind, and false when the kind is unknown.
func For(agentKind string) (Adapter, bool) {
	agentAdapter, adapterExists := registeredAdaptersByKind[agentKind]
	return agentAdapter, adapterExists
}

// Kinds returns every supported agent kind in alphabetical order.
func Kinds() []string {
	agentKinds := make([]string, 0, len(registeredAdaptersByKind))
	for agentKind := range registeredAdaptersByKind {
		agentKinds = append(agentKinds, agentKind)
	}
	sort.Strings(agentKinds)
	return agentKinds
}

// newRawEvent builds the part of a RawEvent every adapter fills in the same
// way. It fails when the payload carried no session identifier.
func newRawEvent(agentKind string, agentSessionID string, originalEventName string, eventKind string, workingDirectory string, occurredAt time.Time) (*capture.RawEvent, error) {
	if agentSessionID == "" {
		return nil, ErrMissingSessionIdentifier
	}
	if eventKind == "" {
		eventKind = capture.KindOther
	}
	return &capture.RawEvent{
		AgentKind:         agentKind,
		AgentSessionID:    agentSessionID,
		EventKind:         eventKind,
		OriginalEventName: originalEventName,
		OccurredAt:        occurredAt,
		WorkingDirectory:  workingDirectory,
	}, nil
}
