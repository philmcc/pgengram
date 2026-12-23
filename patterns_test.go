package pgengram_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/admin"
	"github.com/philmcc/pgengram/internal/testpg"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// eventFingerprint is a well-formed 16 hex digit fingerprint for a label, as
// the device computes for a masked command or error line.
func eventFingerprint(label string) string {
	digest := sha256.Sum256([]byte(label))
	return hex.EncodeToString(digest[:8])
}

// sessionScript builds the events of one agent session in client order. Each
// event happens one second after the previous one, starting at startedAt.
type sessionScript struct {
	startedAt      time.Time
	events         []json.RawMessage
	lastSequence   int64
	agentSessionID string
}

func newSessionScript(agentSessionID string, startedAt time.Time) *sessionScript {
	return &sessionScript{startedAt: startedAt, agentSessionID: agentSessionID}
}

// stoppedTwoHoursAgo is a start time that leaves a short session idle for
// well over the 30 minutes after which it counts as stopped.
func stoppedTwoHoursAgo() time.Time { return time.Now().Add(-2 * time.Hour) }

func (s *sessionScript) add(eventKind, summary string, overrides map[string]any) int64 {
	s.lastSequence++
	s.events = append(s.events, sessionEventAt(s.startedAt.Add(time.Duration(s.lastSequence)*time.Second), s.lastSequence, eventKind, summary, overrides))
	return s.lastSequence
}

func (s *sessionScript) prompt(promptText string) int64 { return s.add("prompt", promptText, nil) }

func (s *sessionScript) ended() int64 { return s.add("session_ended", "", nil) }

// failed is a shell command that failed with an error line. The fingerprints
// are derived from the command and the error line.
func (s *sessionScript) failed(command, errorLine string) int64 {
	return s.add("tool_failed", command, map[string]any{"tool_name": "Bash", "tool_category": "shell",
		"command_fingerprint": eventFingerprint(command), "error_fingerprint": eventFingerprint(errorLine),
		"detail": map[string]any{"error_line": errorLine}})
}

func (s *sessionScript) passed(command string) int64 {
	return s.add("tool_succeeded", command, map[string]any{"tool_name": "Bash", "tool_category": "shell",
		"command_fingerprint": eventFingerprint(command)})
}

func (s *sessionScript) edited(filePath string) int64 {
	return s.add("tool_succeeded", "edit "+filePath, map[string]any{"tool_name": "Edit", "tool_category": "edit",
		"detail": map[string]any{"file_path": filePath}})
}

func (s *sessionScript) editFailed(filePath string) int64 {
	return s.add("tool_failed", "edit "+filePath, map[string]any{"tool_name": "Edit", "tool_category": "edit",
		"detail": map[string]any{"file_path": filePath}})
}

// record sends the script as one batch and returns the pgengram session id.
func (s *sessionScript) record(t testing.TB, client *pgengram.Client, agentKind string) string {
	t.Helper()
	result := mustRecordEvents(t, client, agentKind, s.agentSessionID, s.events...)
	if result.Accepted != len(s.events) {
		t.Fatalf("session %q: %d of %d events accepted", s.agentSessionID, result.Accepted, len(s.events))
	}
	return result.SessionID
}

// mustRecordStoppedSession records a session of eventCount events whose last
// event is session_ended, and returns its pgengram session id.
func mustRecordStoppedSession(t testing.TB, client *pgengram.Client, agentKind, agentSessionID string, startedAt time.Time, eventCount int) string {
	t.Helper()
	script := newSessionScript(agentSessionID, startedAt)
	for script.lastSequence < int64(eventCount-1) {
		script.prompt(fmt.Sprintf("step %d of %s", script.lastSequence+1, agentSessionID))
	}
	script.ended()
	return script.record(t, client, agentKind)
}

func mustListPatterns(t testing.TB, client *pgengram.Client) []pgengram.Pattern {
	t.Helper()
	list, err := client.ListPatterns(testContext(t), pgengram.ListPatternsInput{})
	if err != nil {
		t.Fatalf("list patterns: %v", err)
	}
	if !list.ContentIsData {
		t.Fatal("patterns must be marked as data")
	}
	return list.Patterns
}

func patternsOfKind(patterns []pgengram.Pattern, patternKind string) []pgengram.Pattern {
	matching := []pgengram.Pattern{}
	for _, pattern := range patterns {
		if pattern.PatternKind == patternKind {
			matching = append(matching, pattern)
		}
	}
	return matching
}

// rawAPICall calls an API function with arbitrary JSON, for input the typed
// client cannot produce and for output fields the typed client drops.
func rawAPICall(t testing.TB, connection rowCounter, client *pgengram.Client, operation string, input any) (json.RawMessage, error) {
	t.Helper()
	var resultJSON []byte
	err := connection.QueryRow(testContext(t), `SELECT engram.`+operation+`($1::uuid, $2::uuid, $3::jsonb)`,
		client.Binding().DeploymentID, client.Binding().ProjectID, encodedJSON(t, input)).Scan(&resultJSON)
	return json.RawMessage(resultJSON), err
}

// labelledClaim is a claim as the database returns it, with the origin
// fields of migration 008.
type labelledClaim struct {
	ClaimID       string `json:"claim_id"`
	Revision      int    `json:"revision"`
	Status        string `json:"status"`
	Summary       string `json:"summary"`
	Origin        string `json:"origin"`
	Label         string `json:"label"`
	ExtractedFrom *struct {
		SessionID      string  `json:"session_id"`
		EventSequences []int64 `json:"event_seqs"`
	} `json:"extracted_from"`
}

type labelledSearchHit struct {
	Type   string         `json:"type"`
	Claim  *labelledClaim `json:"claim"`
	Source struct {
		Scope string `json:"scope"`
	} `json:"source"`
}

// mustSearchLabelled searches as the given login and keeps the origin fields.
// A limit of 0 leaves the default.
func mustSearchLabelled(t testing.TB, connection rowCounter, client *pgengram.Client, query string, limit int) []labelledSearchHit {
	t.Helper()
	input := map[string]any{"query": query}
	if limit > 0 {
		input["limit"] = limit
	}
	resultJSON, err := rawAPICall(t, connection, client, "search_memory", input)
	if err != nil {
		t.Fatalf("search %q: %v", query, err)
	}
	var output struct {
		Results []labelledSearchHit `json:"results"`
	}
	if err := json.Unmarshal(resultJSON, &output); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	return output.Results
}

func searchHitClaimIDs(hits []labelledSearchHit) []string {
	claimIDs := []string{}
	for _, hit := range hits {
		if hit.Claim != nil {
			claimIDs = append(claimIDs, hit.Claim.ClaimID)
		}
	}
	return claimIDs
}

func mustListProposals(t testing.TB, client *pgengram.Client) []labelledClaim {
	t.Helper()
	list, err := client.ListProposals(testContext(t), pgengram.ListProposalsInput{})
	if err != nil {
		t.Fatalf("list proposals: %v", err)
	}
	proposals := []labelledClaim{}
	for _, proposalJSON := range list.Proposals {
		var proposal labelledClaim
		if err := json.Unmarshal(proposalJSON, &proposal); err != nil {
			t.Fatalf("decode proposal: %v", err)
		}
		proposals = append(proposals, proposal)
	}
	return proposals
}

func proposalClaimIDs(proposals []labelledClaim) []string {
	claimIDs := []string{}
	for _, proposal := range proposals {
		claimIDs = append(claimIDs, proposal.ClaimID)
	}
	return claimIDs
}

func mustExtract(t testing.TB, client *pgengram.Client, sessionID string, items ...pgengram.ExtractionItem) *pgengram.RecordExtractionResult {
	t.Helper()
	result, err := client.RecordExtraction(testContext(t), pgengram.RecordExtractionInput{SessionID: sessionID, Outcome: pgengram.ExtractionDone, Items: items})
	if err != nil {
		t.Fatalf("record extraction: %v", err)
	}
	if result.ClaimsProposed != len(items) || len(result.ClaimIDs) != len(items) || result.AlreadyRecorded {
		t.Fatalf("extraction of %d items: %+v", len(items), result)
	}
	return result
}

// mustReviewExtracted revises an extracted claim from revision 1: to
// supported (accept) or withdrawn (reject).
func mustReviewExtracted(t testing.TB, client *pgengram.Client, claimID, newStatus string) {
	t.Helper()
	input := pgengram.ReviseClaimInput{ClaimID: claimID, RequestID: newRequestID(), ExpectedRevision: 1, Reason: "reviewed by the owner", Status: newStatus}
	if newStatus == "supported" {
		input.Evidence = []pgengram.EvidenceInput{{SourceType: "human_review", ExternalRef: "review of " + claimID, Summary: "read and agreed"}}
	}
	receipt, err := client.ReviseClaim(testContext(t), input)
	if err != nil || receipt.Revision != 2 {
		t.Fatalf("review claim %s to %s: %+v err=%v", claimID, newStatus, receipt, err)
	}
}

// extractedClaimCount counts, with the administrator's rights, the extracted
// claims stored for a project.
func extractedClaimCount(t testing.TB, deployment *testpg.Deployment, projectID string) int {
	t.Helper()
	var claimCount int
	if err := deployment.AdminPool.QueryRow(testContext(t), `SELECT pg_catalog.count(*) FROM engram.claim WHERE project_id = $1::uuid AND origin = 'extracted'`,
		projectID).Scan(&claimCount); err != nil {
		t.Fatalf("count extracted claims: %v", err)
	}
	return claimCount
}

// storedClaimRows counts the claim rows and revision rows of one claim.
func storedClaimRows(t testing.TB, deployment *testpg.Deployment, claimID string) (claimCount, revisionCount int) {
	t.Helper()
	ctx := testContext(t)
	if err := deployment.AdminPool.QueryRow(ctx, `SELECT pg_catalog.count(*) FROM engram.claim WHERE claim_id = $1::uuid`, claimID).Scan(&claimCount); err != nil {
		t.Fatalf("count claim: %v", err)
	}
	if err := deployment.AdminPool.QueryRow(ctx, `SELECT pg_catalog.count(*) FROM engram.claim_revision WHERE claim_id = $1::uuid`, claimID).Scan(&revisionCount); err != nil {
		t.Fatalf("count claim revisions: %v", err)
	}
	return claimCount, revisionCount
}

type storedExtractionState struct {
	State           string
	Attempts        int
	ThroughSequence int64
}

func sessionExtractionState(t testing.TB, deployment *testpg.Deployment, sessionID string) storedExtractionState {
	t.Helper()
	var stored storedExtractionState
	if err := deployment.AdminPool.QueryRow(testContext(t), `SELECT extraction_state, extraction_attempts, extracted_through_seq FROM engram.agent_session WHERE session_id = $1::uuid`,
		sessionID).Scan(&stored.State, &stored.Attempts, &stored.ThroughSequence); err != nil {
		t.Fatalf("read extraction state: %v", err)
	}
	return stored
}

func mustNextUnextracted(t testing.TB, client *pgengram.Client) *pgengram.UnextractedSession {
	t.Helper()
	next, err := client.NextUnextractedSession(testContext(t))
	if err != nil {
		t.Fatalf("next unextracted session: %v", err)
	}
	return next.Session
}

// ageClaims moves the creation time of claims into the past.
func ageClaims(t testing.TB, deployment *testpg.Deployment, days int, claimIDs ...string) {
	t.Helper()
	tag, err := deployment.AdminPool.Exec(testContext(t), `UPDATE engram.claim SET created_at = pg_catalog.now() - pg_catalog.make_interval(days => $1) WHERE claim_id::text = ANY ($2::text[])`,
		days, claimIDs)
	if err != nil || int(tag.RowsAffected()) != len(claimIDs) {
		t.Fatalf("age claims: rows=%d err=%v", tag.RowsAffected(), err)
	}
}

// thresholdFailure records the smallest repeated failure: three turns across
// two sessions. It returns the two pgengram session ids.
func thresholdFailure(t testing.TB, client *pgengram.Client, sessionPrefix, command, errorLine string) (firstSessionID, secondSessionID string) {
	t.Helper()
	first := newSessionScript(sessionPrefix+"-one", stoppedTwoHoursAgo())
	first.prompt("run it")
	first.failed(command, errorLine)
	first.prompt("run it again")
	first.failed(command, errorLine)
	second := newSessionScript(sessionPrefix+"-two", stoppedTwoHoursAgo().Add(10*time.Minute))
	second.prompt("and once more")
	second.failed(command, errorLine)
	return first.record(t, client, "claude-code"), second.record(t, client, "claude-code")
}

// ---------------------------------------------------------------------------
// Patterns: repeated_failure
// ---------------------------------------------------------------------------

