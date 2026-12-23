// Package recorder turns one hook payload from a coding agent into a
// filtered event on the local queue. It is the only place raw agent output is
// handled: everything it writes has been cut to the design's limits and passed
// through the secret filter first. It opens no network connection.
package recorder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/philmcc/pgengram/internal/agentstore"
	"github.com/philmcc/pgengram/internal/capture"
	"github.com/philmcc/pgengram/internal/capture/adapter"
	"github.com/philmcc/pgengram/internal/capture/fingerprint"
	"github.com/philmcc/pgengram/internal/capture/projectkey"
	"github.com/philmcc/pgengram/internal/capture/redact"
	"github.com/philmcc/pgengram/internal/capture/spool"
	"github.com/philmcc/pgengram/internal/coordinate"
	"github.com/philmcc/pgengram/internal/gitcheck"
	"github.com/philmcc/pgengram/internal/openfolder"
)

// Outcome says what happened to one payload.
type Outcome struct {
	// Recorded is true when an event was queued.
	Recorded bool
	// SkipReason is set when nothing was queued on purpose.
	SkipReason string
	// EventKind and ClientSequence describe the queued event.
	EventKind      string
	ClientSequence int64
	// ShouldSend asks the caller to start the sender.
	ShouldSend bool
}

// Skip reasons.
const (
	SkipCaptureDisabled = "capture_disabled_by_environment"
	SkipPaused          = "capture_paused"
	SkipNotInstalled    = "agent_not_installed"
	SkipExcluded        = "folder_excluded"
	SkipIgnoreFile      = "ignore_file_present"
	SkipOwnCommand      = "pgengram_own_activity"
	SkipOtherAgent      = "sent_by_another_agent"
	SkipNothingToRecord = "nothing_to_record"
	SkipRepeatedPrompt  = "repeated_prompt"
	SkipKeptForTurnEnd  = "kept_for_turn_end"
)

// SendInterval is how long may pass between send attempts while events flow.
const SendInterval = 5 * time.Second

// rawWindowBytes bounds how much raw text is examined before filtering, so a
// huge output cannot slow the hook.
const rawWindowBytes = 64 * 1024

// Recorder records payloads for the agents installed in one store.
type Recorder struct {
	Store            *agentstore.Store
	Now              func() time.Time
	HomeDirectory    string
	LookupEnv        func(string) string
	WorkingDirectory func() (string, error)
}

// New returns a recorder with real clock, environment and home directory.
func New(store *agentstore.Store) *Recorder {
	homeDirectory, _ := os.UserHomeDir()
	return &Recorder{Store: store, Now: time.Now, HomeDirectory: homeDirectory, LookupEnv: os.Getenv, WorkingDirectory: os.Getwd}
}

