package pgengram_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/admin"
	"github.com/philmcc/pgengram/internal/testpg"
)

// sessionEventAt builds one event as the device queue would send it. Entries
// of overrides replace the defaults; an override of nil removes the field.
func sessionEventAt(occurredAt time.Time, clientSequence int64, eventKind, summary string, overrides map[string]any) json.RawMessage {
	fields := map[string]any{
		"client_seq":  clientSequence,
		"event_kind":  eventKind,
		"occurred_at": occurredAt.UTC().Format(time.RFC3339Nano),
		"summary":     summary,
	}
	for fieldName, fieldValue := range overrides {
		if fieldValue == nil {
			delete(fields, fieldName)
			continue
		}
		fields[fieldName] = fieldValue
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		panic(err)
	}
	return encoded
}

// sessionEvent is sessionEventAt a little in the past, later sequences later.
func sessionEvent(clientSequence int64, eventKind, summary string, overrides map[string]any) json.RawMessage {
	return sessionEventAt(time.Now().Add(-time.Hour).Add(time.Duration(clientSequence)*time.Second), clientSequence, eventKind, summary, overrides)
}

func shellEvent(clientSequence int64, eventKind, summary string) json.RawMessage {
	return sessionEvent(clientSequence, eventKind, summary, map[string]any{"tool_name": "Bash", "tool_category": "shell"})
}

func mustRecordEvents(t testing.TB, client *pgengram.Client, agentKind, agentSessionID string, events ...json.RawMessage) *pgengram.RecordEventsResult {
	t.Helper()
	result, err := client.RecordEvents(testContext(t), pgengram.RecordEventsInput{AgentKind: agentKind, AgentSessionID: agentSessionID, Events: events})
	if err != nil {
		t.Fatalf("record events for session %q: %v", agentSessionID, err)
	}
	return result
}

// rowCounter is satisfied by the admin pool and by a plain connection.
type rowCounter interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// storedSessionRows counts, with the administrator's rights, the sessions and
// events stored for a project. An empty sessionID counts the whole project.
func storedSessionRows(t testing.TB, connection rowCounter, projectID, sessionID string) (sessionCount, eventCount int) {
	t.Helper()
	ctx := testContext(t)
	if err := connection.QueryRow(ctx, `SELECT pg_catalog.count(*) FROM engram.agent_session WHERE project_id = $1::uuid AND ($2 = '' OR session_id::text = $2)`,
		projectID, sessionID).Scan(&sessionCount); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if err := connection.QueryRow(ctx, `SELECT pg_catalog.count(*) FROM engram.session_event WHERE project_id = $1::uuid AND ($2 = '' OR session_id::text = $2)`,
		projectID, sessionID).Scan(&eventCount); err != nil {
		t.Fatalf("count events: %v", err)
	}
	return sessionCount, eventCount
}

func encodedJSON(t testing.TB, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return string(encoded)
}

func eventSequences(events []pgengram.SessionEvent) []int64 {
	sequences := make([]int64, 0, len(events))
	for _, event := range events {
		sequences = append(sequences, event.ClientSequence)
	}
	return sequences
}

func TestRecordEventsStoresABatchInClientOrderAndIgnoresDuplicates(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	ctx := testContext(t)
	client, projectID := fixture.mustEnrol(t, "alpha")

	firstBatch := []json.RawMessage{}
	for _, clientSequence := range []int64{3, 1, 5, 2, 4} {
		firstBatch = append(firstBatch, sessionEvent(clientSequence, "prompt", fmt.Sprintf("original %d", clientSequence), nil))
	}
	first := mustRecordEvents(t, client, "claude-code", "ordered", firstBatch...)
	if first.Accepted != 5 || first.Duplicates != 0 || first.SessionID == "" {
		t.Fatalf("first batch: %+v", first)
	}
	assertOriginalEvents := func(wantCount int) {
		t.Helper()
		detail, err := client.GetSession(ctx, pgengram.GetSessionInput{SessionID: first.SessionID})
		if err != nil {
			t.Fatalf("get session: %v", err)
		}
		if len(detail.Events) != wantCount || detail.Session.EventCount != wantCount {
			t.Fatalf("want %d events and event_count %d, got %d and %d", wantCount, wantCount, len(detail.Events), detail.Session.EventCount)
		}
		for index, event := range detail.Events {
			if event.ClientSequence != int64(index+1) {
				t.Fatalf("events must come back in client order 1..%d, got %v", wantCount, eventSequences(detail.Events))
			}
			if event.Summary != fmt.Sprintf("original %d", event.ClientSequence) {
				t.Fatalf("event %d: stored summary changed to %q", event.ClientSequence, event.Summary)
			}
		}
		if !detail.ContentIsData {
			t.Fatal("recorded text must be marked as data")
		}
	}
	assertOriginalEvents(5)

	// The same batch again: nothing accepted, nothing changed.
	again := mustRecordEvents(t, client, "claude-code", "ordered", firstBatch...)
	if again.Accepted != 0 || again.Duplicates != 5 || again.SessionID != first.SessionID {
		t.Fatalf("replayed batch: %+v", again)
	}
	assertOriginalEvents(5)

	// The same sequences with different text must not overwrite.
	rewritten := []json.RawMessage{}
	for clientSequence := int64(1); clientSequence <= 5; clientSequence++ {
		rewritten = append(rewritten, sessionEvent(clientSequence, "tool_failed", "REWRITTEN", map[string]any{"tool_category": "shell"}))
	}
	overwrite := mustRecordEvents(t, client, "claude-code", "ordered", rewritten...)
	if overwrite.Accepted != 0 || overwrite.Duplicates != 5 {
		t.Fatalf("re-sent sequences with new text: %+v", overwrite)
	}
	assertOriginalEvents(5)

	// An overlapping batch stores only what is new.
	overlapping := []json.RawMessage{}
	for _, clientSequence := range []int64{8, 4, 6, 5, 7} {
		summary := fmt.Sprintf("original %d", clientSequence)
		if clientSequence <= 5 {
			summary = "REWRITTEN"
		}
		overlapping = append(overlapping, sessionEvent(clientSequence, "prompt", summary, nil))
	}
	second := mustRecordEvents(t, client, "claude-code", "ordered", overlapping...)
	if second.Accepted != 3 || second.Duplicates != 2 || second.SessionID != first.SessionID {
		t.Fatalf("overlapping batch: %+v", second)
	}
	assertOriginalEvents(8)
	if sessionCount, eventCount := storedSessionRows(t, fixture.Deployment.AdminPool, projectID, ""); sessionCount != 1 || eventCount != 8 {
		t.Fatalf("stored rows: %d sessions and %d events, want 1 and 8", sessionCount, eventCount)
	}
}