func TestRepeatedFailurePatternAppearsExactlyAtThreeTurnsAcrossTwoSessions(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	client, _ := fixture.mustEnrol(t, "threshold")
	command, errorLine := "go test ./compiler/...", "FAIL: TestParser expected 3 got 4"
	thresholdFailure(t, client, "threshold", command, errorLine)

	repeated := patternsOfKind(mustListPatterns(t, client), "repeated_failure")
	if len(repeated) != 1 {
		t.Fatalf("want one repeated failure, got %s", encodedJSON(t, repeated))
	}
	pattern := repeated[0]
	if pattern.Occurrences != 3 || pattern.Sessions != 2 || pattern.Command != command || pattern.ErrorLine != errorLine {
		t.Fatalf("repeated failure at the threshold: %s", encodedJSON(t, pattern))
	}
	if !strings.Contains(pattern.Summary, command) || !strings.Contains(pattern.Summary, errorLine) || pattern.LastSeenAt == "" {
		t.Fatalf("the summary must name the command and the error: %s", encodedJSON(t, pattern))
	}
}

func TestRepeatedFailurePatternIsNotReportedBelowTheThreshold(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	command, errorLine := "make integration", "error: connection refused"

	// Three turns, but all in one session.
	oneSessionClient, _ := fixture.mustEnrol(t, "one-session")
	oneSession := newSessionScript("only", stoppedTwoHoursAgo())
	for turn := 0; turn < 3; turn++ {
		oneSession.prompt("try again")
		oneSession.failed(command, errorLine)
	}
	oneSession.record(t, oneSessionClient, "claude-code")
	if repeated := patternsOfKind(mustListPatterns(t, oneSessionClient), "repeated_failure"); len(repeated) != 0 {
		t.Fatalf("three failing turns in one session are not a pattern across sessions: %s", encodedJSON(t, repeated))
	}

	// Three failures inside a single turn, and nothing else.
	oneTurnClient, _ := fixture.mustEnrol(t, "one-turn")
	oneTurn := newSessionScript("only", stoppedTwoHoursAgo())
	oneTurn.prompt("fix it")
	oneTurn.failed(command, errorLine)
	oneTurn.failed(command, errorLine)
	oneTurn.failed(command, errorLine)
	oneTurn.record(t, oneTurnClient, "claude-code")
	if repeated := patternsOfKind(mustListPatterns(t, oneTurnClient), "repeated_failure"); len(repeated) != 0 {
		t.Fatalf("three failures within one turn are one occurrence: %s", encodedJSON(t, repeated))
	}

	// Two turns across two sessions, with four failure events in all: turns
	// are counted, not events.
	twoTurnsClient, _ := fixture.mustEnrol(t, "two-turns")
	firstSession := newSessionScript("first", stoppedTwoHoursAgo())
	firstSession.prompt("fix it")
	firstSession.failed(command, errorLine)
	firstSession.failed(command, errorLine)
	firstSession.failed(command, errorLine)
	firstSession.record(t, twoTurnsClient, "claude-code")
	secondSession := newSessionScript("second", stoppedTwoHoursAgo())
	secondSession.prompt("fix it")
	secondSession.failed(command, errorLine)
	secondSession.record(t, twoTurnsClient, "claude-code")
	if repeated := patternsOfKind(mustListPatterns(t, twoTurnsClient), "repeated_failure"); len(repeated) != 0 {
		t.Fatalf("two turns across two sessions are below the threshold: %s", encodedJSON(t, repeated))
	}

	// Control: one more failing turn in the second session reaches it.
	secondSession.prompt("still failing")
	secondSession.failed(command, errorLine)
	mustRecordEvents(t, twoTurnsClient, "claude-code", "second", secondSession.events...)
	if repeated := patternsOfKind(mustListPatterns(t, twoTurnsClient), "repeated_failure"); len(repeated) != 1 || repeated[0].Occurrences != 3 || repeated[0].Sessions != 2 {
		t.Fatalf("control: a third failing turn must make it a pattern: %s", encodedJSON(t, repeated))
	}
}

func TestRepeatedFailureCountsEachErrorOfTheSameCommandSeparately(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	client, _ := fixture.mustEnrol(t, "two-errors")
	command, frequentError, rareError := "cargo test", "error[E0308]: mismatched types", "error: linker cc not found"
	thresholdFailure(t, client, "frequent", command, frequentError)
	// The other error of the same command: two turns across two sessions.
	for _, sessionName := range []string{"rare-one", "rare-two"} {
		script := newSessionScript(sessionName, stoppedTwoHoursAgo())
		script.prompt("build")
		script.failed(command, rareError)
		script.record(t, client, "claude-code")
	}
	repeated := patternsOfKind(mustListPatterns(t, client), "repeated_failure")
	if len(repeated) != 1 || repeated[0].ErrorLine != frequentError || repeated[0].Occurrences != 3 || repeated[0].Sessions != 2 {
		t.Fatalf("only the error seen in three turns is a pattern, with its own count: %s", encodedJSON(t, repeated))
	}
	if strings.Contains(encodedJSON(t, repeated), rareError) {
		t.Fatalf("the rarer error must not be reported: %s", encodedJSON(t, repeated))
	}
}

func TestRepeatedFailureIgnoresFailuresOlderThanThirtyDays(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	client, _ := fixture.mustEnrol(t, "aged")
	_, secondSessionID := thresholdFailure(t, client, "aged", "npm test", "Error: expected true to be false")
	if repeated := patternsOfKind(mustListPatterns(t, client), "repeated_failure"); len(repeated) != 1 {
		t.Fatalf("control: before ageing the failure is a pattern: %s", encodedJSON(t, repeated))
	}
	ageSession(t, deployment, secondSessionID, 31)
	if repeated := patternsOfKind(mustListPatterns(t, client), "repeated_failure"); len(repeated) != 0 {
		t.Fatalf("a failure older than 30 days must not count: %s", encodedJSON(t, repeated))
	}
}

func TestRepeatedFailureNeverCountsAnotherProjectsFailures(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	alphaClient, _ := fixture.mustEnrol(t, "alpha")
	betaClient, _ := fixture.mustEnrol(t, "beta")
	// Both commands have the same fingerprints; beta's text carries a canary.
	foreignMarker := canary("betacommand")
	errorLine := "FAIL: shared error"
	sharedFingerprint := eventFingerprint("the same masked command")
	failure := func(script *sessionScript, command string) {
		script.add("tool_failed", command, map[string]any{"tool_name": "Bash", "tool_category": "shell",
			"command_fingerprint": sharedFingerprint, "error_fingerprint": eventFingerprint(errorLine), "detail": map[string]any{"error_line": errorLine}})
	}
	// Beta is at the threshold on its own.
	betaFirst := newSessionScript("beta-one", stoppedTwoHoursAgo())
	betaFirst.prompt("go")
	failure(betaFirst, "run "+foreignMarker)
	betaFirst.prompt("go")
	failure(betaFirst, "run "+foreignMarker)
	betaFirst.record(t, betaClient, "claude-code")
	betaSecond := newSessionScript("beta-two", stoppedTwoHoursAgo())
	betaSecond.prompt("go")
	failure(betaSecond, "run "+foreignMarker)
	betaSecond.record(t, betaClient, "claude-code")
	// Alpha has two turns across two sessions: below the threshold alone.
	for _, sessionName := range []string{"alpha-one", "alpha-two"} {
		script := newSessionScript(sessionName, stoppedTwoHoursAgo())
		script.prompt("go")
		failure(script, "run alpha")
		script.record(t, alphaClient, "claude-code")
	}

	alphaPatterns := mustListPatterns(t, alphaClient)
	if repeated := patternsOfKind(alphaPatterns, "repeated_failure"); len(repeated) != 0 {
		t.Fatalf("alpha's two turns must not be completed by beta's failures: %s", encodedJSON(t, repeated))
	}
	if strings.Contains(encodedJSON(t, alphaPatterns), foreignMarker) {
		t.Fatalf("alpha's patterns hold beta's command: %s", encodedJSON(t, alphaPatterns))
	}
	betaRepeated := patternsOfKind(mustListPatterns(t, betaClient), "repeated_failure")
	if len(betaRepeated) != 1 || betaRepeated[0].Occurrences != 3 || betaRepeated[0].Sessions != 2 || !strings.Contains(betaRepeated[0].Command, foreignMarker) {
		t.Fatalf("control: beta sees its own pattern with its own counts: %s", encodedJSON(t, betaRepeated))
	}
}

// ---------------------------------------------------------------------------
// Patterns: fixed_before
// ---------------------------------------------------------------------------

func TestFixedBeforePatternListsTheFilesEditedBetweenTheLastFailureAndTheSuccess(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	client, _ := fixture.mustEnrol(t, "fixed")
	command, errorLine := "go test ./parser", "FAIL: TestTokens"
	script := newSessionScript("fixing", stoppedTwoHoursAgo())
	script.prompt("make the parser tests pass")
	script.edited("parser/before_the_failure.go")
	script.failed(command, "FAIL: an earlier error")
	script.edited("parser/between_failures.go")
	script.failed(command, errorLine)
	script.edited("parser/tokens.go")
	script.edited("parser/lexer.go")
	script.edited("parser/tokens.go")
	script.editFailed("parser/rejected_edit.go")
	script.passed(command)
	script.edited("parser/after_the_success.go")
	script.record(t, client, "claude-code")

	fixed := patternsOfKind(mustListPatterns(t, client), "fixed_before")
	if len(fixed) != 1 {
		t.Fatalf("want one fixed_before pattern, got %s", encodedJSON(t, fixed))
	}
	wantFiles := []string{"parser/lexer.go", "parser/tokens.go"}
	gotFiles := slices.Sorted(slices.Values(fixed[0].Files))
	if !slices.Equal(gotFiles, wantFiles) {
		t.Fatalf("files must be exactly the successful edits between the last failure and the success: got %v want %v", gotFiles, wantFiles)
	}
	if fixed[0].Command != command || fixed[0].ErrorLine != errorLine || !strings.Contains(fixed[0].Summary, "parser/tokens.go") {
		t.Fatalf("fixed_before must name the command, the last error and the files: %s", encodedJSON(t, fixed[0]))
	}
}

func TestFixedBeforePatternNeedsAnEditInBetweenAndTheSameSession(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	command, errorLine := "pytest tests/unit", "E   AssertionError"

	// The command simply passed on a second run: nothing fixed it.
	flakyClient, _ := fixture.mustEnrol(t, "flaky")
	flaky := newSessionScript("flaky", stoppedTwoHoursAgo())
	flaky.prompt("run the tests")
	flaky.edited("tests/edited_before_the_failure.py")
	flaky.failed(command, errorLine)
	flaky.passed(command)
	flaky.record(t, flakyClient, "claude-code")
	if fixed := patternsOfKind(mustListPatterns(t, flakyClient), "fixed_before"); len(fixed) != 0 {
		t.Fatalf("with no edit between the failure and the success there is no fix to report: %s", encodedJSON(t, fixed))
	}

	// The success came in a different session.
	otherSessionClient, _ := fixture.mustEnrol(t, "other-session")
	failing := newSessionScript("failing", stoppedTwoHoursAgo())
	failing.prompt("run the tests")
	failing.failed(command, errorLine)
	failing.edited("src/changed.py")
	failing.record(t, otherSessionClient, "claude-code")
	passing := newSessionScript("passing", stoppedTwoHoursAgo().Add(20*time.Minute))
	passing.prompt("run the tests")
	passing.edited("src/changed_later.py")
	passing.passed(command)
	passing.record(t, otherSessionClient, "claude-code")
	if fixed := patternsOfKind(mustListPatterns(t, otherSessionClient), "fixed_before"); len(fixed) != 0 {
		t.Fatalf("a success in a different session is not a recorded fix: %s", encodedJSON(t, fixed))
	}
}

func TestFixedBeforePatternSurvivesALaterRerunThatPassedWithoutEdits(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	client, _ := fixture.mustEnrol(t, "fixed-then-flaky")
	command, errorLine := "go test ./cache", "FAIL: TestEviction"
	fixing := newSessionScript("fixing", stoppedTwoHoursAgo())
	fixing.prompt("fix eviction")
	fixing.failed(command, errorLine)
	fixing.edited("cache/eviction.go")
	fixing.passed(command)
	fixing.record(t, client, "claude-code")
	// Later the same command failed once and passed on a rerun, no edits.
	flaky := newSessionScript("flaky", stoppedTwoHoursAgo().Add(30*time.Minute))
	flaky.prompt("run the tests")
	flaky.failed(command, errorLine)
	flaky.passed(command)
	flaky.record(t, client, "claude-code")

	fixed := patternsOfKind(mustListPatterns(t, client), "fixed_before")
	if len(fixed) != 1 || !slices.Equal(fixed[0].Files, []string{"cache/eviction.go"}) {
		t.Fatalf("the recorded fix must still be reported after a rerun that passed without edits: %s", encodedJSON(t, fixed))
	}
}