// Record handles one hook payload. An error means the payload could not be
// understood or queued; the caller logs it and still exits successfully,
// because a hook must never disturb the agent.
func (r *Recorder) Record(ctx context.Context, agentKind string, payload []byte) (Outcome, error) {
	if strings.EqualFold(r.LookupEnv(capture.DisableCaptureEnvironmentName), capture.DisableCaptureEnvironmentValue) {
		return Outcome{SkipReason: SkipCaptureDisabled}, nil
	}
	settings, err := r.Store.LoadSettings()
	if err != nil {
		return Outcome{}, err
	}
	if settings.Paused {
		return Outcome{SkipReason: SkipPaused}, nil
	}
	// An agent kind nothing can read is a mistake in the hook command, not an
	// agent that is merely not installed, so it is an error and never a skip.
	agentAdapter, known := adapter.For(agentKind)
	if !known {
		return Outcome{}, fmt.Errorf("no adapter for agent kind %q", agentKind)
	}
	if agentKind == adapter.KindClaudeCode && adapter.IsSentByGrok(payload, r.LookupEnv) {
		return Outcome{SkipReason: SkipOtherAgent}, nil
	}
	profile, err := r.Store.LoadProfile(agentKind)
	if err != nil {
		if errors.Is(err, agentstore.ErrNotInstalled) {
			return Outcome{SkipReason: SkipNotInstalled}, nil
		}
		return Outcome{}, err
	}
	now := r.Now()
	raw, err := agentAdapter.Normalise(payload, now)
	if errors.Is(err, adapter.ErrNothingToRecord) {
		return Outcome{SkipReason: SkipNothingToRecord}, nil
	}
	if err != nil {
		return Outcome{}, fmt.Errorf("normalise %s payload: %w", agentKind, err)
	}
	if isOwnActivity(raw) {
		return Outcome{SkipReason: SkipOwnCommand}, nil
	}

	workingDirectory := raw.WorkingDirectory
	if workingDirectory == "" || !filepath.IsAbs(workingDirectory) {
		if workingDirectory, err = r.WorkingDirectory(); err != nil {
			return Outcome{}, fmt.Errorf("no working directory: %w", err)
		}
	}
	if canonical, err := filepath.EvalSymlinks(workingDirectory); err == nil {
		workingDirectory = canonical
	}
	if settings.IsPathExcluded(workingDirectory) {
		return Outcome{SkipReason: SkipExcluded}, nil
	}
	resolved, err := projectkey.OpenCache(r.Store.ProjectKeyCachePath()).Resolve(ctx, workingDirectory, profile.DeviceID)
	if err != nil {
		return Outcome{}, fmt.Errorf("resolve project: %w", err)
	}
	if resolved.Ignored {
		return Outcome{SkipReason: SkipIgnoreFile}, nil
	}
	if settings.IsPathExcluded(resolved.RepositoryRoot) || settings.IsRepositoryExcluded(resolved.RepositoryRoot) {
		return Outcome{SkipReason: SkipExcluded}, nil
	}

	openfolder.Note(r.Store, agentKind, resolved.RepositoryRoot, now)
	if skipReason := r.applyTurnMemory(raw); skipReason != "" {
		return Outcome{SkipReason: skipReason}, nil
	}
	if raw.EventKind == capture.KindTurnEnded {
		noteWorkingState(ctx, raw, workingDirectory)
	}
	event := r.Filter(raw, resolved)
	queue, err := spool.Open(r.Store.SpoolDirectory())
	if err != nil {
		return Outcome{}, fmt.Errorf("open queue: %w", err)
	}
	sequence, err := queue.Append(event)
	if err != nil {
		return Outcome{}, fmt.Errorf("queue event: %w", err)
	}
	// Agents on this computer see each other's edits at once. It is advice,
	// so a failure here does not matter to the recording.
	_ = coordinate.Open(r.Store, event.ProjectKey).RecordLocal(event, resolved.RepositoryRoot)
	outcome := Outcome{Recorded: true, EventKind: event.EventKind, ClientSequence: sequence}
	switch event.EventKind {
	case capture.KindSessionStarted, capture.KindTurnEnded, capture.KindSessionEnded:
		outcome.ShouldSend = true
	default:
		lastAttempt, _ := queue.LastSendAttempt()
		outcome.ShouldSend = now.Sub(lastAttempt) >= SendInterval
	}
	return outcome, nil
}

// workingStateTimeout bounds the look at the checkout, so that a very large
// repository cannot hold up the agent.
const workingStateTimeout = 500 * time.Millisecond

// noteWorkingState adds what is uncommitted and unpushed. Outside a
// repository, or when git is slow, it adds nothing.
func noteWorkingState(ctx context.Context, raw *capture.RawEvent, workingDirectory string) {
	limited, cancel := context.WithTimeout(ctx, workingStateTimeout)
	defer cancel()
	state, err := gitcheck.Checkout{Directory: workingDirectory}.WorkingState(limited)
	if err != nil {
		return
	}
	raw.UncommittedFiles, raw.UnpushedCommits = &state.UncommittedFiles, state.UnpushedCommits
}