func TestRecordEventsRejectsOversizedMalformedOrUnknownFields(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	ctx := testContext(t)
	client, projectID := fixture.mustEnrol(t, "alpha")

	good := func(clientSequence int64) json.RawMessage {
		return sessionEvent(clientSequence, "prompt", "fine", nil)
	}
	// Each bad event travels with a good one: the good one must not be stored.
	withBad := func(overrides map[string]any) pgengram.RecordEventsInput {
		return pgengram.RecordEventsInput{AgentKind: "claude-code", AgentSessionID: "rejected",
			Events: []json.RawMessage{good(1), sessionEvent(2, "tool_succeeded", "bad", overrides)}}
	}
	tooMany := []json.RawMessage{}
	for clientSequence := int64(1); clientSequence <= 201; clientSequence++ {
		tooMany = append(tooMany, good(clientSequence))
	}
	cases := []struct {
		name  string
		input pgengram.RecordEventsInput
	}{
		{"unknown event field", withBad(map[string]any{"surprise": "x"})},
		{"no events", pgengram.RecordEventsInput{AgentKind: "claude-code", AgentSessionID: "rejected", Events: []json.RawMessage{}}},
		{"201 events", pgengram.RecordEventsInput{AgentKind: "claude-code", AgentSessionID: "rejected", Events: tooMany}},
		{"missing client_seq", withBad(map[string]any{"client_seq": nil})},
		{"client_seq 0", withBad(map[string]any{"client_seq": 0})},
		{"negative client_seq", withBad(map[string]any{"client_seq": -3})},
		{"non-numeric client_seq", withBad(map[string]any{"client_seq": "two"})},
		{"numeric string client_seq", withBad(map[string]any{"client_seq": "2"})},
		{"fractional client_seq", withBad(map[string]any{"client_seq": 2.5})},
		{"missing event_kind", withBad(map[string]any{"event_kind": nil})},
		{"bad event_kind", withBad(map[string]any{"event_kind": "exploded"})},
		{"bad tool_category", withBad(map[string]any{"tool_category": "telepathy"})},
		{"summary of 2001 characters", withBad(map[string]any{"summary": strings.Repeat("s", 2001)})},
		{"detail over 8192 bytes", withBad(map[string]any{"detail": map[string]any{"blob": strings.Repeat("d", 8200)}})},
		{"detail that is an array", withBad(map[string]any{"detail": []any{"a", "b"}})},
		{"missing occurred_at", withBad(map[string]any{"occurred_at": nil})},
		{"malformed occurred_at", withBad(map[string]any{"occurred_at": "the day after tomorrow"})},
		{"command fingerprint not 16 hex", withBad(map[string]any{"command_fingerprint": "XYZ"})},
		{"error fingerprint of 15 hex", withBad(map[string]any{"error_fingerprint": "0123456789abcde"})},
		{"event that is not an object", pgengram.RecordEventsInput{AgentKind: "claude-code", AgentSessionID: "rejected",
			Events: []json.RawMessage{good(1), json.RawMessage(`"event"`)}}},
		{"agent_kind with uppercase", pgengram.RecordEventsInput{AgentKind: "Claude-Code", AgentSessionID: "rejected", Events: []json.RawMessage{good(1)}}},
		{"empty agent_session_id", pgengram.RecordEventsInput{AgentKind: "claude-code", AgentSessionID: "", Events: []json.RawMessage{good(1)}}},
		{"agent_session_id of 201 characters", pgengram.RecordEventsInput{AgentKind: "claude-code", AgentSessionID: strings.Repeat("i", 201), Events: []json.RawMessage{good(1)}}},
	}
	assertNothingStored := func(caseName string) {
		t.Helper()
		if sessionCount, eventCount := storedSessionRows(t, fixture.Deployment.AdminPool, projectID, ""); sessionCount != 0 || eventCount != 0 {
			t.Fatalf("%s: a rejected batch stored %d sessions and %d events", caseName, sessionCount, eventCount)
		}
	}
	for _, testCase := range cases {
		_, err := client.RecordEvents(ctx, testCase.input)
		var validation *pgengram.ValidationError
		if !errors.As(err, &validation) {
			t.Fatalf("%s: want a validation error, got %v", testCase.name, err)
		}
		assertNothingStored(testCase.name)
	}
	// An unknown top-level field cannot be expressed through the typed client.
	var resultJSON []byte
	unknownTopLevel := fmt.Sprintf(`{"agent_kind":"claude-code","agent_session_id":"rejected","surprise":true,"events":[%s]}`, good(1))
	err := fixture.Login.Pool.QueryRow(ctx, `SELECT engram.record_events($1::uuid, $2::uuid, $3::jsonb)`,
		fixture.Deployment.DeploymentID, projectID, unknownTopLevel).Scan(&resultJSON)
	if !isSQLState(err, "PE006") {
		t.Fatalf("unknown top-level field: want the validation SQLSTATE PE006, got %v", err)
	}
	assertNothingStored("unknown top-level field")

	// Control: the limits themselves are accepted, so the refusals above are
	// about the bad values and not about this login or project.
	atTheLimits := pgengram.RecordEventsInput{AgentKind: "claude-code", AgentSessionID: strings.Repeat("i", 200), Events: tooMany[:199]}
	atTheLimits.Events = append(atTheLimits.Events, sessionEvent(200, "tool_failed", strings.Repeat("s", 2000), map[string]any{
		"tool_category": "shell", "command_fingerprint": "0123456789abcdef", "error_fingerprint": "fedcba9876543210",
		"detail": map[string]any{"blob": strings.Repeat("d", 8000)}}))
	accepted, err := client.RecordEvents(ctx, atTheLimits)
	if err != nil || accepted.Accepted != 200 {
		t.Fatalf("a batch at the limits must be accepted: %+v err=%v", accepted, err)
	}
}

func TestRecordEventsNeedsWriteCapability(t *testing.T) {
	deployment := standardDeployment(t)
	ctx := testContext(t)
	workspaceID := deployment.MustWorkspace(t, "personal")
	deviceID := deployment.MustDevice(t, workspaceID, "laptop", true)
	readOnlyLogin := deployment.MustAgentLogin(t, workspaceID, deviceID, "claude-code", "read")
	readOnlyAgent, err := pgengram.NewAgentClient(readOnlyLogin.Pool, deployment.DeploymentID)
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := readOnlyAgent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: checkoutKey("alpha"), ProjectTitle: "alpha"})
	if err != nil {
		t.Fatalf("a read-only agent login must be able to enrol: %v", err)
	}
	readOnlyClient, err := readOnlyAgent.ForProject(enrolled.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	// A writer in the same project records something for the reader to read.
	writerLogin := deployment.MustAgentLogin(t, workspaceID, deviceID, "codex")
	writerAgent, _ := pgengram.NewAgentClient(writerLogin.Pool, deployment.DeploymentID)
	if _, err := writerAgent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: checkoutKey("alpha"), ProjectTitle: "alpha"}); err != nil {
		t.Fatal(err)
	}
	writerClient, _ := writerAgent.ForProject(enrolled.ProjectID)
	marker := canary("readable")
	mustRecordEvents(t, writerClient, "codex", "written", sessionEvent(1, "prompt", marker, nil), shellEvent(2, "tool_succeeded", "go test"))

	_, err = readOnlyClient.RecordEvents(ctx, pgengram.RecordEventsInput{AgentKind: "claude-code", AgentSessionID: "refused",
		Events: []json.RawMessage{sessionEvent(1, "prompt", "must not be stored", nil)}})
	if !errors.Is(err, pgengram.ErrForbidden) {
		t.Fatalf("a read-only login must be forbidden to record events, got %v", err)
	}
	if sessionCount, eventCount := storedSessionRows(t, deployment.AdminPool, enrolled.ProjectID, ""); sessionCount != 1 || eventCount != 2 {
		t.Fatalf("the refused write must store nothing: %d sessions and %d events", sessionCount, eventCount)
	}
	detail, err := readOnlyClient.GetSession(ctx, pgengram.GetSessionInput{AgentSessionID: "written"})
	if err != nil || len(detail.Events) != 2 || detail.Events[0].Summary != marker {
		t.Fatalf("a read-only login must read sessions: %s err=%v", encodedJSON(t, detail), err)
	}
	if list, err := readOnlyClient.ListSessions(ctx, pgengram.ListSessionsInput{}); err != nil || len(list.Sessions) != 1 {
		t.Fatalf("a read-only login must list sessions: %s err=%v", encodedJSON(t, list), err)
	}
	if briefing, err := readOnlyClient.GetBriefing(ctx, pgengram.GetBriefingInput{}); err != nil || briefing.LastSession == nil {
		t.Fatalf("a read-only login must get a briefing: %s err=%v", encodedJSON(t, briefing), err)
	}
}