// ---------------------------------------------------------------------------
// Patterns: unfinished_edits
// ---------------------------------------------------------------------------

func TestUnfinishedEditsPatternListsFilesEditedAfterTheLastPassingCheck(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")

	// An ended session: edits after the last passing check.
	endedClient, _ := fixture.mustEnrol(t, "ended")
	ended := newSessionScript("ended", stoppedTwoHoursAgo())
	ended.prompt("refactor the cache")
	ended.edited("cache/checked.go")
	ended.passed("go test ./...")
	ended.edited("cache/store.go")
	ended.edited("cache/evict.go")
	ended.edited("cache/store.go")
	ended.passed("ls cache")
	ended.ended()
	ended.record(t, endedClient, "claude-code")
	unfinished := patternsOfKind(mustListPatterns(t, endedClient), "unfinished_edits")
	if len(unfinished) != 1 {
		t.Fatalf("want one unfinished_edits pattern, got %s", encodedJSON(t, unfinished))
	}
	if gotFiles := slices.Sorted(slices.Values(unfinished[0].Files)); !slices.Equal(gotFiles, []string{"cache/evict.go", "cache/store.go"}) {
		t.Fatalf("files must be the edits after the last passing check: %v", gotFiles)
	}
	if strings.Contains(unfinished[0].Summary, "FAILED") || !strings.Contains(unfinished[0].Summary, "go test ./...") {
		t.Fatalf("the last check passed before the edits: %q", unfinished[0].Summary)
	}

	// A session idle for more than 30 minutes that never ended counts as stopped.
	idleClient, _ := fixture.mustEnrol(t, "idle")
	idle := newSessionScript("idle", stoppedTwoHoursAgo())
	idle.prompt("tweak the config")
	idle.edited("config/defaults.go")
	idle.record(t, idleClient, "claude-code")
	idleUnfinished := patternsOfKind(mustListPatterns(t, idleClient), "unfinished_edits")
	if len(idleUnfinished) != 1 || !slices.Equal(idleUnfinished[0].Files, []string{"config/defaults.go"}) {
		t.Fatalf("an idle session with unchecked edits: %s", encodedJSON(t, idleUnfinished))
	}
	if !strings.Contains(idleUnfinished[0].Summary, "No test or build command was run") {
		t.Fatalf("with no check at all the summary says so: %q", idleUnfinished[0].Summary)
	}

	// When the last check failed, the summary says so.
	failedClient, _ := fixture.mustEnrol(t, "failed-check")
	failedCheck := newSessionScript("failed-check", stoppedTwoHoursAgo())
	failedCheck.prompt("fix the build")
	failedCheck.passed("make test")
	failedCheck.edited("build/rules.mk")
	failedCheck.failed("make test", "make: *** [test] Error 1")
	failedCheck.ended()
	failedCheck.record(t, failedClient, "claude-code")
	failedUnfinished := patternsOfKind(mustListPatterns(t, failedClient), "unfinished_edits")
	if len(failedUnfinished) != 1 || !slices.Equal(failedUnfinished[0].Files, []string{"build/rules.mk"}) || !strings.Contains(failedUnfinished[0].Summary, "FAILED") {
		t.Fatalf("a failing last check must be reported as FAILED: %s", encodedJSON(t, failedUnfinished))
	}
}

func TestUnfinishedEditsPatternIsNotReportedWhenCheckedOrStillActiveOrNotTheLatestSession(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")

	// A passing check came after the last edit.
	checkedClient, _ := fixture.mustEnrol(t, "checked")
	checked := newSessionScript("checked", stoppedTwoHoursAgo())
	checked.prompt("small change")
	checked.edited("api/handler.go")
	checked.passed("cd api && go test ./...")
	checked.ended()
	checked.record(t, checkedClient, "claude-code")
	if unfinished := patternsOfKind(mustListPatterns(t, checkedClient), "unfinished_edits"); len(unfinished) != 0 {
		t.Fatalf("a passing check after the last edit leaves nothing unfinished: %s", encodedJSON(t, unfinished))
	}

	// A session that is still active is not considered.
	activeClient, _ := fixture.mustEnrol(t, "active")
	active := newSessionScript("active", time.Now().Add(-time.Minute))
	active.prompt("work in progress")
	active.edited("wip/half_done.go")
	active.record(t, activeClient, "claude-code")
	if unfinished := patternsOfKind(mustListPatterns(t, activeClient), "unfinished_edits"); len(unfinished) != 0 {
		t.Fatalf("an active session must not be reported: %s", encodedJSON(t, unfinished))
	}

	// Only the most recent stopped session counts: an older one with
	// unchecked edits is superseded by a newer clean one.
	supersededClient, _ := fixture.mustEnrol(t, "superseded")
	older := newSessionScript("older", time.Now().Add(-5*time.Hour))
	older.prompt("first attempt")
	older.edited("old/unchecked.go")
	older.ended()
	older.record(t, supersededClient, "claude-code")
	if unfinished := patternsOfKind(mustListPatterns(t, supersededClient), "unfinished_edits"); len(unfinished) != 1 {
		t.Fatalf("control: alone, the older session is reported: %s", encodedJSON(t, unfinished))
	}
	newer := newSessionScript("newer", stoppedTwoHoursAgo())
	newer.prompt("second attempt")
	newer.edited("old/unchecked.go")
	newer.passed("go build ./...")
	newer.ended()
	newer.record(t, supersededClient, "claude-code")
	if unfinished := patternsOfKind(mustListPatterns(t, supersededClient), "unfinished_edits"); len(unfinished) != 0 {
		t.Fatalf("a newer stopped session that checked its edits supersedes the older one: %s", encodedJSON(t, unfinished))
	}
}

func TestUnfinishedEditsPatternLeavesOutEventsPastTheWorkspaceRetention(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, _ := fixture.mustEnrol(t, "retention")
	expiredMarker := canary("expiredfile")
	script := newSessionScript("long", stoppedTwoHoursAgo())
	script.prompt("day one")
	script.edited("src/" + expiredMarker + ".go")
	script.prompt("day three")
	script.edited("src/recent.go")
	sessionID := script.record(t, client, "claude-code")
	if unfinished := patternsOfKind(mustListPatterns(t, client), "unfinished_edits"); len(unfinished) != 1 || len(unfinished[0].Files) != 2 {
		t.Fatalf("control: both edits are reported while inside the retention: %s", encodedJSON(t, unfinished))
	}

	if _, err := deployment.Administrator.SetEventRetention(ctx, fixture.WorkspaceID, 1); err != nil {
		t.Fatalf("set retention: %v", err)
	}
	tag, err := deployment.AdminPool.Exec(ctx, `UPDATE engram.session_event SET occurred_at = pg_catalog.now() - interval '3 days' WHERE session_id = $1::uuid AND client_seq <= 2`, sessionID)
	if err != nil || tag.RowsAffected() != 2 {
		t.Fatalf("age the first two events: rows=%d err=%v", tag.RowsAffected(), err)
	}
	patterns := mustListPatterns(t, client)
	if strings.Contains(encodedJSON(t, patterns), expiredMarker) {
		t.Fatalf("an event past the workspace retention must never be returned: %s", encodedJSON(t, patterns))
	}
	if unfinished := patternsOfKind(patterns, "unfinished_edits"); len(unfinished) != 1 || !slices.Equal(unfinished[0].Files, []string{"src/recent.go"}) {
		t.Fatalf("the edit inside the retention is still reported: %s", encodedJSON(t, unfinished))
	}
	briefing, err := client.GetBriefing(ctx, pgengram.GetBriefingInput{})
	if err != nil || strings.Contains(encodedJSON(t, briefing), expiredMarker) {
		t.Fatalf("the briefing must not return it either: %s err=%v", encodedJSON(t, briefing), err)
	}
}

func TestIsCheckCommandRecognisesTestAndBuildRunners(t *testing.T) {
	deployment := standardDeployment(t)
	ctx := testContext(t)
	cases := []struct {
		command string
		isCheck bool
	}{
		{"go test ./...", true},
		{"cd api && go test ./...", true},
		{"FOO=1 make test", true},
		{"npm test", true},
		{"npm run build", true},
		{"pnpm test", true},
		{"uv run pytest -k x", true},
		{"python -m pytest", true},
		{"pytest", true},
		{"cargo test", true},
		{"./gradlew build", true},
		{"make", true},
		{"ls", false},
		{"git status", false},
		{"cat go.test", false},
		{"echo make", false},
		{"grep pytest file", false},
	}
	for _, testCase := range cases {
		var recognised bool
		if err := deployment.AdminPool.QueryRow(ctx, `SELECT engram._is_check_command($1)`, testCase.command).Scan(&recognised); err != nil {
			t.Fatalf("%q: %v", testCase.command, err)
		}
		if recognised != testCase.isCheck {
			t.Errorf("_is_check_command(%q) = %v, want %v", testCase.command, recognised, testCase.isCheck)
		}
	}
}

// ---------------------------------------------------------------------------
// Patterns: interrupted_work, and the briefing
// ---------------------------------------------------------------------------

func TestInterruptedWorkPatternListsOnlyIdleSessionsThatNeverEnded(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	client, _ := fixture.mustEnrol(t, "interrupted")
	interruptedPrompt, earlierPrompt := "finish "+canary("interruptedprompt"), "start "+canary("earlierprompt")
	endedPrompt, recentPrompt, singlePrompt := "done "+canary("endedprompt"), "busy "+canary("recentprompt"), "lonely "+canary("singleprompt")

	interrupted := newSessionScript("interrupted", stoppedTwoHoursAgo())
	interrupted.prompt(earlierPrompt)
	interrupted.passed("ls")
	interrupted.prompt(interruptedPrompt)
	interrupted.passed("git status")
	interrupted.record(t, client, "claude-code")

	ended := newSessionScript("ended", stoppedTwoHoursAgo())
	ended.prompt(endedPrompt)
	ended.passed("ls")
	ended.ended()
	ended.record(t, client, "claude-code")

	recent := newSessionScript("recent", time.Now().Add(-5*time.Minute))
	recent.prompt(recentPrompt)
	recent.passed("ls")
	recent.record(t, client, "claude-code")

	single := newSessionScript("single", stoppedTwoHoursAgo())
	single.prompt(singlePrompt)
	single.record(t, client, "claude-code")

	interruptedWork := patternsOfKind(mustListPatterns(t, client), "interrupted_work")
	if len(interruptedWork) != 1 {
		t.Fatalf("want exactly the idle, never ended session: %s", encodedJSON(t, interruptedWork))
	}
	if !strings.Contains(interruptedWork[0].Summary, interruptedPrompt) || strings.Contains(interruptedWork[0].Summary, earlierPrompt) {
		t.Fatalf("interrupted work must carry the session's last prompt: %q", interruptedWork[0].Summary)
	}
	encoded := encodedJSON(t, interruptedWork)
	for label, marker := range map[string]string{"an ended session": endedPrompt, "a session idle for 5 minutes": recentPrompt, "a single-event session": singlePrompt} {
		if strings.Contains(encoded, marker) {
			t.Fatalf("%s must not be reported as interrupted: %s", label, encoded)
		}
	}
}