// ownToolNames are pgengram's tools whose names no other server is likely to
// use. Grok Build reports MCP tools without saying which server they are from.
var ownToolNames = map[string]bool{
	"get_briefing": true, "resume_work": true, "leave_handover": true, "record_claim": true, "revise_claim": true,
	"open_case": true, "get_case": true, "search_memory": true,
}

// isOwnActivity reports pgengram's own commands and tool calls, which are not
// recorded.
func isOwnActivity(raw *capture.RawEvent) bool {
	toolName := strings.ToLower(raw.ToolName)
	if strings.HasPrefix(toolName, "mcp__pgengram") || strings.HasPrefix(toolName, "pgengram") ||
		raw.AgentKind == adapter.KindGrok && ownToolNames[strings.TrimPrefix(toolName, "mcp:")] {
		return true
	}
	for _, field := range strings.Fields(raw.CommandLine) {
		if strings.Contains(field, "=") && !strings.HasPrefix(field, "/") && !strings.HasPrefix(field, ".") {
			continue // leading environment assignment
		}
		return filepath.Base(strings.Trim(field, `"'`)) == "pgengram"
	}
	return false
}

// StoredPath returns a file path as it is stored: relative to the repository
// when it is inside it, without the directories in between when it is
// elsewhere under the home directory, and filtered for secrets. A relative
// path is taken from the agent's working directory, as Codex patches write it.
func (r *Recorder) StoredPath(path, workingDirectory, repositoryRoot string) string {
	if path != "" && !filepath.IsAbs(path) && filepath.IsAbs(workingDirectory) {
		path = filepath.Join(workingDirectory, path)
	}
	shortened := redact.Path(path, repositoryRoot, r.HomeDirectory)
	if shortened == path || strings.HasPrefix(shortened, "~") {
		// Not inside the repository as written. The repository root is
		// canonical while agents report paths as the user reached them,
		// so a path through a symbolic link is compared again resolved.
		if canonical := canonicalPath(path); canonical != path {
			if viaCanonical := redact.Path(canonical, repositoryRoot, canonicalPath(r.HomeDirectory)); viaCanonical != canonical {
				shortened = viaCanonical
			}
		}
	}
	return truncate(redact.Text(shortened), 500)
}