func TestSessionEventsAreInvisibleToOtherProjectsAndWorkspaces(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	otherWorkspace := newAgentFixture(t, deployment, "restricted", "claude-code")
	ctx := testContext(t)
	alphaClient, alphaProjectID := fixture.mustEnrol(t, "alpha")
	betaClient, _ := fixture.mustEnrol(t, "beta")
	otherWorkspaceClient, otherWorkspaceProjectID := otherWorkspace.mustEnrol(t, "alpha")
	if otherWorkspaceProjectID == alphaProjectID {
		t.Fatal("the same checkout key in two workspaces must be two projects")
	}
	explicitScope := deployment.MustProject(t, fixture.WorkspaceID, "explicit", "explicit")
	explicitClient := clientFor(t, deployment, deployment.MustLogin(t, explicitScope, fixture.DeviceID, "per-project"))

	marker := canary("sessiononly")
	recorded := mustRecordEvents(t, alphaClient, "claude-code", "isolated",
		sessionEvent(1, "prompt", "prompt "+marker, nil),
		sessionEvent(2, "tool_succeeded", "edit "+marker, map[string]any{"tool_name": "Edit", "tool_category": "edit", "detail": map[string]any{"file_path": "src/" + marker + ".go"}}),
		shellEvent(3, "tool_failed", "failure "+marker))

	// Control: the project that wrote it sees the marker in every read.
	ownDetail, err := alphaClient.GetSession(ctx, pgengram.GetSessionInput{})
	ownList, listErr := alphaClient.ListSessions(ctx, pgengram.ListSessionsInput{})
	ownBriefing, briefingErr := alphaClient.GetBriefing(ctx, pgengram.GetBriefingInput{})
	if err != nil || listErr != nil || briefingErr != nil || !strings.Contains(encodedJSON(t, ownDetail), marker) ||
		len(ownList.Sessions) != 1 || !strings.Contains(encodedJSON(t, ownBriefing), marker) {
		t.Fatalf("control: the writing project must read its own session: %v %v %v", err, listErr, briefingErr)
	}

	outsiders := map[string]*pgengram.Client{
		"another project of the same agent login":    betaClient,
		"the same checkout key in another workspace": otherWorkspaceClient,
		"a per-project login in the same workspace":  explicitClient,
	}
	for outsiderName, outsider := range outsiders {
		list, err := outsider.ListSessions(ctx, pgengram.ListSessionsInput{})
		if err != nil || len(list.Sessions) != 0 || strings.Contains(encodedJSON(t, list), marker) {
			t.Fatalf("%s: list sessions must be empty: %s err=%v", outsiderName, encodedJSON(t, list), err)
		}
		briefing, err := outsider.GetBriefing(ctx, pgengram.GetBriefingInput{})
		if err != nil || briefing.LastSession != nil || strings.Contains(encodedJSON(t, briefing), marker) {
			t.Fatalf("%s: briefing must not report the session: %s err=%v", outsiderName, encodedJSON(t, briefing), err)
		}
		for selectorName, selector := range map[string]pgengram.GetSessionInput{
			"most recent":         {},
			"by session id":       {SessionID: recorded.SessionID},
			"by agent session id": {AgentSessionID: "isolated"},
		} {
			detail, err := outsider.GetSession(ctx, selector)
			if !errors.Is(err, pgengram.ErrUnavailable) {
				t.Fatalf("%s: get session %s must be unavailable, got %s err=%v", outsiderName, selectorName, encodedJSON(t, detail), err)
			}
		}
	}
	// Naming the writing project from the other workspace is refused outright.
	crossing, _ := otherWorkspace.Agent.ForProject(alphaProjectID)
	if detail, err := crossing.GetSession(ctx, pgengram.GetSessionInput{SessionID: recorded.SessionID}); !errors.Is(err, pgengram.ErrAccessDenied) {
		t.Fatalf("another workspace naming the project must be denied, got %s err=%v", encodedJSON(t, detail), err)
	}
	if _, err := crossing.RecordEvents(ctx, pgengram.RecordEventsInput{AgentKind: "claude-code", AgentSessionID: "isolated",
		Events: []json.RawMessage{sessionEvent(4, "prompt", "intruder", nil)}}); !errors.Is(err, pgengram.ErrAccessDenied) {
		t.Fatalf("another workspace must not append to the session, got %v", err)
	}
	if _, eventCount := storedSessionRows(t, deployment.AdminPool, alphaProjectID, recorded.SessionID); eventCount != 3 {
		t.Fatalf("the session must still hold exactly its own 3 events, has %d", eventCount)
	}
}

func TestTwoLoginsRecordingTheSameAgentSessionIDGetSeparateSessions(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	claudeClient, projectID := fixture.mustEnrol(t, "alpha")
	codexLogin := deployment.MustAgentLogin(t, fixture.WorkspaceID, fixture.DeviceID, "codex")
	codexAgent, err := pgengram.NewAgentClient(codexLogin.Pool, deployment.DeploymentID)
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := codexAgent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: checkoutKey("alpha"), ProjectTitle: "alpha"})
	if err != nil || enrolled.ProjectID != projectID {
		t.Fatalf("the second login must join the same project: %+v err=%v", enrolled, err)
	}
	codexClient, _ := codexAgent.ForProject(projectID)

	claudeMarker, codexMarker := canary("fromclaude"), canary("fromcodex")
	claudeResult := mustRecordEvents(t, claudeClient, "claude-code", "shared",
		sessionEvent(1, "prompt", claudeMarker+" one", nil), sessionEvent(2, "prompt", claudeMarker+" two", nil))
	codexResult := mustRecordEvents(t, codexClient, "codex", "shared",
		sessionEvent(1, "prompt", codexMarker+" one", nil), sessionEvent(2, "prompt", codexMarker+" two", nil), sessionEvent(3, "prompt", codexMarker+" three", nil))
	if claudeResult.SessionID == codexResult.SessionID {
		t.Fatal("two logins using the same agent session id must not share a session")
	}
	if codexResult.Accepted != 3 || codexResult.Duplicates != 0 {
		t.Fatalf("the second login's events must not collide with the first login's sequences: %+v", codexResult)
	}
	list, err := claudeClient.ListSessions(ctx, pgengram.ListSessionsInput{})
	if err != nil || len(list.Sessions) != 2 {
		t.Fatalf("want two sessions, got %s err=%v", encodedJSON(t, list), err)
	}
	wanted := map[string]struct {
		agentKind  string
		marker     string
		eventCount int
	}{
		claudeResult.SessionID: {"claude-code", claudeMarker, 2},
		codexResult.SessionID:  {"codex", codexMarker, 3},
	}
	for _, header := range list.Sessions {
		want, known := wanted[header.SessionID]
		if !known || header.AgentKind != want.agentKind || header.AgentSessionID != "shared" || header.EventCount != want.eventCount {
			t.Fatalf("unexpected session header: %+v", header)
		}
		detail, err := codexClient.GetSession(ctx, pgengram.GetSessionInput{SessionID: header.SessionID})
		if err != nil || len(detail.Events) != want.eventCount {
			t.Fatalf("session %s: want %d events, got %s err=%v", want.agentKind, want.eventCount, encodedJSON(t, detail), err)
		}
		for _, event := range detail.Events {
			if !strings.HasPrefix(event.Summary, want.marker) {
				t.Fatalf("session of %s holds an event of the other login: %q", want.agentKind, event.Summary)
			}
		}
		delete(wanted, header.SessionID)
	}
	if len(wanted) != 0 {
		t.Fatalf("sessions missing from the list: %v", wanted)
	}
}