func TestBriefingCarriesAtMostThreePatternsNoInterruptedWorkAndThreeLabelledExtractions(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	ctx := testContext(t)
	client, _ := fixture.mustEnrol(t, "briefed")
	// Four different commands, each failing in three turns across two
	// sessions that never ended.
	commands := []string{"go test ./a", "go test ./b", "go test ./c", "go test ./d"}
	first := newSessionScript("first", time.Now().Add(-3*time.Hour))
	for turn := 0; turn < 2; turn++ {
		first.prompt("run everything")
		for _, command := range commands {
			first.failed(command, "FAIL in "+command)
		}
	}
	firstSessionID := first.record(t, client, "claude-code")
	second := newSessionScript("second", stoppedTwoHoursAgo())
	second.prompt("run everything")
	for _, command := range commands {
		second.failed(command, "FAIL in "+command)
	}
	second.record(t, client, "claude-code")

	patterns := mustListPatterns(t, client)
	if repeated, interruptedWork := patternsOfKind(patterns, "repeated_failure"), patternsOfKind(patterns, "interrupted_work"); len(repeated) != 4 || len(interruptedWork) != 2 {
		t.Fatalf("control: list_patterns has four repeated failures and two interrupted sessions: %s", encodedJSON(t, patterns))
	}

	items := []pgengram.ExtractionItem{}
	for itemNumber := 1; itemNumber <= 4; itemNumber++ {
		items = append(items, pgengram.ExtractionItem{Kind: "fact", Statement: fmt.Sprintf("extracted statement number %d", itemNumber), EventSequences: []int64{1}})
	}
	extraction := mustExtract(t, client, firstSessionID, items...)

	briefing, err := client.GetBriefing(ctx, pgengram.GetBriefingInput{})
	if err != nil {
		t.Fatalf("briefing: %v", err)
	}
	if len(briefing.Patterns) != 3 {
		t.Fatalf("the briefing carries at most three patterns, got %d: %s", len(briefing.Patterns), encodedJSON(t, briefing.Patterns))
	}
	for _, pattern := range briefing.Patterns {
		if pattern.PatternKind != "repeated_failure" {
			t.Fatalf("interrupted work is reported as last_session, never as a briefing pattern: %s", encodedJSON(t, briefing.Patterns))
		}
	}
	if briefing.LastSession == nil || !briefing.LastSession.Interrupted {
		t.Fatalf("control: the interrupted session is covered by last_session: %s", encodedJSON(t, briefing.LastSession))
	}
	if len(briefing.Extracted) != 3 {
		t.Fatalf("the briefing carries at most three unreviewed extractions, got %s", encodedJSON(t, briefing.Extracted))
	}
	for _, record := range briefing.Extracted {
		if record.Label == "" || record.ClaimKind != "fact" || !strings.HasPrefix(record.Statement, "extracted statement number") || !slices.Contains(extraction.ClaimIDs, record.ClaimID) {
			t.Fatalf("each extracted record is labelled and is one of the stored claims: %s", encodedJSON(t, briefing.Extracted))
		}
	}

	// Reviewed extractions leave the briefing.
	mustReviewExtracted(t, client, extraction.ClaimIDs[0], "supported")
	mustReviewExtracted(t, client, extraction.ClaimIDs[1], "withdrawn")
	afterReview, err := client.GetBriefing(ctx, pgengram.GetBriefingInput{})
	if err != nil || len(afterReview.Extracted) != 2 {
		t.Fatalf("after two reviews two unreviewed extractions remain: %s err=%v", encodedJSON(t, afterReview.Extracted), err)
	}
	for _, record := range afterReview.Extracted {
		if record.ClaimID == extraction.ClaimIDs[0] || record.ClaimID == extraction.ClaimIDs[1] {
			t.Fatalf("a reviewed extraction is still briefed as unreviewed: %s", encodedJSON(t, afterReview.Extracted))
		}
	}
}

// ---------------------------------------------------------------------------
// Extraction: next_unextracted_session
// ---------------------------------------------------------------------------