// Filter builds the stored event from a raw one: limits, secret filtering,
// path shortening and fingerprints. It is exported for tests.
func (r *Recorder) Filter(raw *capture.RawEvent, resolved *projectkey.Resolved) *capture.Event {
	event := &capture.Event{
		AgentKind:      raw.AgentKind,
		AgentSessionID: truncate(raw.AgentSessionID, capture.MaximumAgentSessionIDCharacters),
		EventKind:      raw.EventKind,
		OccurredAt:     raw.OccurredAt.UTC(),
		ProjectKey:     resolved.ExternalKey,
		ProjectTitle:   truncate(resolved.Title, capture.MaximumProjectTitleCharacters),
		SourceCommit:   resolved.SourceCommit,
		SourceBranch:   truncate(resolved.SourceBranch, 255),
		ToolName:       truncate(raw.ToolName, capture.MaximumToolNameCharacters),
		ToolCategory:   raw.ToolCategory,
	}
	detail := map[string]any{}
	shortenPath := func(path string) string {
		return r.StoredPath(path, raw.WorkingDirectory, resolved.RepositoryRoot)
	}

	switch raw.EventKind {
	case capture.KindPrompt:
		prompt := clean(raw.PromptText, capture.MaximumPromptCharacters)
		event.Summary = truncate(prompt, capture.MaximumSummaryCharacters)
		if utf8.RuneCountInString(prompt) > capture.MaximumSummaryCharacters {
			detail["prompt"] = prompt
		}
	case capture.KindToolSucceeded, capture.KindToolFailed:
		failed := raw.EventKind == capture.KindToolFailed
		switch raw.ToolCategory {
		case capture.CategoryShell:
			command := clean(raw.CommandLine, capture.MaximumSummaryCharacters)
			event.Summary = command
			event.CommandFingerprint = fingerprint.Command(raw.CommandLine)
			if raw.ExitStatus != nil {
				detail["exit_status"] = *raw.ExitStatus
			}
			detail["output_bytes"] = len(raw.CommandOutput)
			if failed {
				// Filtered before the error line is picked and cut, so a
				// secret on that line cannot be cut in half and missed.
				filteredOutput := filteredWindow(raw.CommandOutput)
				errorFingerprint, errorLine := fingerprint.Error(filteredOutput)
				event.ErrorFingerprint = errorFingerprint
				if errorLine != "" {
					detail["error_line"] = truncate(errorLine, 300)
				}
				if excerpt := failureExcerptOfFiltered(filteredOutput); excerpt != "" {
					detail["output_excerpt"] = excerpt
				}
			}
		case capture.CategoryEdit:
			path := shortenPath(raw.FilePath)
			event.Summary = "edit " + path
			detail["file_path"] = path
			if len(raw.OtherFilePaths) > 0 {
				otherPaths := make([]string, 0, len(raw.OtherFilePaths))
				for _, otherPath := range raw.OtherFilePaths {
					otherPaths = append(otherPaths, shortenPath(otherPath))
				}
				detail["other_file_paths"] = otherPaths
				event.Summary = fmt.Sprintf("edit %s and %d more", path, len(otherPaths))
			}
			if raw.LinesAdded != nil {
				detail["lines_added"] = *raw.LinesAdded
			}
			if raw.LinesRemoved != nil {
				detail["lines_removed"] = *raw.LinesRemoved
			}
		case capture.CategoryRead:
			path := shortenPath(raw.FilePath)
			event.Summary = "read " + path
			detail["file_path"] = path
		default:
			arguments := clean(raw.ToolArguments, capture.MaximumToolArgumentCharacters)
			event.Summary = truncate(strings.TrimSpace(raw.ToolName+" "+arguments), 300)
			if arguments != "" {
				detail["arguments"] = arguments
			}
		}
		if raw.ResultByteCount != nil {
			detail["result_bytes"] = *raw.ResultByteCount
		}
		if raw.DurationMilliseconds != nil {
			detail["duration_ms"] = *raw.DurationMilliseconds
		}
		if failed && raw.ToolCategory != capture.CategoryShell {
			if excerpt := failureExcerpt(raw.CommandOutput); excerpt != "" {
				detail["output_excerpt"] = excerpt
			}
		}
	case capture.KindTurnEnded:
		// The end matters most: it is where an agent asks its question.
		message := truncateMiddle(filteredWindow(raw.LastAssistantMessage), capture.MaximumLastMessageCharacters)
		event.Summary = truncateMiddle(message, capture.MaximumSummaryCharacters)
		if utf8.RuneCountInString(message) > capture.MaximumSummaryCharacters {
			detail["last_message"] = message
		}
		if raw.UncommittedFiles != nil {
			detail["uncommitted_files"] = *raw.UncommittedFiles
		}
		if raw.UnpushedCommits != nil {
			detail["unpushed_commits"] = *raw.UnpushedCommits
		}
	}
	if event.Summary == "" {
		event.Summary = truncate(raw.OriginalEventName, capture.MaximumOriginalEventNameLength)
	}
	if raw.OriginalEventName != "" && raw.EventKind == capture.KindOther {
		detail["original_event"] = truncate(raw.OriginalEventName, capture.MaximumOriginalEventNameLength)
	}
	event.Detail = fitDetail(detail)
	return event
}

// canonicalPath resolves the symbolic links of an absolute path. A file that
// does not exist (yet, or any more) is resolved through its nearest existing
// parent. Any other path is returned unchanged.
func canonicalPath(path string) string {
	if path == "" || !filepath.IsAbs(path) {
		return path
	}
	existing, missing := filepath.Clean(path), ""
	for {
		if resolved, err := filepath.EvalSymlinks(existing); err == nil {
			return filepath.Join(resolved, missing)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return path
		}
		existing, missing = parent, filepath.Join(filepath.Base(existing), missing)
	}
}

// windowBoundaryCharacters separate the words a window cut must not split.
const windowBoundaryCharacters = " \t\r\n"