func TestGetSessionPagesInOrder(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	ctx := testContext(t)
	client, _ := fixture.mustEnrol(t, "alpha")

	longSessionStart := time.Now().Add(-3 * time.Hour)
	events := []json.RawMessage{}
	for clientSequence := int64(120); clientSequence >= 1; clientSequence-- {
		events = append(events, sessionEventAt(longSessionStart.Add(time.Duration(clientSequence)*time.Second), clientSequence, "prompt", fmt.Sprintf("event %d", clientSequence), nil))
	}
	long := mustRecordEvents(t, client, "claude-code", "long", events...)
	if long.Accepted != 120 {
		t.Fatalf("recorded %d of 120", long.Accepted)
	}

	var seen []int64
	var afterSequence int64
	pageCount := 0
	for {
		page, err := client.GetSession(ctx, pgengram.GetSessionInput{SessionID: long.SessionID, AfterSequence: afterSequence, Limit: 50})
		if err != nil {
			t.Fatalf("page after %d: %v", afterSequence, err)
		}
		pageCount++
		if len(page.Events) > 50 || page.Session.EventCount != 120 {
			t.Fatalf("page after %d: %d events, header count %d", afterSequence, len(page.Events), page.Session.EventCount)
		}
		seen = append(seen, eventSequences(page.Events)...)
		if page.NextAfterSequence == nil {
			break
		}
		if *page.NextAfterSequence <= afterSequence || pageCount > 10 {
			t.Fatalf("paging does not advance: next_after_seq %d after %d", *page.NextAfterSequence, afterSequence)
		}
		afterSequence = *page.NextAfterSequence
	}
	if len(seen) != 120 || pageCount != 3 {
		t.Fatalf("want 120 events over 3 pages, saw %d over %d", len(seen), pageCount)
	}
	for index, clientSequence := range seen {
		if clientSequence != int64(index+1) {
			t.Fatalf("events must be seen once each in order; position %d holds sequence %d", index, clientSequence)
		}
	}
	// The default page size is 50.
	if defaultPage, err := client.GetSession(ctx, pgengram.GetSessionInput{SessionID: long.SessionID}); err != nil || len(defaultPage.Events) != 50 ||
		defaultPage.NextAfterSequence == nil || *defaultPage.NextAfterSequence != 50 {
		t.Fatalf("default page: %d events err=%v", len(defaultPage.Events), err)
	}

	// With no selector, the most recent session.
	recentStart := time.Now().Add(-5 * time.Minute)
	recent := mustRecordEvents(t, client, "claude-code", "recent",
		sessionEventAt(recentStart, 1, "prompt", "newest", nil), sessionEventAt(recentStart.Add(time.Second), 2, "turn_ended", "done", nil))
	latest, err := client.GetSession(ctx, pgengram.GetSessionInput{})
	if err != nil || latest.Session.SessionID != recent.SessionID || latest.Session.AgentSessionID != "recent" || len(latest.Events) != 2 || latest.NextAfterSequence != nil {
		t.Fatalf("no selector must return the most recent session: %s err=%v", encodedJSON(t, latest.Session), err)
	}
	byAgentID, err := client.GetSession(ctx, pgengram.GetSessionInput{AgentSessionID: "long", AfterSequence: 118})
	if err != nil || byAgentID.Session.SessionID != long.SessionID || len(byAgentID.Events) != 2 || byAgentID.Events[0].ClientSequence != 119 {
		t.Fatalf("select by agent session id: %s err=%v", encodedJSON(t, byAgentID), err)
	}
	if _, err := client.GetSession(ctx, pgengram.GetSessionInput{SessionID: newRequestID()}); !errors.Is(err, pgengram.ErrUnavailable) {
		t.Fatalf("an unknown session id must be unavailable, got %v", err)
	}
	if _, err := client.GetSession(ctx, pgengram.GetSessionInput{AgentSessionID: "never-recorded"}); !errors.Is(err, pgengram.ErrUnavailable) {
		t.Fatalf("an unknown agent session id must be unavailable, got %v", err)
	}
	var validation *pgengram.ValidationError
	if _, err := client.GetSession(ctx, pgengram.GetSessionInput{SessionID: "not-a-uuid"}); !errors.As(err, &validation) {
		t.Fatalf("a malformed session id must be a validation error, got %v", err)
	}
}

func TestSessionEndedMarksTheSessionAndALaterEventReopensIt(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	ctx := testContext(t)
	client, _ := fixture.mustEnrol(t, "alpha")
	header := func() pgengram.SessionHeader {
		t.Helper()
		detail, err := client.GetSession(ctx, pgengram.GetSessionInput{AgentSessionID: "ending"})
		if err != nil {
			t.Fatal(err)
		}
		return detail.Session
	}
	mustRecordEvents(t, client, "claude-code", "ending", sessionEvent(1, "session_started", "", nil), sessionEvent(2, "prompt", "do the thing", nil))
	if running := header(); running.Ended || running.EndedAt != nil {
		t.Fatalf("a session with no session_ended event is not ended: %+v", running)
	}
	mustRecordEvents(t, client, "claude-code", "ending", sessionEvent(3, "session_ended", "", nil))
	if ended := header(); !ended.Ended || ended.EndedAt == nil {
		t.Fatalf("session_ended as the highest sequence must mark the session ended: %+v", ended)
	}
	mustRecordEvents(t, client, "claude-code", "ending", sessionEvent(4, "prompt", "resumed", nil))
	if resumed := header(); resumed.Ended || resumed.EndedAt != nil || resumed.EventCount != 4 {
		t.Fatalf("a later event must reopen the session: %+v", resumed)
	}
	// An event that arrives late but belongs before the end does not reopen it.
	mustRecordEvents(t, client, "claude-code", "ending", sessionEvent(6, "session_ended", "", nil))
	mustRecordEvents(t, client, "claude-code", "ending", sessionEvent(5, "turn_ended", "late arrival", nil))
	if endedAgain := header(); !endedAgain.Ended || endedAgain.EventCount != 6 {
		t.Fatalf("session_ended is still the highest sequence, so the session stays ended: %+v", endedAgain)
	}
}