// secondAgentInProject issues another agent login on the fixture's device and
// enrols it in the same checkout.
func secondAgentInProject(t testing.TB, fixture *agentFixture, label, agentKind string, capabilities ...string) *pgengram.Client {
	t.Helper()
	login := fixture.Deployment.MustAgentLogin(t, fixture.WorkspaceID, fixture.DeviceID, agentKind, capabilities...)
	agent, err := pgengram.NewAgentClient(login.Pool, fixture.Deployment.DeploymentID)
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := agent.EnrolProject(testContext(t), pgengram.EnrolProjectInput{ProjectKey: checkoutKey(label), ProjectTitle: label})
	if err != nil {
		t.Fatalf("enrol second agent: %v", err)
	}
	client, err := agent.ForProject(enrolled.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestNextUnextractedSessionReturnsTheCallersOldestStoppedSessionOfSixOrMoreEvents(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	claudeClient, projectID := fixture.mustEnrol(t, "alpha")
	codexClient := secondAgentInProject(t, fixture, "alpha", "codex")
	if codexClient.Binding().ProjectID != projectID {
		t.Fatal("the second login must join the same project")
	}

	if session := mustNextUnextracted(t, claudeClient); session != nil {
		t.Fatalf("with nothing recorded there is no session to read: %+v", session)
	}

	// The oldest session of the project belongs to the other login.
	codexSessionID := mustRecordStoppedSession(t, codexClient, "codex", "codex-oldest", time.Now().Add(-6*time.Hour), 6)
	// Too short, though stopped.
	mustRecordStoppedSession(t, claudeClient, "claude-code", "short", time.Now().Add(-5*time.Hour), 5)
	// Long enough but still active.
	active := newSessionScript("active", time.Now().Add(-time.Minute))
	for active.lastSequence < 8 {
		active.prompt("working")
	}
	active.record(t, claudeClient, "claude-code")
	if session := mustNextUnextracted(t, claudeClient); session != nil {
		t.Fatalf("a short session, an active session and another login's session must not be offered: %+v", session)
	}

	// Two that qualify: the older one ended, the newer one is only idle.
	olderSessionID := mustRecordStoppedSession(t, claudeClient, "claude-code", "older", time.Now().Add(-4*time.Hour), 6)
	idle := newSessionScript("idle", time.Now().Add(-3*time.Hour))
	for idle.lastSequence < 7 {
		idle.prompt("then stopped")
	}
	idleSessionID := idle.record(t, claudeClient, "claude-code")

	next := mustNextUnextracted(t, claudeClient)
	if next == nil || next.SessionID != olderSessionID {
		t.Fatalf("want the caller's oldest qualifying session %s, got %+v", olderSessionID, next)
	}
	if next.AgentSessionID != "older" || next.EventCount != 6 || next.LastClientSequence != 6 || next.ExtractedThroughSequence != 0 || next.ExtractionState != "pending" || !next.Ended {
		t.Fatalf("session header: %+v", next)
	}
	// The other login is offered its own session, not the caller's.
	if codexNext := mustNextUnextracted(t, codexClient); codexNext == nil || codexNext.SessionID != codexSessionID {
		t.Fatalf("the other login must be offered only its own session: %+v", codexNext)
	}

	// Once the older one is read, the idle one is next; then nothing.
	mustExtract(t, claudeClient, olderSessionID)
	if afterFirst := mustNextUnextracted(t, claudeClient); afterFirst == nil || afterFirst.SessionID != idleSessionID || afterFirst.Ended || afterFirst.EventCount != 7 {
		t.Fatalf("the idle session is next: %+v", afterFirst)
	}
	mustExtract(t, claudeClient, idleSessionID)
	if afterBoth := mustNextUnextracted(t, claudeClient); afterBoth != nil {
		t.Fatalf("the caller has nothing left; the other login's session must never be offered: %+v", afterBoth)
	}
	if state := sessionExtractionState(t, deployment, codexSessionID); state.State != "pending" || state.Attempts != 0 {
		t.Fatalf("the other login's session must be untouched: %+v", state)
	}
}

func TestExtractionNeedsWriteCapability(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	writerClient, projectID := fixture.mustEnrol(t, "alpha")
	sessionID := mustRecordStoppedSession(t, writerClient, "claude-code", "written", stoppedTwoHoursAgo(), 6)
	readOnlyClient := secondAgentInProject(t, fixture, "alpha", "reader", "read")

	if _, err := readOnlyClient.NextUnextractedSession(ctx); !errors.Is(err, pgengram.ErrForbidden) {
		t.Fatalf("a read-only login must be forbidden to ask for a session to extract, got %v", err)
	}
	_, err := readOnlyClient.RecordExtraction(ctx, pgengram.RecordExtractionInput{SessionID: sessionID, Outcome: pgengram.ExtractionDone,
		Items: []pgengram.ExtractionItem{{Kind: "fact", Statement: "must not be stored"}}})
	if !errors.Is(err, pgengram.ErrForbidden) {
		t.Fatalf("a read-only login must be forbidden to record an extraction, got %v", err)
	}
	if claimCount := extractedClaimCount(t, deployment, projectID); claimCount != 0 {
		t.Fatalf("the refused extraction stored %d claims", claimCount)
	}
	// It can still read what was proposed and the patterns.
	if _, err := readOnlyClient.ListProposals(ctx, pgengram.ListProposalsInput{}); err != nil {
		t.Fatalf("a read-only login must list proposals: %v", err)
	}
	if _, err := readOnlyClient.ListPatterns(ctx, pgengram.ListPatternsInput{}); err != nil {
		t.Fatalf("a read-only login must list patterns: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Extraction: record_extraction
// ---------------------------------------------------------------------------

func TestRecordExtractionStoresEachItemAsAProposedExtractedClaimExactlyOnce(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, projectID := fixture.mustEnrol(t, "alpha")
	sessionID := mustRecordStoppedSession(t, client, "claude-code", "read-me", stoppedTwoHoursAgo(), 6)
	input := pgengram.RecordExtractionInput{SessionID: sessionID, Outcome: pgengram.ExtractionDone, Items: []pgengram.ExtractionItem{
		{Kind: "decision", Statement: "Use table-driven tests for the parser", Reason: "the user asked for it twice", EventSequences: []int64{2, 3}},
		{Kind: "preference", Statement: "Never run the linter with --fix"},
	}}
	first, err := client.RecordExtraction(ctx, input)
	if err != nil {
		t.Fatalf("record extraction: %v", err)
	}
	if first.SessionID != sessionID || first.ExtractionState != "done" || first.ClaimsProposed != 2 || len(first.ClaimIDs) != 2 || first.AlreadyRecorded {
		t.Fatalf("first extraction: %+v", first)
	}
	if state := sessionExtractionState(t, deployment, sessionID); state.State != "done" || state.ThroughSequence != 6 {
		t.Fatalf("the session must be done through its last event: %+v", state)
	}

	type storedClaim struct {
		kind, origin, status, summary, reason, sourceSessionID string
		currentRevision                                        int
		isShareable                                            bool
		sequences                                              []int64
	}
	readStored := func(claimID string) storedClaim {
		t.Helper()
		var stored storedClaim
		var reason *string
		if err := deployment.AdminPool.QueryRow(ctx, `
			SELECT c.claim_kind, c.origin, c.current_revision, c.is_shareable, c.extracted_from_session_id::text, c.extracted_from_seqs,
			       cr.claim_status, cr.summary, cr.reason
			  FROM engram.claim c JOIN engram.claim_revision cr ON cr.claim_id = c.claim_id AND cr.revision = 1
			 WHERE c.claim_id = $1::uuid AND c.project_id = $2::uuid`, claimID, projectID).Scan(
			&stored.kind, &stored.origin, &stored.currentRevision, &stored.isShareable, &stored.sourceSessionID, &stored.sequences,
			&stored.status, &stored.summary, &reason); err != nil {
			t.Fatalf("read stored claim %s: %v", claimID, err)
		}
		if reason != nil {
			stored.reason = *reason
		}
		return stored
	}
	decision, preference := readStored(first.ClaimIDs[0]), readStored(first.ClaimIDs[1])
	if decision.kind != "decision" || decision.origin != "extracted" || decision.status != "proposed" || decision.currentRevision != 1 ||
		decision.isShareable || decision.sourceSessionID != sessionID || !slices.Equal(decision.sequences, []int64{2, 3}) ||
		decision.summary != "Use table-driven tests for the parser" || decision.reason != "the user asked for it twice" {
		t.Fatalf("stored decision: %+v", decision)
	}
	if preference.kind != "preference" || preference.origin != "extracted" || preference.status != "proposed" || preference.sourceSessionID != sessionID ||
		len(preference.sequences) != 0 || preference.summary != "Never run the linter with --fix" {
		t.Fatalf("stored preference: %+v", preference)
	}

	// The same call again stores nothing more.
	second, err := client.RecordExtraction(ctx, input)
	if err != nil {
		t.Fatalf("repeated extraction: %v", err)
	}
	if !second.AlreadyRecorded || second.ClaimsProposed != 0 || len(second.ClaimIDs) != 0 || second.ExtractionState != "done" {
		t.Fatalf("a repeated extraction must report already_recorded and store nothing: %+v", second)
	}
	if claimCount := extractedClaimCount(t, deployment, projectID); claimCount != 2 {
		t.Fatalf("after the repeated call %d extracted claims are stored, want 2", claimCount)
	}
}

func TestRecordExtractionRejectsInvalidInputAndStoresNothing(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, projectID := fixture.mustEnrol(t, "alpha")
	sessionID := mustRecordStoppedSession(t, client, "claude-code", "validated", stoppedTwoHoursAgo(), 6)

	goodItem := pgengram.ExtractionItem{Kind: "fact", Statement: "a good item that must not be stored", EventSequences: []int64{1}}
	done := func(items ...pgengram.ExtractionItem) *pgengram.RecordExtractionInput {
		return &pgengram.RecordExtractionInput{SessionID: sessionID, Outcome: pgengram.ExtractionDone, Items: items}
	}
	// A bad item travels after a good one: the good one must not be stored.
	withBadItem := func(bad pgengram.ExtractionItem) *pgengram.RecordExtractionInput { return done(goodItem, bad) }
	rawWithItem := func(item map[string]any) map[string]any {
		return map[string]any{"session_id": sessionID, "outcome": "done", "items": []any{
			map[string]any{"kind": "fact", "statement": "a good item that must not be stored"}, item}}
	}
	thirteenItems := []pgengram.ExtractionItem{}
	for itemNumber := 1; itemNumber <= 13; itemNumber++ {
		thirteenItems = append(thirteenItems, pgengram.ExtractionItem{Kind: "fact", Statement: fmt.Sprintf("item %d", itemNumber)})
	}
	fiftyOneSequences := make([]int64, 51)
	for index := range fiftyOneSequences {
		fiftyOneSequences[index] = int64(index%6) + 1
	}

	cases := []struct {
		name  string
		typed *pgengram.RecordExtractionInput
		raw   map[string]any
	}{
		{name: "13 items", typed: done(thirteenItems...)},
		{name: "kind procedure", typed: withBadItem(pgengram.ExtractionItem{Kind: "procedure", Statement: "how to release"})},
		{name: "unknown kind", typed: withBadItem(pgengram.ExtractionItem{Kind: "rumour", Statement: "something"})},
		{name: "empty statement", typed: withBadItem(pgengram.ExtractionItem{Kind: "fact", Statement: ""})},
		{name: "601-character statement", typed: withBadItem(pgengram.ExtractionItem{Kind: "fact", Statement: strings.Repeat("s", 601)})},
		{name: "601-character reason", typed: withBadItem(pgengram.ExtractionItem{Kind: "fact", Statement: "fine", Reason: strings.Repeat("r", 601)})},
		{name: "event_seqs naming a seq not in the session", typed: withBadItem(pgengram.ExtractionItem{Kind: "fact", Statement: "fine", EventSequences: []int64{1, 7}})},
		{name: "51 event_seqs", typed: withBadItem(pgengram.ExtractionItem{Kind: "fact", Statement: "fine", EventSequences: fiftyOneSequences})},
		{name: "outcome maybe", typed: &pgengram.RecordExtractionInput{SessionID: sessionID, Outcome: "maybe"}},
		{name: "items with outcome failed", typed: &pgengram.RecordExtractionInput{SessionID: sessionID, Outcome: pgengram.ExtractionFailed, Items: []pgengram.ExtractionItem{goodItem}}},
		{name: "items with outcome skipped", typed: &pgengram.RecordExtractionInput{SessionID: sessionID, Outcome: pgengram.ExtractionSkipped, Items: []pgengram.ExtractionItem{goodItem}}},
		{name: "malformed session_id", typed: &pgengram.RecordExtractionInput{SessionID: "not-a-uuid", Outcome: pgengram.ExtractionDone, Items: []pgengram.ExtractionItem{goodItem}}},
		{name: "event_seqs not an array", raw: rawWithItem(map[string]any{"kind": "fact", "statement": "fine", "event_seqs": "1,2"})},
		{name: "event_seqs an object", raw: rawWithItem(map[string]any{"kind": "fact", "statement": "fine", "event_seqs": map[string]any{"first": 1}})},
		{name: "non-numeric event_seqs", raw: rawWithItem(map[string]any{"kind": "fact", "statement": "fine", "event_seqs": []any{1, "two"}})},
		{name: "fractional event_seqs", raw: rawWithItem(map[string]any{"kind": "fact", "statement": "fine", "event_seqs": []any{1.5}})},
		{name: "unknown top-level field", raw: map[string]any{"session_id": sessionID, "outcome": "done", "surprise": true}},
		{name: "unknown item field", raw: rawWithItem(map[string]any{"kind": "fact", "statement": "fine", "confidence": 0.9})},
		{name: "missing statement", raw: rawWithItem(map[string]any{"kind": "fact"})},
		{name: "null statement", raw: rawWithItem(map[string]any{"kind": "fact", "statement": nil})},
		{name: "missing outcome", raw: map[string]any{"session_id": sessionID}},
		{name: "missing session_id", raw: map[string]any{"outcome": "done"}},
		{name: "items not an array with outcome done", raw: map[string]any{"session_id": sessionID, "outcome": "done", "items": "everything"}},
		{name: "items not an array with outcome failed", raw: map[string]any{"session_id": sessionID, "outcome": "failed", "items": "everything"}},
		{name: "an item that is not an object", raw: map[string]any{"session_id": sessionID, "outcome": "done", "items": []any{"a statement"}}},
		{name: "non-numeric through_seq", raw: map[string]any{"session_id": sessionID, "outcome": "done", "through_seq": "all"}},
	}
	for _, testCase := range cases {
		if testCase.typed != nil {
			_, err := client.RecordExtraction(ctx, *testCase.typed)
			var validationError *pgengram.ValidationError
			if !errors.As(err, &validationError) {
				t.Errorf("%s: want a validation error, got %v", testCase.name, err)
			}
		} else {
			if _, err := rawAPICall(t, fixture.Login.Pool, client, "record_extraction", testCase.raw); !isSQLState(err, "PE006") {
				t.Errorf("%s: want SQLSTATE PE006, got %v", testCase.name, err)
			}
		}
		if claimCount := extractedClaimCount(t, deployment, projectID); claimCount != 0 {
			t.Fatalf("%s: the rejected extraction stored %d claims", testCase.name, claimCount)
		}
		if state := sessionExtractionState(t, deployment, sessionID); state.State != "pending" || state.Attempts != 0 || state.ThroughSequence != 0 {
			t.Fatalf("%s: the rejected extraction changed the session: %+v", testCase.name, state)
		}
	}

	// Control: the limits themselves are accepted, and the session is offered until then.
	if next := mustNextUnextracted(t, client); next == nil || next.SessionID != sessionID {
		t.Fatalf("control: after every rejection the session is still to be read: %+v", next)
	}
	fiftySequences := fiftyOneSequences[:50]
	atTheLimits := []pgengram.ExtractionItem{{Kind: "hypothesis", Statement: strings.Repeat("s", 600), Reason: strings.Repeat("r", 600), EventSequences: fiftySequences}}
	for len(atTheLimits) < 12 {
		atTheLimits = append(atTheLimits, pgengram.ExtractionItem{Kind: "fact", Statement: fmt.Sprintf("item %d", len(atTheLimits))})
	}
	mustExtract(t, client, sessionID, atTheLimits...)
	if claimCount := extractedClaimCount(t, deployment, projectID); claimCount != 12 {
		t.Fatalf("control: 12 items at the limits must be stored, found %d", claimCount)
	}
}

func TestRecordExtractionOnAnotherLoginsSessionIsUnavailable(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	claudeClient, projectID := fixture.mustEnrol(t, "alpha")
	codexClient := secondAgentInProject(t, fixture, "alpha", "codex")
	codexSessionID := mustRecordStoppedSession(t, codexClient, "codex", "codex-session", stoppedTwoHoursAgo(), 6)

	for _, outcome := range []string{pgengram.ExtractionDone, pgengram.ExtractionFailed, pgengram.ExtractionSkipped} {
		input := pgengram.RecordExtractionInput{SessionID: codexSessionID, Outcome: outcome}
		if outcome == pgengram.ExtractionDone {
			input.Items = []pgengram.ExtractionItem{{Kind: "fact", Statement: "planted by another login"}}
		}
		if _, err := claudeClient.RecordExtraction(ctx, input); !errors.Is(err, pgengram.ErrUnavailable) {
			t.Fatalf("outcome %s on another login's session must be unavailable, got %v", outcome, err)
		}
	}
	if _, err := claudeClient.RecordExtraction(ctx, pgengram.RecordExtractionInput{SessionID: testpg.RandomUUID(), Outcome: pgengram.ExtractionDone}); !errors.Is(err, pgengram.ErrUnavailable) {
		t.Fatalf("an unknown session must look the same as another login's, got %v", err)
	}
	if claimCount := extractedClaimCount(t, deployment, projectID); claimCount != 0 {
		t.Fatalf("%d claims were planted in another login's session", claimCount)
	}
	if state := sessionExtractionState(t, deployment, codexSessionID); state.State != "pending" || state.Attempts != 0 {
		t.Fatalf("another login's session was changed: %+v", state)
	}
	// Control: its own login may record it.
	mustExtract(t, codexClient, codexSessionID, pgengram.ExtractionItem{Kind: "fact", Statement: "from its own login"})
}

func TestRecordExtractionFailedTwiceGivesUpAndSkippedIsFinal(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, _ := fixture.mustEnrol(t, "alpha")
	sessionID := mustRecordStoppedSession(t, client, "claude-code", "unlucky", stoppedTwoHoursAgo(), 6)
	failed := pgengram.RecordExtractionInput{SessionID: sessionID, Outcome: pgengram.ExtractionFailed}

	firstFailure, err := client.RecordExtraction(ctx, failed)
	if err != nil || firstFailure.ExtractionState != "pending" || firstFailure.AlreadyRecorded {
		t.Fatalf("first failure: %+v err=%v", firstFailure, err)
	}
	if state := sessionExtractionState(t, deployment, sessionID); state.State != "pending" || state.Attempts != 1 || state.ThroughSequence != 0 {
		t.Fatalf("after one failure the session stays pending with one attempt: %+v", state)
	}
	if next := mustNextUnextracted(t, client); next == nil || next.SessionID != sessionID {
		t.Fatalf("after one failure the session is offered again: %+v", next)
	}

	secondFailure, err := client.RecordExtraction(ctx, failed)
	if err != nil || secondFailure.ExtractionState != "failed" {
		t.Fatalf("second failure: %+v err=%v", secondFailure, err)
	}
	if state := sessionExtractionState(t, deployment, sessionID); state.State != "failed" || state.Attempts != 2 {
		t.Fatalf("after two failures the session is failed: %+v", state)
	}
	if next := mustNextUnextracted(t, client); next != nil {
		t.Fatalf("a failed session is not offered again: %+v", next)
	}
	afterGivingUp, err := client.RecordExtraction(ctx, pgengram.RecordExtractionInput{SessionID: sessionID, Outcome: pgengram.ExtractionDone,
		Items: []pgengram.ExtractionItem{{Kind: "fact", Statement: "too late"}}})
	if err != nil || !afterGivingUp.AlreadyRecorded || afterGivingUp.ClaimsProposed != 0 || afterGivingUp.ExtractionState != "failed" {
		t.Fatalf("a settled session stores nothing more: %+v err=%v", afterGivingUp, err)
	}

	skippedSessionID := mustRecordStoppedSession(t, client, "claude-code", "boring", stoppedTwoHoursAgo(), 6)
	if next := mustNextUnextracted(t, client); next == nil || next.SessionID != skippedSessionID {
		t.Fatalf("control: the second session is offered: %+v", next)
	}
	skipped, err := client.RecordExtraction(ctx, pgengram.RecordExtractionInput{SessionID: skippedSessionID, Outcome: pgengram.ExtractionSkipped})
	if err != nil || skipped.ExtractionState != "skipped" || skipped.ClaimsProposed != 0 {
		t.Fatalf("skipped: %+v err=%v", skipped, err)
	}
	if state := sessionExtractionState(t, deployment, skippedSessionID); state.State != "skipped" {
		t.Fatalf("a skipped session is skipped: %+v", state)
	}
	if next := mustNextUnextracted(t, client); next != nil {
		t.Fatalf("a skipped session is not offered again: %+v", next)
	}
}

func TestAReadingThatStoppedShortLeavesTheRestOfTheSessionToBeRead(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, _ := fixture.mustEnrol(t, "alpha")
	sessionID := mustRecordStoppedSession(t, client, "claude-code", "long", time.Now().Add(-4*time.Hour), 8)
	offered := mustNextUnextracted(t, client)
	if offered == nil || offered.SessionID != sessionID {
		t.Fatalf("the session should be offered: %+v", offered)
	}
	lastSequence := offered.LastClientSequence
	partial, err := client.RecordExtraction(ctx, pgengram.RecordExtractionInput{SessionID: sessionID, Outcome: pgengram.ExtractionDone, ThroughSequence: 3})
	if err != nil || partial.ExtractionState != "pending" {
		t.Fatalf("a reading that stopped at event 3 of %d must leave the session pending: %+v err=%v", lastSequence, partial, err)
	}
	next := mustNextUnextracted(t, client)
	if next == nil || next.SessionID != sessionID || next.ExtractedThroughSequence != 3 {
		t.Fatalf("the rest of the session must be offered: %+v", next)
	}
	// A reading that does not move forward settles the session, so it cannot loop.
	stuck, err := client.RecordExtraction(ctx, pgengram.RecordExtractionInput{SessionID: sessionID, Outcome: pgengram.ExtractionDone, ThroughSequence: 3})
	if err != nil || stuck.ExtractionState != "done" {
		t.Fatalf("a reading that made no progress must settle the session: %+v err=%v", stuck, err)
	}
	if next := mustNextUnextracted(t, client); next != nil {
		t.Fatalf("a settled session is not offered again: %+v", next)
	}
}

func TestEventsAfterAnExtractionPutTheSessionBackInTheQueueEveryTime(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, _ := fixture.mustEnrol(t, "alpha")
	startedAt := time.Now().Add(-4 * time.Hour)
	sessionID := mustRecordStoppedSession(t, client, "claude-code", "resumed", startedAt, 6)
	// resume appends a prompt and a session_ended event after lastSequence.
	resume := func(lastSequence int64) {
		t.Helper()
		mustRecordEvents(t, client, "claude-code", "resumed",
			sessionEventAt(startedAt.Add(time.Duration(lastSequence+1)*time.Minute), lastSequence+1, "prompt", "one more thing", nil),
			sessionEventAt(startedAt.Add(time.Duration(lastSequence+2)*time.Minute), lastSequence+2, "session_ended", "", nil))
	}

	mustExtract(t, client, sessionID, pgengram.ExtractionItem{Kind: "fact", Statement: "from the first reading"})
	if next := mustNextUnextracted(t, client); next != nil {
		t.Fatalf("a read session is not offered again: %+v", next)
	}

	// While it is running again it is pending but not offered.
	mustRecordEvents(t, client, "claude-code", "resumed", sessionEventAt(time.Now().Add(-time.Minute), 7, "prompt", "resumed", nil))
	if state := sessionExtractionState(t, deployment, sessionID); state.State != "pending" || state.ThroughSequence != 6 {
		t.Fatalf("new events after done put the session back to pending: %+v", state)
	}
	if next := mustNextUnextracted(t, client); next != nil {
		t.Fatalf("a resumed session that is still active is not offered: %+v", next)
	}
	mustRecordEvents(t, client, "claude-code", "resumed", sessionEventAt(time.Now().Add(-30*time.Second), 8, "session_ended", "", nil))
	next := mustNextUnextracted(t, client)
	if next == nil || next.SessionID != sessionID || next.ExtractedThroughSequence != 6 || next.LastClientSequence != 8 || next.ExtractionState != "pending" {
		t.Fatalf("once stopped again it is offered with what was already read: %+v", next)
	}

	// Read a second time, resumed again: it must come back again.
	mustExtract(t, client, sessionID, pgengram.ExtractionItem{Kind: "fact", Statement: "from the second reading", EventSequences: []int64{7}})
	resume(8)
	next = mustNextUnextracted(t, client)
	if next == nil || next.SessionID != sessionID || next.ExtractedThroughSequence != 8 || next.LastClientSequence != 10 {
		t.Fatalf("a session resumed after its second reading must be offered a third time: %+v (stored %+v)", next, sessionExtractionState(t, deployment, sessionID))
	}

	// One failed attempt after earlier successes is still only one failure.
	afterFailure, err := client.RecordExtraction(ctx, pgengram.RecordExtractionInput{SessionID: sessionID, Outcome: pgengram.ExtractionFailed})
	if err != nil || afterFailure.ExtractionState != "pending" {
		t.Fatalf("one failure after successful readings must leave the session pending: %+v err=%v", afterFailure, err)
	}
	if next := mustNextUnextracted(t, client); next == nil || next.SessionID != sessionID || next.ExtractedThroughSequence != 8 {
		t.Fatalf("after one failure it is still offered: %+v", next)
	}
	if secondFailure, err := client.RecordExtraction(ctx, pgengram.RecordExtractionInput{SessionID: sessionID, Outcome: pgengram.ExtractionFailed}); err != nil || secondFailure.ExtractionState != "failed" {
		t.Fatalf("two failures in a row give up: %+v err=%v", secondFailure, err)
	}
}

// ---------------------------------------------------------------------------
// Extraction: labelling, ranking, proposals
// ---------------------------------------------------------------------------

func TestExtractedUnreviewedClaimsAreLabelledAndRankAfterRecordedOnes(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, _ := fixture.mustEnrol(t, "alpha")
	otherClient, _ := fixture.mustEnrol(t, "beta")
	word, secondWord, thirdWord := strings.ToLower(canary("rankword")), strings.ToLower(canary("secondword")), strings.ToLower(canary("thirdword"))
	queryWords := word + " " + secondWord + " " + thirdWord

	// The recorded claim matches the query worse than the extractions: it is
	// older and holds two of the three words, they hold all three.
	recorded, err := client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(), Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"},
		Predicate: "observed", Kind: "fact",
		Summary: "The integration suite needs the local message broker and a seeded database before " + word + " and " + secondWord + " can be exercised at all"})
	if err != nil {
		t.Fatalf("record claim: %v", err)
	}
	sessionID := mustRecordStoppedSession(t, client, "claude-code", "source", stoppedTwoHoursAgo(), 6)
	extraction := mustExtract(t, client, sessionID,
		pgengram.ExtractionItem{Kind: "fact", Statement: queryWords, EventSequences: []int64{3, 2}},
		pgengram.ExtractionItem{Kind: "fact", Statement: "to be rejected " + queryWords})
	extractedClaimID, rejectedClaimID := extraction.ClaimIDs[0], extraction.ClaimIDs[1]

	hits := mustSearchLabelled(t, fixture.Login.Pool, client, queryWords, 0)
	claimIDs := searchHitClaimIDs(hits)
	if len(claimIDs) != 3 || claimIDs[0] != recorded.ClaimID || !slices.Contains(claimIDs[1:], extractedClaimID) || !slices.Contains(claimIDs[1:], rejectedClaimID) {
		t.Fatalf("the recorded claim must come before both unreviewed extractions: got %v, recorded %s extracted %s and %s", claimIDs, recorded.ClaimID, extractedClaimID, rejectedClaimID)
	}
	if hits[0].Claim.Origin != "" || hits[0].Claim.Label != "" || hits[0].Claim.ExtractedFrom != nil {
		t.Fatalf("a recorded claim carries no extraction label: %s", encodedJSON(t, hits[0]))
	}
	extractedHit := hits[slices.Index(claimIDs, extractedClaimID)].Claim
	if extractedHit.Origin != "extracted" || extractedHit.Label == "" || extractedHit.Status != "proposed" {
		t.Fatalf("an unreviewed extraction is labelled: %s", encodedJSON(t, extractedHit))
	}
	if extractedHit.ExtractedFrom == nil || extractedHit.ExtractedFrom.SessionID != sessionID || !slices.Equal(extractedHit.ExtractedFrom.EventSequences, []int64{2, 3}) {
		t.Fatalf("an extraction names the session and events it rests on: %s", encodedJSON(t, extractedHit))
	}
	// The typed client agrees on the order.
	typed, err := client.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: queryWords})
	if err != nil || len(typed.Results) != 3 || typed.Results[0].Claim.ClaimID != recorded.ClaimID {
		t.Fatalf("typed search order: %s err=%v", encodedJSON(t, typed), err)
	}
	// With room for one result only, it is the recorded claim.
	if limited := searchHitClaimIDs(mustSearchLabelled(t, fixture.Login.Pool, client, queryWords, 1)); !slices.Equal(limited, []string{recorded.ClaimID}) {
		t.Fatalf("with limit 1 the recorded claim must not be displaced by an unreviewed extraction: %v", limited)
	}
	if limitedToTwo := searchHitClaimIDs(mustSearchLabelled(t, fixture.Login.Pool, client, queryWords, 2)); len(limitedToTwo) != 2 || limitedToTwo[0] != recorded.ClaimID {
		t.Fatalf("with limit 2 there are two results, the recorded claim first: %v", limitedToTwo)
	}
	if _, err := rawAPICall(t, fixture.Login.Pool, client, "search_memory", map[string]any{"query": word, "limit": "many"}); !isSQLState(err, "22P02") {
		t.Fatalf("a malformed limit is still rejected as a malformed value, got %v", err)
	}

	// Proposals: this project's unreviewed extractions only.
	otherSessionID := mustRecordStoppedSession(t, otherClient, "claude-code", "source", stoppedTwoHoursAgo(), 6)
	otherExtraction := mustExtract(t, otherClient, otherSessionID, pgengram.ExtractionItem{Kind: "fact", Statement: "beta " + word})
	proposals := mustListProposals(t, client)
	if proposalIDs := slices.Sorted(slices.Values(proposalClaimIDs(proposals))); !slices.Equal(proposalIDs, slices.Sorted(slices.Values([]string{extractedClaimID, rejectedClaimID}))) {
		t.Fatalf("proposals must be this project's two unreviewed extractions, got %v", proposalIDs)
	}
	for _, proposal := range proposals {
		if proposal.Origin != "extracted" || proposal.Label == "" || proposal.Status != "proposed" || proposal.ExtractedFrom == nil || proposal.ExtractedFrom.SessionID != sessionID {
			t.Fatalf("a proposal is a labelled extracted claim: %s", encodedJSON(t, proposal))
		}
	}
	if otherProposals := proposalClaimIDs(mustListProposals(t, otherClient)); !slices.Equal(otherProposals, []string{otherExtraction.ClaimIDs[0]}) {
		t.Fatalf("the other project lists only its own proposal: %v", otherProposals)
	}

	// Accepting removes the label and keeps the origin; rejecting hides the claim.
	mustReviewExtracted(t, client, extractedClaimID, "supported")
	mustReviewExtracted(t, client, rejectedClaimID, "withdrawn")
	afterReview := mustSearchLabelled(t, fixture.Login.Pool, client, word, 0)
	if claimIDs := slices.Sorted(slices.Values(searchHitClaimIDs(afterReview))); !slices.Equal(claimIDs, slices.Sorted(slices.Values([]string{recorded.ClaimID, extractedClaimID}))) {
		t.Fatalf("after review the accepted claim stays and the withdrawn one leaves the default search: %v", claimIDs)
	}
	for _, hit := range afterReview {
		if hit.Claim.ClaimID != extractedClaimID {
			continue
		}
		if hit.Claim.Origin != "extracted" || hit.Claim.Label != "" || hit.Claim.Status != "supported" || hit.Claim.Revision != 2 {
			t.Fatalf("an accepted extraction keeps its origin and loses its label: %s", encodedJSON(t, hit.Claim))
		}
	}
	if remaining := mustListProposals(t, client); len(remaining) != 0 {
		t.Fatalf("reviewed claims are no longer proposals: %s", encodedJSON(t, remaining))
	}
}

func TestUnreviewedExtractedClaimsAreHiddenAfterNinetyDaysButKeptForTheOwner(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, projectID := fixture.mustEnrol(t, "alpha")
	word := strings.ToLower(canary("staleword"))
	staleMarker := strings.ToLower(canary("stalestatement"))

	sessionID := mustRecordStoppedSession(t, client, "claude-code", "source", stoppedTwoHoursAgo(), 6)
	extraction := mustExtract(t, client, sessionID,
		pgengram.ExtractionItem{Kind: "fact", Statement: "never reviewed " + word + " " + staleMarker},
		pgengram.ExtractionItem{Kind: "fact", Statement: "reviewed in time " + word})
	unreviewedClaimID, reviewedClaimID := extraction.ClaimIDs[0], extraction.ClaimIDs[1]
	mustReviewExtracted(t, client, reviewedClaimID, "supported")
	recorded, err := client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(), Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"},
		Predicate: "observed", Kind: "fact", Summary: "recorded long ago " + word})
	if err != nil {
		t.Fatalf("record claim: %v", err)
	}
	allThree := slices.Sorted(slices.Values([]string{unreviewedClaimID, reviewedClaimID, recorded.ClaimID}))
	searchedIDs := func() []string {
		t.Helper()
		return slices.Sorted(slices.Values(searchHitClaimIDs(mustSearchLabelled(t, fixture.Login.Pool, client, word, 0))))
	}

	// Inside the 90 days everything is returned.
	ageClaims(t, deployment, 89, allThree...)
	if found := searchedIDs(); !slices.Equal(found, allThree) {
		t.Fatalf("control: at 89 days all three claims are returned, got %v", found)
	}
	if proposals := proposalClaimIDs(mustListProposals(t, client)); !slices.Equal(proposals, []string{unreviewedClaimID}) {
		t.Fatalf("control: at 89 days the unreviewed claim is a proposal: %v", proposals)
	}

	ageClaims(t, deployment, 91, allThree...)
	if found := searchedIDs(); !slices.Equal(found, slices.Sorted(slices.Values([]string{reviewedClaimID, recorded.ClaimID}))) {
		t.Fatalf("at 91 days the unreviewed extraction is hidden; the reviewed one and the recorded one stay: %v", found)
	}
	if hits := mustSearchLabelled(t, fixture.Login.Pool, client, staleMarker, 0); len(hits) != 0 {
		t.Fatalf("the hidden claim must not be found by its own words: %s", encodedJSON(t, hits))
	}
	if proposals := mustListProposals(t, client); len(proposals) != 0 {
		t.Fatalf("a hidden claim is no longer a proposal: %s", encodedJSON(t, proposals))
	}
	briefing, err := client.GetBriefing(ctx, pgengram.GetBriefingInput{})
	if err != nil || len(briefing.Extracted) != 0 || strings.Contains(encodedJSON(t, briefing), staleMarker) {
		t.Fatalf("a hidden claim is not briefed: %s err=%v", encodedJSON(t, briefing), err)
	}
	// It cannot be revived through the runtime: it is as if it were absent.
	_, err = client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: unreviewedClaimID, RequestID: newRequestID(), ExpectedRevision: 1,
		Reason: "late review", Status: "withdrawn"})
	if !errors.Is(err, pgengram.ErrUnavailable) {
		t.Fatalf("revising a hidden claim must be unavailable, got %v", err)
	}
	if _, err := client.GetTimeline(ctx, pgengram.TimelineInput{ClaimID: unreviewedClaimID}); err == nil {
		t.Fatal("the timeline of a hidden claim must not be readable")
	}
	if claimCount, revisionCount := storedClaimRows(t, deployment, unreviewedClaimID); claimCount != 1 || revisionCount != 1 {
		t.Fatalf("hiding is a read filter, nothing is deleted or revised: %d claim rows, %d revisions", claimCount, revisionCount)
	}
	// The reviewed one of the same age can still be revised.
	if _, err := client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: reviewedClaimID, RequestID: newRequestID(), ExpectedRevision: 2, Reason: "still true"}); err != nil {
		t.Fatalf("a reviewed extraction of the same age stays usable: %v", err)
	}

	// The owner's export still holds the hidden claim.
	var exported strings.Builder
	if _, err := deployment.Administrator.ExportProject(ctx, fixture.WorkspaceID, projectID, func(record json.RawMessage) error {
		exported.Write(record)
		return nil
	}); err != nil {
		t.Fatalf("export: %v", err)
	}
	if !strings.Contains(exported.String(), unreviewedClaimID) || !strings.Contains(exported.String(), staleMarker) {
		t.Fatal("the owner's export must still contain the hidden claim and its statement")
	}
}