// window returns at most rawWindowBytes of text: the start and the end. Each
// cut is moved to the nearest white space inside the kept part, so a secret
// at a cut is dropped whole instead of being left in half, where the filter
// would no longer recognise it.
func window(text string) string {
	if len(text) <= rawWindowBytes {
		return text
	}
	half := rawWindowBytes / 2
	head, tail := text[:half], text[len(text)-half:]
	if boundary := strings.LastIndexAny(head, windowBoundaryCharacters); boundary >= 0 {
		head = head[:boundary]
	}
	if boundary := strings.IndexAny(tail, windowBoundaryCharacters); boundary >= 0 {
		tail = tail[boundary+1:]
	}
	return strings.ToValidUTF8(head, "") + "\n" + strings.ToValidUTF8(tail, "")
}

// filteredWindow returns the examined part of text with secrets filtered.
func filteredWindow(text string) string {
	return redact.Text(window(strings.ToValidUTF8(text, "")))
}

// clean filters secrets from text and cuts it to a number of characters.
// Filtering comes first so a secret is never cut in half and missed.
func clean(text string, maximumCharacters int) string {
	return truncate(filteredWindow(text), maximumCharacters)
}

// truncateMiddle cuts text to a number of characters by leaving out its
// middle. Its input must already be filtered.
func truncateMiddle(text string, maximumCharacters int) string {
	runes := []rune(text)
	if len(runes) <= maximumCharacters {
		return text
	}
	const gap = "\n…\n"
	half := (maximumCharacters - utf8.RuneCountInString(gap)) / 2
	return string(runes[:half]) + gap + string(runes[len(runes)-half:])
}

func truncate(text string, maximumCharacters int) string {
	if utf8.RuneCountInString(text) <= maximumCharacters {
		return text
	}
	runes := []rune(text)
	return string(runes[:maximumCharacters])
}

// failureExcerpt keeps the first and last lines of a failed command's output.
func failureExcerpt(output string) string {
	return failureExcerptOfFiltered(filteredWindow(output))
}

// failureExcerptOfFiltered builds the excerpt from output that has already
// been through the secret filter. Lines are cut only after filtering.
func failureExcerptOfFiltered(filteredOutput string) string {
	lines := strings.Split(strings.TrimRight(filteredOutput, "\n"), "\n")
	if len(lines) == 1 && strings.TrimSpace(lines[0]) == "" {
		return ""
	}
	var kept []string
	if len(lines) <= 2*capture.MaximumFailureOutputLines {
		kept = lines
	} else {
		kept = append(kept, lines[:capture.MaximumFailureOutputLines]...)
		kept = append(kept, fmt.Sprintf("… %d lines omitted …", len(lines)-2*capture.MaximumFailureOutputLines))
		kept = append(kept, lines[len(lines)-capture.MaximumFailureOutputLines:]...)
	}
	for index, line := range kept {
		kept[index] = truncate(line, 400)
	}
	filtered := strings.Join(kept, "\n")
	if utf8.RuneCountInString(filtered) <= capture.MaximumFailureOutputCharacters {
		return filtered
	}
	// Keep both ends: the cause is usually at the end, the command at the start.
	runes := []rune(filtered)
	half := capture.MaximumFailureOutputCharacters/2 - 3
	return string(runes[:half]) + "\n…\n" + string(runes[len(runes)-half:])
}

// fitDetail drops the largest optional fields until the detail fits.
func fitDetail(detail map[string]any) map[string]any {
	if len(detail) == 0 {
		return nil
	}
	for _, droppable := range []string{"", "last_message", "prompt", "output_excerpt", "arguments", "error_line", "other_file_paths", "file_path"} {
		if droppable != "" {
			delete(detail, droppable)
		}
		encoded, err := json.Marshal(detail)
		if err == nil && len(encoded) <= capture.MaximumDetailBytes {
			if len(detail) == 0 {
				return nil
			}
			return detail
		}
	}
	return nil
}