func TestOccurredAtInTheFutureIsClampedToNow(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	ctx := testContext(t)
	client, projectID := fixture.mustEnrol(t, "alpha")
	nextYear := time.Now().AddDate(1, 0, 0)
	recorded := mustRecordEvents(t, client, "claude-code", "skewed-clock", sessionEventAt(nextYear, 1, "prompt", "from the future", nil))
	mustRecordEvents(t, client, "claude-code", "skewed-clock", sessionEventAt(nextYear.Add(time.Hour), 2, "session_ended", "", nil))

	detail, err := client.GetSession(ctx, pgengram.GetSessionInput{SessionID: recorded.SessionID})
	if err != nil || len(detail.Events) != 2 {
		t.Fatalf("get session: %s err=%v", encodedJSON(t, detail), err)
	}
	// One minute of tolerance for a difference between this clock and the server's.
	latestAcceptable := time.Now().Add(time.Minute)
	for _, event := range detail.Events {
		if event.OccurredAt.After(latestAcceptable) {
			t.Fatalf("event %d is stored in the future: %s", event.ClientSequence, event.OccurredAt)
		}
	}
	if detail.Session.StartedAt.After(latestAcceptable) || detail.Session.LastEventAt.After(latestAcceptable) ||
		detail.Session.EndedAt == nil || detail.Session.EndedAt.After(latestAcceptable) {
		t.Fatalf("the session header holds a future time: %+v", detail.Session)
	}
	// Exactly, by the server's own clock.
	var futureRowCount int
	if err := fixture.Deployment.AdminPool.QueryRow(ctx, `
		SELECT (SELECT pg_catalog.count(*) FROM engram.session_event WHERE project_id = $1::uuid AND occurred_at > pg_catalog.clock_timestamp())
		     + (SELECT pg_catalog.count(*) FROM engram.agent_session WHERE project_id = $1::uuid
		         AND (started_at > pg_catalog.clock_timestamp() OR last_event_at > pg_catalog.clock_timestamp() OR ended_at > pg_catalog.clock_timestamp()))`,
		projectID).Scan(&futureRowCount); err != nil {
		t.Fatal(err)
	}
	if futureRowCount != 0 {
		t.Fatalf("%d stored rows carry a time later than the server's now", futureRowCount)
	}
}

func TestBriefingReportsAnInterruptedSessionWithItsLastPromptEventsAndFiles(t *testing.T) {
	fixture := newAgentFixture(t, standardDeployment(t), "personal", "claude-code")
	ctx := testContext(t)
	client, _ := fixture.mustEnrol(t, "alpha")
	promptMarker, readMarker, searchMarker, failureMarker := canary("prompt"), canary("readonly"), canary("searchonly"), canary("failure")
	touchedFile := "internal/report/build.go"

	if empty, err := client.GetBriefing(ctx, pgengram.GetBriefingInput{}); err != nil || empty.LastSession != nil || len(empty.OpenCases) != 0 || empty.ProjectTitle != "alpha" {
		t.Fatalf("a project with nothing recorded has an empty briefing: %s err=%v", encodedJSON(t, empty), err)
	}
	interrupted := mustRecordEvents(t, client, "claude-code", "interrupted",
		sessionEvent(1, "prompt", "fix the report builder "+promptMarker, nil),
		shellEvent(2, "tool_succeeded", "go build ./..."),
		sessionEvent(3, "tool_succeeded", "read "+readMarker, map[string]any{"tool_name": "Read", "tool_category": "read"}),
		shellEvent(4, "tool_succeeded", "go vet ./..."),
		sessionEvent(5, "tool_succeeded", "grep "+searchMarker, map[string]any{"tool_name": "Grep", "tool_category": "search"}),
		sessionEvent(6, "tool_succeeded", "edited the builder", map[string]any{"tool_name": "Edit", "tool_category": "edit", "detail": map[string]any{"file_path": touchedFile}}),
		shellEvent(7, "tool_failed", "go test ./internal/report exited 1 "+failureMarker))

	briefing, err := client.GetBriefing(ctx, pgengram.GetBriefingInput{CurrentAgentSessionID: "the-new-session"})
	if err != nil {
		t.Fatalf("briefing: %v", err)
	}
	last := briefing.LastSession
	if last == nil {
		t.Fatalf("the interrupted session must be reported: %s", encodedJSON(t, briefing))
	}
	if !briefing.ContentIsData || last.SessionID != interrupted.SessionID || last.AgentSessionID != "interrupted" || !last.Interrupted || last.Ended || last.EventCount != 7 {
		t.Fatalf("last session header: %s", encodedJSON(t, last))
	}
	if len(last.LastPrompts) != 1 || !strings.Contains(last.LastPrompts[0], promptMarker) {
		t.Fatalf("last prompts: %v", last.LastPrompts)
	}
	if len(last.FilesTouched) != 1 || last.FilesTouched[0] != touchedFile {
		t.Fatalf("files touched: %v", last.FilesTouched)
	}
	if !strings.Contains(last.LastFailure, failureMarker) {
		t.Fatalf("last failure: %q", last.LastFailure)
	}
	if len(last.RecentEvents) != 4 {
		t.Fatalf("recent events must be the two shell successes, the edit and the failure: %s", encodedJSON(t, last.RecentEvents))
	}
	recentEventsJSON := encodedJSON(t, last.RecentEvents)
	if strings.Contains(recentEventsJSON, readMarker) || strings.Contains(recentEventsJSON, searchMarker) || strings.Contains(recentEventsJSON, promptMarker) {
		t.Fatalf("recent events must leave out reads, searches and prompts: %s", recentEventsJSON)
	}
	if final := last.RecentEvents[len(last.RecentEvents)-1]; final.EventKind != "tool_failed" || !strings.Contains(final.Summary, failureMarker) {
		t.Fatalf("recent events must end with the failure, in order: %s", recentEventsJSON)
	}

	// The caller's own session is not its "last session".
	own, err := client.GetBriefing(ctx, pgengram.GetBriefingInput{CurrentAgentSessionID: "interrupted"})
	if err != nil || own.LastSession != nil {
		t.Fatalf("the current session must be excluded: %s err=%v", encodedJSON(t, own), err)
	}

	// A session with a single event is not worth reporting.
	singleEventClient, _ := fixture.mustEnrol(t, "single-event")
	mustRecordEvents(t, singleEventClient, "claude-code", "single", sessionEvent(1, "session_started", "", nil))
	if single, err := singleEventClient.GetBriefing(ctx, pgengram.GetBriefingInput{}); err != nil || single.LastSession != nil {
		t.Fatalf("a single-event session must not be reported: %s err=%v", encodedJSON(t, single), err)
	}
	mustRecordEvents(t, singleEventClient, "claude-code", "single", sessionEvent(2, "prompt", "now it has two", nil))
	if two, err := singleEventClient.GetBriefing(ctx, pgengram.GetBriefingInput{}); err != nil || two.LastSession == nil {
		t.Fatalf("control: with a second event the same session is reported: %s err=%v", encodedJSON(t, two), err)
	}

	// A session that ended is reported as not interrupted.
	endedClient, _ := fixture.mustEnrol(t, "ended")
	mustRecordEvents(t, endedClient, "claude-code", "finished",
		sessionEvent(1, "prompt", "small job", nil), shellEvent(2, "tool_succeeded", "make"), sessionEvent(3, "session_ended", "", nil))
	ended, err := endedClient.GetBriefing(ctx, pgengram.GetBriefingInput{})
	if err != nil || ended.LastSession == nil || ended.LastSession.Interrupted || !ended.LastSession.Ended {
		t.Fatalf("an ended session is not interrupted: %s err=%v", encodedJSON(t, ended), err)
	}

	// Open cases appear with their next steps; a resolved one does not.
	firstNextStep, secondNextStep := "next "+canary("stepone"), "next "+canary("steptwo")
	firstCase, err := client.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "first open case", NextStep: firstNextStep})
	if err != nil {
		t.Fatal(err)
	}
	secondCase, err := client.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "second open case", NextStep: secondNextStep})
	if err != nil {
		t.Fatal(err)
	}
	resolvedNextStep := "next " + canary("resolved")
	resolvedCase, err := client.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "resolved case", NextStep: resolvedNextStep})
	if err != nil {
		t.Fatal(err)
	}
	withAllOpen, err := client.GetBriefing(ctx, pgengram.GetBriefingInput{})
	if err != nil || len(withAllOpen.OpenCases) != 3 {
		t.Fatalf("control: three open cases before one is resolved: %s err=%v", encodedJSON(t, withAllOpen.OpenCases), err)
	}
	if _, err := client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: resolvedCase.CaseID, RequestID: newRequestID(), ExpectedRevision: resolvedCase.Revision,
		Event: pgengram.CheckpointEvent{Kind: "case_closed", Summary: "fixed", NewState: "resolved"}}); err != nil {
		t.Fatalf("close the case: %v", err)
	}
	withCases, err := client.GetBriefing(ctx, pgengram.GetBriefingInput{})
	if err != nil || len(withCases.OpenCases) != 2 {
		t.Fatalf("want the two open cases: %s err=%v", encodedJSON(t, withCases.OpenCases), err)
	}
	nextStepByCase := map[string]string{}
	for _, openCase := range withCases.OpenCases {
		nextStepByCase[openCase.CaseID] = openCase.NextStep
		if openCase.State != "open" || openCase.Title == "" {
			t.Fatalf("open case: %+v", openCase)
		}
	}
	if nextStepByCase[firstCase.CaseID] != firstNextStep || nextStepByCase[secondCase.CaseID] != secondNextStep {
		t.Fatalf("open cases must carry their next steps: %s", encodedJSON(t, withCases.OpenCases))
	}
	if strings.Contains(encodedJSON(t, withCases), resolvedCase.CaseID) || strings.Contains(encodedJSON(t, withCases), resolvedNextStep) {
		t.Fatalf("a resolved case must not be in the briefing: %s", encodedJSON(t, withCases.OpenCases))
	}
	if withCases.LastSession == nil || withCases.LastSession.SessionID != interrupted.SessionID {
		t.Fatal("the briefing still carries the last session beside the cases")
	}
}