// ---------------------------------------------------------------------------
// Isolation, erasure, constraints, runtime surface
// ---------------------------------------------------------------------------

func TestExtractedClaimsAndPatternsAreInvisibleToOtherProjectsAndWorkspaces(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	alphaClient, alphaProjectID := fixture.mustEnrol(t, "alpha")
	betaClient, _ := fixture.mustEnrol(t, "beta")
	foreignFixture := newAgentFixture(t, deployment, "personal", "claude-code")
	foreignClient, _ := foreignFixture.mustEnrol(t, "alpha")

	commandMarker, statementMarker, fileMarker, promptMarker := strings.ToLower(canary("alphacommand")), strings.ToLower(canary("alphastatement")), canary("alphafile"), canary("alphaprompt")
	firstSessionID, _ := thresholdFailure(t, alphaClient, "alpha", "run "+commandMarker, "FAIL "+commandMarker)
	fixing := newSessionScript("alpha-fixing", stoppedTwoHoursAgo().Add(30*time.Minute))
	fixing.prompt("fix " + promptMarker)
	fixing.failed("build "+commandMarker, "broken "+commandMarker)
	fixing.edited("src/" + fileMarker + ".go")
	fixing.passed("build " + commandMarker)
	fixing.edited("src/" + fileMarker + "_later.go")
	fixing.record(t, alphaClient, "claude-code")
	extraction := mustExtract(t, alphaClient, firstSessionID, pgengram.ExtractionItem{Kind: "fact", Statement: "alpha only " + statementMarker})

	// Control: alpha itself sees all of it.
	alphaPatterns := mustListPatterns(t, alphaClient)
	for _, patternKind := range []string{"repeated_failure", "fixed_before", "unfinished_edits", "interrupted_work"} {
		if len(patternsOfKind(alphaPatterns, patternKind)) == 0 {
			t.Fatalf("control: alpha must have a %s pattern: %s", patternKind, encodedJSON(t, alphaPatterns))
		}
	}
	if hits := mustSearchLabelled(t, fixture.Login.Pool, alphaClient, statementMarker, 0); len(hits) != 1 {
		t.Fatalf("control: alpha finds its extracted claim: %s", encodedJSON(t, hits))
	}

	readers := []struct {
		name   string
		client *pgengram.Client
		pool   rowCounter
	}{
		{"another project of the same workspace", betaClient, fixture.Login.Pool},
		{"a project of another workspace", foreignClient, foreignFixture.Login.Pool},
	}
	for _, reader := range readers {
		var seen strings.Builder
		seen.WriteString(encodedJSON(t, mustListPatterns(t, reader.client)))
		briefing, err := reader.client.GetBriefing(ctx, pgengram.GetBriefingInput{})
		if err != nil {
			t.Fatalf("%s: briefing: %v", reader.name, err)
		}
		seen.WriteString(encodedJSON(t, briefing))
		seen.WriteString(encodedJSON(t, mustListProposals(t, reader.client)))
		for _, query := range []string{statementMarker, commandMarker, "alpha only"} {
			seen.WriteString(encodedJSON(t, mustSearchLabelled(t, reader.pool, reader.client, query, 0)))
		}
		for label, marker := range map[string]string{"command": commandMarker, "statement": statementMarker, "file": fileMarker, "prompt": promptMarker,
			"claim id": extraction.ClaimIDs[0], "session id": firstSessionID} {
			if strings.Contains(seen.String(), marker) {
				t.Fatalf("%s sees alpha's %s: %s", reader.name, label, seen.String())
			}
		}
		if patterns := mustListPatterns(t, reader.client); len(patterns) != 0 {
			t.Fatalf("%s has patterns though it recorded nothing: %s", reader.name, encodedJSON(t, patterns))
		}
		if session := mustNextUnextracted(t, reader.client); session != nil {
			t.Fatalf("%s is offered a session it did not record: %+v", reader.name, session)
		}
		if _, err := reader.client.RecordExtraction(ctx, pgengram.RecordExtractionInput{SessionID: firstSessionID, Outcome: pgengram.ExtractionDone,
			Items: []pgengram.ExtractionItem{{Kind: "fact", Statement: "planted"}}}); !errors.Is(err, pgengram.ErrUnavailable) {
			t.Fatalf("%s: extraction into alpha's session must be unavailable, got %v", reader.name, err)
		}
		if _, err := reader.client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: extraction.ClaimIDs[0], RequestID: newRequestID(), ExpectedRevision: 1,
			Reason: "hijack", Status: "withdrawn"}); !errors.Is(err, pgengram.ErrUnavailable) {
			t.Fatalf("%s: revising alpha's extracted claim must be unavailable, got %v", reader.name, err)
		}
	}

	// A login of the other workspace naming alpha's project id is refused outright.
	intruder, err := foreignFixture.Agent.ForProject(alphaProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if list, err := intruder.ListPatterns(ctx, pgengram.ListPatternsInput{}); err == nil {
		t.Fatalf("a login of another workspace read alpha's patterns: %s", encodedJSON(t, list))
	}
	if list, err := intruder.ListProposals(ctx, pgengram.ListProposalsInput{}); err == nil {
		t.Fatalf("a login of another workspace read alpha's proposals: %s", encodedJSON(t, list))
	}
	if next, err := intruder.NextUnextractedSession(ctx); err == nil {
		t.Fatalf("a login of another workspace asked for alpha's sessions: %s", encodedJSON(t, next))
	}
	if claimCount := extractedClaimCount(t, deployment, alphaProjectID); claimCount != 1 {
		t.Fatalf("alpha must still hold exactly its one extracted claim, found %d", claimCount)
	}
}

func TestABorrowedExtractedClaimDoesNotNameItsSourceSession(t *testing.T) {
	deployment := standardDeployment(t)
	ctx := testContext(t)
	// Borrowing is between explicit projects of a personal workspace, read
	// with per-project logins.
	workspaceID := deployment.MustWorkspace(t, "personal")
	sourceScope, recipientScope := deployment.MustProject(t, workspaceID, "source", "Source"), deployment.MustProject(t, workspaceID, "recipient", "Recipient")
	deviceID := deployment.MustDevice(t, workspaceID, "laptop", true)
	sourceLogin, recipientLogin := deployment.MustLogin(t, sourceScope, deviceID, "claude-code"), deployment.MustLogin(t, recipientScope, deviceID, "codex")
	sourceClient, recipientClient := clientFor(t, deployment, sourceLogin), clientFor(t, deployment, recipientLogin)

	word := strings.ToLower(canary("borrowedword"))
	sessionID := mustRecordStoppedSession(t, sourceClient, "claude-code", "source", stoppedTwoHoursAgo(), 6)
	extraction := mustExtract(t, sourceClient, sessionID, pgengram.ExtractionItem{Kind: "decision", Statement: "always " + word, EventSequences: []int64{4}})
	shareable := true
	if _, err := sourceClient.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: extraction.ClaimIDs[0], RequestID: newRequestID(), ExpectedRevision: 1,
		Reason: "accepted and shared", Status: "supported", Shareable: &shareable,
		Evidence: []pgengram.EvidenceInput{{SourceType: "human_review", ExternalRef: "review", Summary: "agreed"}}}); err != nil {
		t.Fatalf("accept and share: %v", err)
	}
	if _, err := deployment.Administrator.GrantShare(ctx, workspaceID, sourceScope.ProjectID, recipientScope.ProjectID, "decision", nil); err != nil {
		t.Fatalf("grant share: %v", err)
	}
	resultJSON, err := rawAPICall(t, recipientLogin.Pool, recipientClient, "search_memory", map[string]any{"query": word})
	if err != nil {
		t.Fatalf("search in the recipient: %v", err)
	}
	hits := mustSearchLabelled(t, recipientLogin.Pool, recipientClient, word, 0)
	if len(hits) != 1 || hits[0].Source.Scope != "borrowed" || hits[0].Claim.ClaimID != extraction.ClaimIDs[0] || hits[0].Claim.Origin != "extracted" || hits[0].Claim.Label != "" {
		t.Fatalf("control: the recipient borrows the accepted extraction, still marked as extracted: %s", resultJSON)
	}
	if strings.Contains(string(resultJSON), sessionID) || strings.Contains(string(resultJSON), "extracted_from") {
		t.Fatalf("a borrowed claim must not name a session of its source project: %s", resultJSON)
	}
	// The source project itself still sees where the claim came from.
	ownHits := mustSearchLabelled(t, sourceLogin.Pool, sourceClient, word, 0)
	if len(ownHits) != 1 || ownHits[0].Claim.ExtractedFrom == nil || ownHits[0].Claim.ExtractedFrom.SessionID != sessionID {
		t.Fatalf("the source project keeps the session reference: %s", encodedJSON(t, ownHits))
	}
}