// ageSession moves a session and all its events into the past.
func ageSession(t testing.TB, deployment *testpg.Deployment, sessionID string, days int) {
	t.Helper()
	ctx := testContext(t)
	tag, err := deployment.AdminPool.Exec(ctx, `UPDATE engram.session_event SET occurred_at = pg_catalog.now() - pg_catalog.make_interval(days => $2) WHERE session_id = $1::uuid`, sessionID, days)
	if err != nil || tag.RowsAffected() == 0 {
		t.Fatalf("age events: rows=%d err=%v", tag.RowsAffected(), err)
	}
	tag, err = deployment.AdminPool.Exec(ctx, `UPDATE engram.agent_session SET started_at = pg_catalog.now() - pg_catalog.make_interval(days => $2),
		last_event_at = pg_catalog.now() - pg_catalog.make_interval(days => $2) WHERE session_id = $1::uuid`, sessionID, days)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("age session: rows=%d err=%v", tag.RowsAffected(), err)
	}
}

func TestEventsOlderThanTheWorkspaceRetentionAreNotReturnedAndCanBePruned(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, projectID := fixture.mustEnrol(t, "alpha")
	threeEvents := func(marker string) []json.RawMessage {
		return []json.RawMessage{sessionEvent(1, "prompt", "prompt "+marker, nil), shellEvent(2, "tool_succeeded", "make "+marker), shellEvent(3, "tool_failed", "failed "+marker)}
	}
	type pruneCounts struct {
		RetentionDays int `json:"retention_days"`
		SessionEvent  int `json:"session_event"`
		AgentSession  int `json:"agent_session"`
	}
	prune := func() pruneCounts {
		t.Helper()
		resultJSON, err := deployment.Administrator.PruneSessionEvents(ctx, fixture.WorkspaceID)
		if err != nil {
			t.Fatalf("prune: %v", err)
		}
		var counts pruneCounts
		if err := json.Unmarshal(resultJSON, &counts); err != nil {
			t.Fatal(err)
		}
		return counts
	}

	oldMarker := canary("expired")
	old := mustRecordEvents(t, client, "claude-code", "old", threeEvents(oldMarker)...)
	if before, err := client.GetBriefing(ctx, pgengram.GetBriefingInput{}); err != nil || before.LastSession == nil || before.LastSession.SessionID != old.SessionID {
		t.Fatalf("control: before ageing the session is briefed: %s err=%v", encodedJSON(t, before), err)
	}
	if nothing := prune(); nothing.RetentionDays != 90 || nothing.SessionEvent != 0 || nothing.AgentSession != 0 {
		t.Fatalf("pruning must leave events inside the retention alone: %+v", nothing)
	}
	ageSession(t, deployment, old.SessionID, 100)

	// Past the default 90 days: never returned, even before anything is pruned.
	aged, err := client.GetSession(ctx, pgengram.GetSessionInput{SessionID: old.SessionID})
	if err != nil || len(aged.Events) != 0 || strings.Contains(encodedJSON(t, aged), oldMarker) {
		t.Fatalf("events past the retention must not be returned: %s err=%v", encodedJSON(t, aged), err)
	}
	if briefing, err := client.GetBriefing(ctx, pgengram.GetBriefingInput{}); err != nil || briefing.LastSession != nil || strings.Contains(encodedJSON(t, briefing), oldMarker) {
		t.Fatalf("a session past the retention must not be briefed: %s err=%v", encodedJSON(t, briefing), err)
	}
	if _, eventCount := storedSessionRows(t, deployment.AdminPool, projectID, old.SessionID); eventCount != 3 {
		t.Fatalf("control: the aged events are still stored until pruned, found %d", eventCount)
	}

	fresh := mustRecordEvents(t, client, "claude-code", "fresh", threeEvents(canary("fresh"))...)
	if pruned := prune(); pruned.SessionEvent != 3 || pruned.AgentSession != 1 {
		t.Fatalf("pruning must remove the three aged events and their empty session: %+v", pruned)
	}
	if sessionCount, eventCount := storedSessionRows(t, deployment.AdminPool, projectID, old.SessionID); sessionCount != 0 || eventCount != 0 {
		t.Fatalf("after pruning: %d sessions and %d events of the aged session remain", sessionCount, eventCount)
	}
	if _, err := client.GetSession(ctx, pgengram.GetSessionInput{SessionID: old.SessionID}); !errors.Is(err, pgengram.ErrUnavailable) {
		t.Fatalf("the pruned session must be gone, got %v", err)
	}
	if kept, err := client.GetSession(ctx, pgengram.GetSessionInput{SessionID: fresh.SessionID}); err != nil || len(kept.Events) != 3 {
		t.Fatalf("pruning must leave a recent session alone: %s err=%v", encodedJSON(t, kept), err)
	}

	// A longer retention keeps equally old events readable and unpruned.
	if stored, err := deployment.Administrator.SetEventRetention(ctx, fixture.WorkspaceID, 365); err != nil || stored != 365 {
		t.Fatalf("set retention: %d err=%v", stored, err)
	}
	retainedMarker := canary("retained")
	retained := mustRecordEvents(t, client, "claude-code", "retained", threeEvents(retainedMarker)...)
	ageSession(t, deployment, retained.SessionID, 100)
	visible, err := client.GetSession(ctx, pgengram.GetSessionInput{SessionID: retained.SessionID})
	if err != nil || len(visible.Events) != 3 || !strings.Contains(visible.Events[0].Summary, retainedMarker) {
		t.Fatalf("with 365 days of retention, 100-day-old events must be returned: %s err=%v", encodedJSON(t, visible), err)
	}
	if nothing := prune(); nothing.RetentionDays != 365 || nothing.SessionEvent != 0 || nothing.AgentSession != 0 {
		t.Fatalf("with 365 days of retention nothing is pruned: %+v", nothing)
	}
	// Shortening it again hides them at once.
	if _, err := deployment.Administrator.SetEventRetention(ctx, fixture.WorkspaceID, 90); err != nil {
		t.Fatal(err)
	}
	if hidden, err := client.GetSession(ctx, pgengram.GetSessionInput{SessionID: retained.SessionID}); err != nil || len(hidden.Events) != 0 {
		t.Fatalf("back at 90 days the same events are hidden: %s err=%v", encodedJSON(t, hidden), err)
	}
}

func TestEraseSessionRemovesItsEventsAndIsLedgered(t *testing.T) {
	cluster := testpg.Clusters(t, 1)[0]
	deployment := testpg.NewDeployment(t, cluster, "standard")
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, projectID := fixture.mustEnrol(t, "alpha")
	erasedMarker, keptMarker := canary("erasedsession"), canary("keptsession")
	record := func(agentSessionID, marker string) *pgengram.RecordEventsResult {
		return mustRecordEvents(t, client, "claude-code", agentSessionID,
			sessionEvent(1, "prompt", "prompt "+marker, nil),
			sessionEvent(2, "tool_succeeded", "edit "+marker, map[string]any{"tool_name": "Edit", "tool_category": "edit", "detail": map[string]any{"file_path": "src/" + marker + ".go"}}),
			shellEvent(3, "tool_failed", "failed "+marker))
	}
	erasable, kept := record("to-erase", erasedMarker), record("to-keep", keptMarker)
	target := admin.ErasureTarget{WorkspaceID: fixture.WorkspaceID, ProjectID: projectID, Kind: "session", TargetID: erasable.SessionID}

	// Back up, THEN erase: the backup still holds the erased session.
	dumpPath := "/tmp/" + deployment.DatabaseName + ".dump"
	inContainer(t, cluster, "pg_dump", "-h", "127.0.0.1", "-U", cluster.User, "-d", deployment.DatabaseName, "-Fc", "-f", dumpPath)
	restoredName := deployment.DatabaseName + "_restored"
	t.Cleanup(func() {
		inContainer(t, cluster, "dropdb", "-h", "127.0.0.1", "-U", cluster.User, "--if-exists", "--force", restoredName)
		inContainer(t, cluster, "rm", "-f", dumpPath)
	})

	if _, err := deployment.Administrator.Erase(ctx, admin.ErasureTarget{WorkspaceID: fixture.WorkspaceID, ProjectID: projectID, Kind: "session", TargetID: newRequestID()}); err == nil {
		t.Fatal("erasing an unknown session id must fail")
	}
	result, err := deployment.Administrator.Erase(ctx, target)
	if err != nil {
		t.Fatalf("erase session: %v", err)
	}
	if result.ErasureID == "" || result.Removed["session_event"] != 3 || result.Removed["agent_session"] != 1 {
		t.Fatalf("erasure result: %s", encodedJSON(t, result))
	}
	if sessionCount, eventCount := storedSessionRows(t, deployment.AdminPool, projectID, erasable.SessionID); sessionCount != 0 || eventCount != 0 {
		t.Fatalf("the erased session still has %d session rows and %d events", sessionCount, eventCount)
	}
	if sessionCount, eventCount := storedSessionRows(t, deployment.AdminPool, projectID, kept.SessionID); sessionCount != 1 || eventCount != 3 {
		t.Fatalf("the other session must be untouched: %d session rows and %d events", sessionCount, eventCount)
	}
	if _, err := client.GetSession(ctx, pgengram.GetSessionInput{SessionID: erasable.SessionID}); !errors.Is(err, pgengram.ErrUnavailable) {
		t.Fatalf("the erased session must be unavailable, got %v", err)
	}
	if detail, err := client.GetSession(ctx, pgengram.GetSessionInput{SessionID: kept.SessionID}); err != nil || len(detail.Events) != 3 {
		t.Fatalf("the kept session must still be readable: %v", err)
	}
	if list, err := client.ListSessions(ctx, pgengram.ListSessionsInput{}); err != nil || len(list.Sessions) != 1 || strings.Contains(encodedJSON(t, list), erasable.SessionID) {
		t.Fatalf("only the kept session is listed: %s err=%v", encodedJSON(t, list), err)
	}

	ledger, err := deployment.Administrator.ErasureLedger(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var entries []struct {
		ErasureID  string `json:"erasure_id"`
		ProjectID  string `json:"project_id"`
		TargetKind string `json:"target_kind"`
		TargetID   string `json:"target_id"`
	}
	if err := json.Unmarshal(ledger, &entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].TargetKind != "session" || entries[0].TargetID != erasable.SessionID || entries[0].ProjectID != projectID || entries[0].ErasureID != result.ErasureID {
		t.Fatalf("the ledger must hold one entry of kind session naming the erased id: %s", ledger)
	}
	var ledgerRowsHoldingContent int
	if err := deployment.AdminPool.QueryRow(ctx, `SELECT pg_catalog.count(*) FROM engram.erasure AS e WHERE pg_catalog.to_jsonb(e)::text ILIKE '%' || $1 || '%'`, erasedMarker).Scan(&ledgerRowsHoldingContent); err != nil {
		t.Fatal(err)
	}
	if ledgerRowsHoldingContent != 0 || strings.Contains(string(ledger), erasedMarker) {
		t.Fatalf("the ledger must hold no erased content: %s", ledger)
	}
	if _, err := deployment.Administrator.Erase(ctx, target); err == nil {
		t.Fatal("erasing an absent session must fail")
	}

	// Restore the older backup under another name: the session is back.
	inContainer(t, cluster, "createdb", "-h", "127.0.0.1", "-U", cluster.User, restoredName)
	inContainer(t, cluster, "pg_restore", "-h", "127.0.0.1", "-U", cluster.User, "-d", restoredName, "--exit-on-error", dumpPath)
	restored, err := pgx.Connect(ctx, cluster.DSN(cluster.User, cluster.Password, restoredName, "disable"))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close(ctx)
	if sessionCount, eventCount := storedSessionRows(t, restored, projectID, erasable.SessionID); sessionCount != 1 || eventCount != 3 {
		t.Fatalf("control: the restored backup must hold the erased session again, has %d session rows and %d events", sessionCount, eventCount)
	}
	reapplied, err := admin.New(restored).ReapplyErasures(ctx, ledger)
	if err != nil || reapplied.Entries != 1 || reapplied.ErasedAgain != 1 {
		t.Fatalf("reapply: %s err=%v", encodedJSON(t, reapplied), err)
	}
	if sessionCount, eventCount := storedSessionRows(t, restored, projectID, erasable.SessionID); sessionCount != 0 || eventCount != 0 {
		t.Fatalf("after reapplying the ledger the session must be gone again: %d session rows and %d events", sessionCount, eventCount)
	}
	if sessionCount, eventCount := storedSessionRows(t, restored, projectID, kept.SessionID); sessionCount != 1 || eventCount != 3 {
		t.Fatalf("reapplying must keep the other session: %d session rows and %d events", sessionCount, eventCount)
	}
	if restoredLedger, err := admin.New(restored).ErasureLedger(ctx); err != nil || !strings.Contains(string(restoredLedger), erasable.SessionID) {
		t.Fatalf("the restored database must carry the ledger entry: %s err=%v", restoredLedger, err)
	}
	if again, err := admin.New(restored).ReapplyErasures(ctx, ledger); err != nil || again.ErasedAgain != 0 {
		t.Fatalf("second reapply: %s err=%v", encodedJSON(t, again), err)
	}
}

func TestWholeProjectErasureAlsoRemovesSessions(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	erasedClient, erasedProjectID := fixture.mustEnrol(t, "to-erase")
	keptClient, keptProjectID := fixture.mustEnrol(t, "to-keep")
	marker := canary("wholeproject")
	for _, agentSessionID := range []string{"first", "second"} {
		mustRecordEvents(t, erasedClient, "claude-code", agentSessionID,
			sessionEvent(1, "prompt", "prompt "+marker, nil), shellEvent(2, "tool_succeeded", "make "+marker), shellEvent(3, "tool_failed", "failed "+marker))
	}
	if _, err := erasedClient.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "case " + marker}); err != nil {
		t.Fatal(err)
	}
	mustRecordEvents(t, keptClient, "claude-code", "first", sessionEvent(1, "prompt", "kept", nil), shellEvent(2, "tool_succeeded", "make"))

	result, err := deployment.Administrator.Erase(ctx, admin.ErasureTarget{WorkspaceID: fixture.WorkspaceID, ProjectID: erasedProjectID, Kind: "project", TargetID: erasedProjectID})
	if err != nil {
		t.Fatalf("erase project: %v", err)
	}
	if result.Removed["agent_session"] != 2 || result.Removed["session_event"] != 6 || result.Removed["work_case"] != 1 {
		t.Fatalf("the removed counts must include the sessions, their events and the case: %s", encodedJSON(t, result))
	}
	if sessionCount, eventCount := storedSessionRows(t, deployment.AdminPool, erasedProjectID, ""); sessionCount != 0 || eventCount != 0 {
		t.Fatalf("the erased project still has %d sessions and %d events", sessionCount, eventCount)
	}
	if sessionCount, eventCount := storedSessionRows(t, deployment.AdminPool, keptProjectID, ""); sessionCount != 1 || eventCount != 2 {
		t.Fatalf("the other project must be untouched: %d sessions and %d events", sessionCount, eventCount)
	}
	if list, err := erasedClient.ListSessions(ctx, pgengram.ListSessionsInput{}); err != nil || len(list.Sessions) != 0 {
		t.Fatalf("the erased project lists no sessions: %s err=%v", encodedJSON(t, list), err)
	}
	// The emptied project still records.
	if again := mustRecordEvents(t, erasedClient, "claude-code", "first", sessionEvent(1, "prompt", "fresh start", nil)); again.Accepted != 1 {
		t.Fatalf("an erased project must accept new events: %+v", again)
	}
}