func TestErasingASessionRemovesItsUnreviewedExtractedClaims(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, projectID := fixture.mustEnrol(t, "alpha")
	erasedMarker, keptMarker := strings.ToLower(canary("erasedstatement")), strings.ToLower(canary("keptstatement"))

	erasedSessionID := mustRecordStoppedSession(t, client, "claude-code", "erased", stoppedTwoHoursAgo(), 6)
	keptSessionID := mustRecordStoppedSession(t, client, "claude-code", "kept", stoppedTwoHoursAgo(), 6)
	fromErased := mustExtract(t, client, erasedSessionID,
		pgengram.ExtractionItem{Kind: "fact", Statement: "unreviewed " + erasedMarker, Reason: "because " + erasedMarker, EventSequences: []int64{1}},
		pgengram.ExtractionItem{Kind: "fact", Statement: "accepted by the owner " + keptMarker})
	unreviewedClaimID, acceptedClaimID := fromErased.ClaimIDs[0], fromErased.ClaimIDs[1]
	mustReviewExtracted(t, client, acceptedClaimID, "supported")
	fromKept := mustExtract(t, client, keptSessionID, pgengram.ExtractionItem{Kind: "fact", Statement: "other session " + keptMarker})
	recorded, err := client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(), Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"},
		Predicate: "observed", Kind: "fact", Summary: "recorded by an agent " + keptMarker})
	if err != nil {
		t.Fatalf("record claim: %v", err)
	}

	result, err := deployment.Administrator.Erase(ctx, admin.ErasureTarget{WorkspaceID: fixture.WorkspaceID, ProjectID: projectID, Kind: "session", TargetID: erasedSessionID})
	if err != nil {
		t.Fatalf("erase session: %v", err)
	}
	if result.Removed["agent_session"] != 1 || result.Removed["session_event"] != 6 || result.Removed["claim"] != 1 || result.Removed["claim_revision"] != 1 {
		t.Fatalf("erasure counts: %+v", result.Removed)
	}
	if claimCount, revisionCount := storedClaimRows(t, deployment, unreviewedClaimID); claimCount != 0 || revisionCount != 0 {
		t.Fatalf("the unreviewed extraction of the erased session remains: %d claim rows, %d revisions", claimCount, revisionCount)
	}
	var rowsHoldingErasedText int
	if err := deployment.AdminPool.QueryRow(ctx, `SELECT pg_catalog.count(*) FROM engram.claim_revision AS cr WHERE pg_catalog.to_jsonb(cr)::text ILIKE '%' || $1 || '%'`,
		erasedMarker).Scan(&rowsHoldingErasedText); err != nil || rowsHoldingErasedText != 0 {
		t.Fatalf("%d claim revisions still hold the erased statement, err=%v", rowsHoldingErasedText, err)
	}
	// What the owner accepted, what came from another session and what an agent recorded all stay.
	for label, claimID := range map[string]string{"the accepted extraction": acceptedClaimID, "the other session's extraction": fromKept.ClaimIDs[0], "the recorded claim": recorded.ClaimID} {
		if claimCount, revisionCount := storedClaimRows(t, deployment, claimID); claimCount != 1 || revisionCount == 0 {
			t.Fatalf("%s must survive the erasure of the session: %d claim rows, %d revisions", label, claimCount, revisionCount)
		}
	}
	if sessionCount, eventCount := storedSessionRows(t, deployment.AdminPool, projectID, keptSessionID); sessionCount != 1 || eventCount != 6 {
		t.Fatalf("the other session must be untouched: %d sessions, %d events", sessionCount, eventCount)
	}
	if hits := mustSearchLabelled(t, fixture.Login.Pool, client, erasedMarker, 0); len(hits) != 0 {
		t.Fatalf("the erased statement is still found: %s", encodedJSON(t, hits))
	}
	if hits := mustSearchLabelled(t, fixture.Login.Pool, client, keptMarker, 0); len(hits) != 3 {
		t.Fatalf("the three kept claims are still found, got %s", encodedJSON(t, hits))
	}
}

func TestWholeProjectErasureLeavesNoExtractedClaims(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	erasedClient, erasedProjectID := fixture.mustEnrol(t, "erased")
	keptClient, keptProjectID := fixture.mustEnrol(t, "kept")
	for _, client := range []*pgengram.Client{erasedClient, keptClient} {
		sessionID := mustRecordStoppedSession(t, client, "claude-code", "source", stoppedTwoHoursAgo(), 6)
		extraction := mustExtract(t, client, sessionID,
			pgengram.ExtractionItem{Kind: "fact", Statement: "unreviewed"}, pgengram.ExtractionItem{Kind: "decision", Statement: "accepted"})
		mustReviewExtracted(t, client, extraction.ClaimIDs[1], "supported")
	}
	if _, err := deployment.Administrator.Erase(ctx, admin.ErasureTarget{WorkspaceID: fixture.WorkspaceID, ProjectID: erasedProjectID, Kind: "project", TargetID: erasedProjectID}); err != nil {
		t.Fatalf("erase project: %v", err)
	}
	if claimCount := extractedClaimCount(t, deployment, erasedProjectID); claimCount != 0 {
		t.Fatalf("%d extracted claims survive the erasure of their project", claimCount)
	}
	var remainingRevisions int
	if err := deployment.AdminPool.QueryRow(ctx, `SELECT pg_catalog.count(*) FROM engram.claim_revision WHERE project_id = $1::uuid`, erasedProjectID).Scan(&remainingRevisions); err != nil || remainingRevisions != 0 {
		t.Fatalf("%d claim revisions survive the erasure of their project, err=%v", remainingRevisions, err)
	}
	if sessionCount, eventCount := storedSessionRows(t, deployment.AdminPool, erasedProjectID, ""); sessionCount != 0 || eventCount != 0 {
		t.Fatalf("sessions survive the erasure of their project: %d sessions, %d events", sessionCount, eventCount)
	}
	if claimCount := extractedClaimCount(t, deployment, keptProjectID); claimCount != 2 {
		t.Fatalf("the other project must keep its two extracted claims, found %d", claimCount)
	}
}

func TestAnUnreviewedExtractedClaimCannotBeMadeShareable(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, _ := fixture.mustEnrol(t, "alpha")
	sessionID := mustRecordStoppedSession(t, client, "claude-code", "source", stoppedTwoHoursAgo(), 6)
	extraction := mustExtract(t, client, sessionID,
		pgengram.ExtractionItem{Kind: "decision", Statement: "unreviewed"}, pgengram.ExtractionItem{Kind: "decision", Statement: "reviewed"})
	unreviewedClaimID, reviewedClaimID := extraction.ClaimIDs[0], extraction.ClaimIDs[1]
	mustReviewExtracted(t, client, reviewedClaimID, "supported")

	_, err := deployment.AdminPool.Exec(ctx, `UPDATE engram.claim SET is_shareable = true WHERE claim_id = $1::uuid`, unreviewedClaimID)
	var databaseError *pgconn.PgError
	if !errors.As(err, &databaseError) || databaseError.Code != "23514" || databaseError.ConstraintName != "claim_extracted_not_shareable" {
		t.Fatalf("sharing an unreviewed extraction must violate claim_extracted_not_shareable, got %v", err)
	}
	// Control: a reviewed one can be shared, so the constraint is the cause.
	if tag, err := deployment.AdminPool.Exec(ctx, `UPDATE engram.claim SET is_shareable = true WHERE claim_id = $1::uuid`, reviewedClaimID); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("control: a reviewed extraction can be made shareable: %v", err)
	}
	// An extracted claim must name its session, and a recorded one must not.
	_, err = deployment.AdminPool.Exec(ctx, `UPDATE engram.claim SET extracted_from_session_id = NULL WHERE claim_id = $1::uuid`, unreviewedClaimID)
	if !errors.As(err, &databaseError) || databaseError.ConstraintName != "claim_extraction_source" {
		t.Fatalf("an extracted claim without a session must violate claim_extraction_source, got %v", err)
	}
}

func TestRuntimeLoginsCannotCallTheInternalFunctionsOfPatternsAndExtraction(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, projectID := fixture.mustEnrol(t, "alpha")
	workspaceID := deployment.MustWorkspace(t, "personal")
	projectLogin := deployment.MustLogin(t, deployment.MustProject(t, workspaceID, "explicit", "Explicit"), deployment.MustDevice(t, workspaceID, "laptop", true), "claude-code")

	logins := []struct {
		name                    string
		pool                    rowCounter
		deploymentID, projectID string
	}{
		{"an agent login", fixture.Login.Pool, client.Binding().DeploymentID, projectID},
		{"a per-project login", projectLogin.Pool, deployment.DeploymentID, projectLogin.Scope.ProjectID},
	}
	statements := map[string]string{
		"_search_memory_unranked": `SELECT engram._search_memory_unranked($1::uuid, $2::uuid, '{"query": "anything"}'::jsonb)`,
		"_claim_json_plain":       `SELECT engram._claim_json_plain($1::uuid, $2::uuid, $2::uuid, 1)`,
		"_origin_json":            `SELECT engram._origin_json($1::uuid, $2::uuid, $2::uuid)`,
		"_is_check_command":       `SELECT engram._is_check_command($1::text || $2::text)`,
	}
	for _, login := range logins {
		for functionName, statement := range statements {
			var result []byte
			err := login.pool.QueryRow(ctx, statement, login.deploymentID, login.projectID).Scan(&result)
			if !isSQLState(err, "42501") {
				t.Errorf("%s calling engram.%s directly: want SQLSTATE 42501, got %v (result %s)", login.name, functionName, err, result)
			}
		}
		// Control: the public function it replaced is callable.
		var result []byte
		if err := login.pool.QueryRow(ctx, `SELECT engram.search_memory($1::uuid, $2::uuid, '{"query": "anything"}'::jsonb)`, login.deploymentID, login.projectID).Scan(&result); err != nil {
			t.Fatalf("control: %s must be able to call search_memory: %v", login.name, err)
		}
	}
	// The table itself stays out of reach.
	var claimCount int
	if err := fixture.Login.Pool.QueryRow(ctx, `SELECT pg_catalog.count(*) FROM engram.claim`).Scan(&claimCount); !isSQLState(err, "42501") {
		t.Fatalf("a runtime login must not read engram.claim directly, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// Performance sanity
// ---------------------------------------------------------------------------

func TestPatternsAndBriefingStayFastWithThreeThousandEvents(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	ctx := testContext(t)
	client, _ := fixture.mustEnrol(t, "busy")
	const sessionCount, eventsPerSession = 30, 100
	for sessionNumber := 0; sessionNumber < sessionCount; sessionNumber++ {
		// Spread over the last 20 days; every session is long stopped.
		script := newSessionScript(fmt.Sprintf("busy-%02d", sessionNumber), time.Now().Add(-time.Duration(sessionNumber)*16*time.Hour-2*time.Hour))
		for script.lastSequence < eventsPerSession {
			step := script.lastSequence % 10
			command := fmt.Sprintf("go test ./pkg%d", script.lastSequence/10%4)
			switch step {
			case 0:
				script.prompt(fmt.Sprintf("please fix package %d", script.lastSequence/10%4))
			case 1:
				script.failed(command, "FAIL: "+command)
			case 2, 3:
				script.edited(fmt.Sprintf("pkg%d/file%d.go", script.lastSequence/10%4, script.lastSequence%7))
			case 4:
				script.passed(command)
			case 5:
				script.edited(fmt.Sprintf("pkg%d/late%d.go", script.lastSequence/10%4, sessionNumber%5))
			case 6:
				script.add("tool_succeeded", "read a file", map[string]any{"tool_name": "Read", "tool_category": "read"})
			case 7:
				script.add("tool_succeeded", "search the tree", map[string]any{"tool_name": "Grep", "tool_category": "search"})
			case 8:
				script.passed("git status")
			default:
				script.add("turn_ended", "", nil)
			}
		}
		// One batch per session: a batch holds one session and at most 200 events.
		script.record(t, client, "claude-code")
	}

	startedAt := time.Now()
	list, err := client.ListPatterns(ctx, pgengram.ListPatternsInput{})
	listDuration := time.Since(startedAt)
	if err != nil {
		t.Fatalf("list patterns: %v", err)
	}
	startedAt = time.Now()
	briefing, err := client.GetBriefing(ctx, pgengram.GetBriefingInput{})
	briefingDuration := time.Since(startedAt)
	if err != nil {
		t.Fatalf("briefing: %v", err)
	}
	t.Logf("3,000 events in 30 sessions: list_patterns %s (%d patterns), get_briefing %s (%d patterns)",
		listDuration.Round(time.Millisecond), len(list.Patterns), briefingDuration.Round(time.Millisecond), len(briefing.Patterns))
	// The data must really exercise every pattern kind.
	for _, patternKind := range []string{"repeated_failure", "fixed_before", "unfinished_edits", "interrupted_work"} {
		if len(patternsOfKind(list.Patterns, patternKind)) == 0 {
			t.Fatalf("the load must produce a %s pattern: %s", patternKind, encodedJSON(t, list.Patterns))
		}
	}
	if repeated := patternsOfKind(list.Patterns, "repeated_failure"); len(repeated) != 4 || repeated[0].Sessions != sessionCount {
		t.Fatalf("four commands each fail in all %d sessions: %s", sessionCount, encodedJSON(t, repeated))
	}
	if len(briefing.Patterns) != 3 {
		t.Fatalf("the briefing carries three patterns: %s", encodedJSON(t, briefing.Patterns))
	}
	if listDuration >= time.Second || briefingDuration >= time.Second {
		t.Fatalf("list_patterns took %s and get_briefing %s; each must stay under one second", listDuration, briefingDuration)
	}
}