func TestExportIncludesSessionsAndEvents(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	exportedClient, exportedProjectID := fixture.mustEnrol(t, "exported")
	otherClient, otherProjectID := fixture.mustEnrol(t, "other")
	exportedMarker, otherMarker := canary("exported"), canary("notexported")
	exportedSession := mustRecordEvents(t, exportedClient, "claude-code", "shared-id",
		sessionEvent(1, "prompt", "prompt "+exportedMarker, nil), shellEvent(2, "tool_succeeded", "make"), shellEvent(3, "tool_failed", "failed "+exportedMarker))
	otherSession := mustRecordEvents(t, otherClient, "claude-code", "shared-id",
		sessionEvent(1, "prompt", "prompt "+otherMarker, nil), shellEvent(2, "tool_failed", "failed "+otherMarker))

	recordsByTable := map[string]int{}
	var exported strings.Builder
	recordCount, err := deployment.Administrator.ExportProject(ctx, fixture.WorkspaceID, exportedProjectID, func(record json.RawMessage) error {
		var parsed struct {
			Table string `json:"table"`
			Row   struct {
				ProjectID string `json:"project_id"`
				SessionID string `json:"session_id"`
			} `json:"row"`
		}
		if err := json.Unmarshal(record, &parsed); err != nil {
			return err
		}
		recordsByTable[parsed.Table]++
		if parsed.Table == "agent_session" || parsed.Table == "session_event" {
			if parsed.Row.ProjectID != exportedProjectID || parsed.Row.SessionID != exportedSession.SessionID {
				t.Errorf("%s record of another project or session exported: %s", parsed.Table, record)
			}
		}
		exported.Write(record)
		return nil
	})
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if recordsByTable["agent_session"] != 1 || recordsByTable["session_event"] != 3 {
		t.Fatalf("want 1 agent_session and 3 session_event records, got %v (records=%d)", recordsByTable, recordCount)
	}
	if !strings.Contains(exported.String(), exportedMarker) {
		t.Fatal("the export must hold the project's recorded text")
	}
	if strings.Contains(exported.String(), otherMarker) || strings.Contains(exported.String(), otherProjectID) || strings.Contains(exported.String(), otherSession.SessionID) {
		t.Fatal("the export holds another project's session")
	}
}

func TestRuntimeLoginCannotDeleteOrUpdateSessionEvents(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	client, projectID := fixture.mustEnrol(t, "alpha")
	marker := canary("immutable")
	recorded := mustRecordEvents(t, client, "claude-code", "immutable", sessionEvent(1, "prompt", marker, nil), shellEvent(2, "tool_succeeded", "make"))

	connection, err := fixture.Login.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()
	// Pinning the project by hand, as the API does, must not help.
	if _, err := connection.Exec(ctx, `SELECT set_config('engram.pinned_project', $1, false)`, projectID); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`DELETE FROM engram.session_event`,
		`UPDATE engram.session_event SET summary = 'tampered'`,
		`TRUNCATE engram.session_event`,
		`DELETE FROM engram.agent_session`,
		`UPDATE engram.agent_session SET event_count = 0`,
	} {
		if _, err := connection.Exec(ctx, statement); !isSQLState(err, "42501") {
			t.Fatalf("%q as a runtime login must be refused with 42501, got %v", statement, err)
		}
	}
	detail, err := client.GetSession(ctx, pgengram.GetSessionInput{SessionID: recorded.SessionID})
	if err != nil || len(detail.Events) != 2 || detail.Events[0].Summary != marker || detail.Session.EventCount != 2 {
		t.Fatalf("the events must be unchanged: %s err=%v", encodedJSON(t, detail), err)
	}
}
