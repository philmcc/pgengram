package sender

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/agentstore"
	"github.com/philmcc/pgengram/internal/capture"
	"github.com/philmcc/pgengram/internal/capture/spool"
)

const (
	agentKindClaudeCode = "claude-code"
	agentKindCodex      = "codex"
	// secretConnectionText must never reach the state file.
	secretConnectionText = "postgres://user:pw@host"
)

// recordedCall is one RecordEvents call seen by the fake session.
type recordedCall struct {
	AgentKind       string
	ProjectID       string
	AgentSessionID  string
	ClientSequences []int64
	EventKinds      []string
}

// fakeAgentSession is an in-memory AgentSession. It records every call and
// behaves like the database: an event already stored for a project and
// session counts as a duplicate, not as accepted.
type fakeAgentSession struct {
	mutex sync.Mutex

	agentKind string
	// enrolCalls are the EnrolProject inputs in order.
	enrolCalls []pgengram.EnrolProjectInput
	// recordCalls are all RecordEvents calls in order, failed ones included.
	recordCalls []recordedCall
	// storedSequences holds "<project id>|<session id>|<sequence>" of every
	// accepted event, in acceptance order.
	storedSequences []string
	stored          map[string]bool
	// duplicateEvents counts events the database had already stored.
	duplicateEvents int

	// failRecord, when set, decides whether a call fails. Returning nil lets
	// the call succeed.
	failRecord func(call recordedCall) error
	// failEnrol, when set, decides whether an enrolment fails.
	failEnrol func(input pgengram.EnrolProjectInput) error
	// recordDelay makes each call slow, to widen races.
	recordDelay time.Duration
	// enrolmentGeneration is bumped to make later enrolments return new ids.
	enrolmentGeneration int
	knownProjects       map[string]bool
}

func newFakeAgentSession(agentKind string) *fakeAgentSession {
	return &fakeAgentSession{agentKind: agentKind, stored: map[string]bool{}, knownProjects: map[string]bool{}}
}

func (f *fakeAgentSession) projectIDFor(projectKey string) string {
	return fmt.Sprintf("project-id-%d-of-%s", f.enrolmentGeneration, projectKey)
}

func (f *fakeAgentSession) EnrolProject(_ context.Context, input pgengram.EnrolProjectInput) (*pgengram.EnrolledProject, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.enrolCalls = append(f.enrolCalls, input)
	if f.failEnrol != nil {
		if err := f.failEnrol(input); err != nil {
			return nil, err
		}
	}
	projectID := f.projectIDFor(input.ProjectKey)
	created := !f.knownProjects[projectID]
	f.knownProjects[projectID] = true
	return &pgengram.EnrolledProject{ProjectID: projectID, Created: created}, nil
}

func (f *fakeAgentSession) RecordEvents(_ context.Context, projectID string, input pgengram.RecordEventsInput) (*pgengram.RecordEventsResult, error) {
	call := recordedCall{AgentKind: input.AgentKind, ProjectID: projectID, AgentSessionID: input.AgentSessionID}
	for _, encodedEvent := range input.Events {
		var event capture.Event
		if err := json.Unmarshal(encodedEvent, &event); err != nil {
			return nil, &pgengram.ValidationError{Message: "event is not JSON"}
		}
		call.ClientSequences = append(call.ClientSequences, event.ClientSequence)
		call.EventKinds = append(call.EventKinds, event.EventKind)
	}
	if f.recordDelay > 0 {
		time.Sleep(f.recordDelay)
	}
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.recordCalls = append(f.recordCalls, call)
	if f.failRecord != nil {
		if err := f.failRecord(call); err != nil {
			return nil, err
		}
	}
	result := &pgengram.RecordEventsResult{SessionID: "database-session"}
	for _, sequence := range call.ClientSequences {
		storedKey := fmt.Sprintf("%s|%s|%d", projectID, input.AgentSessionID, sequence)
		if f.stored[storedKey] {
			result.Duplicates++
			f.duplicateEvents++
			continue
		}
		f.stored[storedKey] = true
		f.storedSequences = append(f.storedSequences, storedKey)
		result.Accepted++
	}
	return result, nil
}

func (f *fakeAgentSession) snapshotRecordCalls() []recordedCall {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return append([]recordedCall(nil), f.recordCalls...)
}

func (f *fakeAgentSession) snapshotEnrolCalls() []pgengram.EnrolProjectInput {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return append([]pgengram.EnrolProjectInput(nil), f.enrolCalls...)
}

func (f *fakeAgentSession) snapshotStoredSequences() []string {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return append([]string(nil), f.storedSequences...)
}

// fakeClock is a manually advanced clock.
type fakeClock struct {
	mutex   sync.Mutex
	current time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.current
}

func (c *fakeClock) Advance(duration time.Duration) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.current = c.current.Add(duration)
}

// senderFixture is a store, a queue, fake sessions per agent kind and a
// sender wired to them.
type senderFixture struct {
	t        *testing.T
	store    *agentstore.Store
	queue    *spool.Queue
	clock    *fakeClock
	sender   *Sender
	sessions map[string]*fakeAgentSession

	mutex          sync.Mutex
	connectCalls   map[string]int
	closeCalls     map[string]int
	connectFailure map[string]error
}

func newSenderFixture(t *testing.T, installedAgentKinds ...string) *senderFixture {
	t.Helper()
	store, err := agentstore.Open(filepath.Join(t.TempDir(), "pgengram"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	queue, err := spool.Open(store.SpoolDirectory())
	if err != nil {
		t.Fatalf("open queue: %v", err)
	}
	fixture := &senderFixture{t: t, store: store, queue: queue,
		clock:    &fakeClock{current: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)},
		sessions: map[string]*fakeAgentSession{}, connectCalls: map[string]int{}, closeCalls: map[string]int{},
		connectFailure: map[string]error{}}
	for _, agentKind := range installedAgentKinds {
		if err := store.SaveProfile(&agentstore.Profile{AgentKind: agentKind, DeviceID: "device-1", DeploymentID: "deployment-1"}); err != nil {
			t.Fatalf("save profile: %v", err)
		}
		fixture.sessions[agentKind] = newFakeAgentSession(agentKind)
	}
	fixture.sender = &Sender{Store: store, Now: fixture.clock.Now, Connect: fixture.connect}
	return fixture
}

func (f *senderFixture) connect(_ context.Context, profile *agentstore.Profile) (AgentSession, func(), error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.connectCalls[profile.AgentKind]++
	if err := f.connectFailure[profile.AgentKind]; err != nil {
		return nil, nil, err
	}
	agentKind := profile.AgentKind
	return f.sessions[agentKind], func() {
		f.mutex.Lock()
		defer f.mutex.Unlock()
		f.closeCalls[agentKind]++
	}, nil
}

// appendEvent queues one event and returns its client sequence.
func (f *senderFixture) appendEvent(agentKind, agentSessionID, projectKey, eventKind string) int64 {
	f.t.Helper()
	sequence, err := f.queue.Append(&capture.Event{
		AgentKind: agentKind, AgentSessionID: agentSessionID, EventKind: eventKind, OccurredAt: time.Now().UTC(),
		ProjectKey: projectKey, ProjectTitle: "title of " + projectKey, Summary: "summary of " + eventKind,
	})
	if err != nil {
		f.t.Fatalf("append event: %v", err)
	}
	return sequence
}

func (f *senderFixture) appendEvents(agentKind, agentSessionID, projectKey string, count int) {
	f.t.Helper()
	for index := 0; index < count; index++ {
		f.appendEvent(agentKind, agentSessionID, projectKey, capture.KindToolSucceeded)
	}
}

func (f *senderFixture) flush() *Report {
	f.t.Helper()
	report, err := f.sender.Flush(context.Background())
	if err != nil {
		f.t.Fatalf("Flush: %v", err)
	}
	return report
}

func (f *senderFixture) pendingEvents() int {
	f.t.Helper()
	stats, err := f.queue.Stats()
	if err != nil {
		f.t.Fatalf("queue stats: %v", err)
	}
	return stats.PendingEvents
}

func (f *senderFixture) stateFileBytes() []byte {
	f.t.Helper()
	contents, err := os.ReadFile(f.store.SenderStatePath())
	if err != nil {
		f.t.Fatalf("read sender state file: %v", err)
	}
	return contents
}

func sequenceRange(first, last int64) []int64 {
	var sequences []int64
	for sequence := first; sequence <= last; sequence++ {
		sequences = append(sequences, sequence)
	}
	return sequences
}

// sequencesBySession concatenates the client sequences of the successful or
// failed calls for each session, in call order.
func sequencesBySession(calls []recordedCall) map[string][]int64 {
	bySession := map[string][]int64{}
	for _, call := range calls {
		bySession[call.AgentSessionID] = append(bySession[call.AgentSessionID], call.ClientSequences...)
	}
	return bySession
}

func TestFlushDeliversTheEventsOfTwoSessionsInClientOrderAcknowledgesThemAndASecondFlushSendsNothing(t *testing.T) {
	fixture := newSenderFixture(t, agentKindClaudeCode)
	fixture.appendEvent(agentKindClaudeCode, "session-one", "git:aaa", capture.KindSessionStarted)
	fixture.appendEvent(agentKindClaudeCode, "session-two", "git:aaa", capture.KindSessionStarted)
	fixture.appendEvents(agentKindClaudeCode, "session-one", "git:aaa", 3)
	fixture.appendEvents(agentKindClaudeCode, "session-two", "git:aaa", 2)
	fixture.appendEvent(agentKindClaudeCode, "session-one", "git:aaa", capture.KindTurnEnded)

	report := fixture.flush()
	if report.EventsDelivered != 8 || report.ErrorCode != "" || report.AlreadyRunning || report.BackingOff || report.EventsRejected != 0 {
		t.Errorf("first flush report = %+v, want 8 delivered and no error", report)
	}
	if report.ProjectsCreated != 1 {
		t.Errorf("ProjectsCreated = %d, want 1", report.ProjectsCreated)
	}
	session := fixture.sessions[agentKindClaudeCode]
	calls := session.snapshotRecordCalls()
	expectedBySession := map[string][]int64{"session-one": sequenceRange(1, 5), "session-two": sequenceRange(1, 3)}
	if actualBySession := sequencesBySession(calls); !reflect.DeepEqual(actualBySession, expectedBySession) {
		t.Errorf("sequences sent per session = %v, want %v", actualBySession, expectedBySession)
	}
	for _, call := range calls {
		if call.AgentKind != agentKindClaudeCode || call.ProjectID != session.projectIDFor("git:aaa") {
			t.Errorf("call %+v went to the wrong agent kind or project", call)
		}
	}
	if pending := fixture.pendingEvents(); pending != 0 {
		t.Errorf("%d events are still pending after a successful flush", pending)
	}
	if fixture.closeCalls[agentKindClaudeCode] != fixture.connectCalls[agentKindClaudeCode] || fixture.connectCalls[agentKindClaudeCode] != 1 {
		t.Errorf("connected %d times and closed %d times, want once each", fixture.connectCalls[agentKindClaudeCode], fixture.closeCalls[agentKindClaudeCode])
	}

	secondReport := fixture.flush()
	if secondReport.EventsDelivered != 0 || secondReport.EventsDuplicate != 0 || secondReport.ErrorCode != "" {
		t.Errorf("second flush report = %+v, want nothing sent", secondReport)
	}
	if callsAfterSecondFlush := session.snapshotRecordCalls(); len(callsAfterSecondFlush) != len(calls) {
		t.Errorf("the second flush made %d more calls, want none", len(callsAfterSecondFlush)-len(calls))
	}
	state := LoadState(fixture.store)
	if state.EventsDelivered != 8 || state.ConsecutiveFailures != 0 || state.LastSuccessAt == nil {
		t.Errorf("state after success = %+v", state)
	}
}

func TestFlushSendsA450EventSessionInThreeCallsOfAtMost200EventsInOrder(t *testing.T) {
	fixture := newSenderFixture(t, agentKindClaudeCode)
	fixture.appendEvents(agentKindClaudeCode, "long-session", "git:aaa", 450)

	report := fixture.flush()
	if report.EventsDelivered != 450 || report.ErrorCode != "" {
		t.Fatalf("report = %+v, want 450 delivered", report)
	}
	calls := fixture.sessions[agentKindClaudeCode].snapshotRecordCalls()
	if len(calls) != 3 {
		t.Fatalf("%d calls were made, want 3", len(calls))
	}
	expectedBatches := [][]int64{sequenceRange(1, 200), sequenceRange(201, 400), sequenceRange(401, 450)}
	for index, call := range calls {
		if len(call.ClientSequences) > capture.MaximumEventsPerBatch {
			t.Errorf("call %d carried %d events, more than %d", index, len(call.ClientSequences), capture.MaximumEventsPerBatch)
		}
		if !reflect.DeepEqual(call.ClientSequences, expectedBatches[index]) {
			t.Errorf("call %d carried sequences %d..%d (%d events), want %d..%d", index, call.ClientSequences[0],
				call.ClientSequences[len(call.ClientSequences)-1], len(call.ClientSequences),
				expectedBatches[index][0], expectedBatches[index][len(expectedBatches[index])-1])
		}
	}
	if pending := fixture.pendingEvents(); pending != 0 {
		t.Errorf("%d events still pending", pending)
	}
}

func TestFlushWhenTheDatabaseIsUnavailableAcknowledgesNothingAndRecordsAFiveSecondBackOffWithOnlyAnErrorCode(t *testing.T) {
	fixture := newSenderFixture(t, agentKindClaudeCode)
	fixture.appendEvents(agentKindClaudeCode, "session-one", "git:aaa", 3)
	session := fixture.sessions[agentKindClaudeCode]
	session.failRecord = func(recordedCall) error {
		return fmt.Errorf("%w: dial %s refused", pgengram.ErrDatabaseUnavailable, secretConnectionText)
	}

	startedAt := fixture.clock.Now()
	report := fixture.flush()
	if report.ErrorCode != "database_unavailable" || report.EventsDelivered != 0 {
		t.Errorf("report = %+v, want error code database_unavailable and nothing delivered", report)
	}
	if pending := fixture.pendingEvents(); pending != 3 {
		t.Errorf("%d events pending after a failed flush, want all 3", pending)
	}
	state := LoadState(fixture.store)
	if state.ConsecutiveFailures != 1 {
		t.Errorf("ConsecutiveFailures = %d, want 1", state.ConsecutiveFailures)
	}
	if state.LastErrorCode != "database_unavailable" {
		t.Errorf("LastErrorCode = %q, want database_unavailable", state.LastErrorCode)
	}
	if state.NextAttemptAt == nil || !state.NextAttemptAt.Equal(startedAt.Add(5*time.Second)) {
		t.Errorf("NextAttemptAt = %v, want 5 s after %v", state.NextAttemptAt, startedAt)
	}
	if state.LastErrorAt == nil || !state.LastErrorAt.Equal(startedAt) {
		t.Errorf("LastErrorAt = %v, want %v", state.LastErrorAt, startedAt)
	}

	// Before the back-off has passed: no call is made.
	callsBefore := len(session.snapshotRecordCalls())
	connectsBefore := fixture.connectCalls[agentKindClaudeCode]
	fixture.clock.Advance(4 * time.Second)
	backingOffReport := fixture.flush()
	if !backingOffReport.BackingOff {
		t.Errorf("report 4 s after a failure = %+v, want BackingOff", backingOffReport)
	}
	if len(session.snapshotRecordCalls()) != callsBefore || fixture.connectCalls[agentKindClaudeCode] != connectsBefore {
		t.Errorf("a flush during the back-off contacted the database")
	}
	if stateDuringBackOff := LoadState(fixture.store); stateDuringBackOff.ConsecutiveFailures != 1 {
		t.Errorf("a skipped flush changed ConsecutiveFailures to %d", stateDuringBackOff.ConsecutiveFailures)
	}

	// IgnoreBackOff sends anyway.
	fixture.sender.IgnoreBackOff = true
	forcedReport := fixture.flush()
	if forcedReport.BackingOff || len(session.snapshotRecordCalls()) != callsBefore+1 {
		t.Errorf("IgnoreBackOff did not send: report %+v, %d calls", forcedReport, len(session.snapshotRecordCalls())-callsBefore)
	}
	if pending := fixture.pendingEvents(); pending != 3 {
		t.Errorf("%d events pending, want all 3", pending)
	}
}

func TestFlushBackOffDoublesAfterEachFailureIsCappedAtFiveMinutesAndALaterSuccessDeliversEverythingExactlyOnceInOrder(t *testing.T) {
	fixture := newSenderFixture(t, agentKindClaudeCode)
	fixture.appendEvents(agentKindClaudeCode, "session-one", "git:aaa", 7)
	session := fixture.sessions[agentKindClaudeCode]
	session.failRecord = func(recordedCall) error { return pgengram.ErrDatabaseUnavailable }

	expectedBackOffs := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second,
		160 * time.Second, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute}
	// Go on well past the cap, including past any shift overflow.
	for len(expectedBackOffs) < 80 {
		expectedBackOffs = append(expectedBackOffs, 5*time.Minute)
	}
	for failureNumber, expectedBackOff := range expectedBackOffs {
		attemptedAt := fixture.clock.Now()
		report := fixture.flush()
		if report.BackingOff || report.ErrorCode != "database_unavailable" {
			t.Fatalf("failure %d: report = %+v, want an attempt that fails", failureNumber+1, report)
		}
		state := LoadState(fixture.store)
		if state.ConsecutiveFailures != failureNumber+1 {
			t.Fatalf("failure %d: ConsecutiveFailures = %d", failureNumber+1, state.ConsecutiveFailures)
		}
		if state.NextAttemptAt == nil {
			t.Fatalf("failure %d: no NextAttemptAt", failureNumber+1)
		}
		if actualBackOff := state.NextAttemptAt.Sub(attemptedAt); actualBackOff != expectedBackOff {
			t.Fatalf("failure %d: back-off = %v, want %v", failureNumber+1, actualBackOff, expectedBackOff)
		}
		// One second before the time: still backing off.
		fixture.clock.Advance(expectedBackOff - time.Second)
		if earlyReport := fixture.flush(); !earlyReport.BackingOff {
			t.Fatalf("failure %d: a flush one second early was not held back: %+v", failureNumber+1, earlyReport)
		}
		fixture.clock.Advance(time.Second)
	}
	if pending := fixture.pendingEvents(); pending != 7 {
		t.Fatalf("%d events pending after repeated failures, want all 7", pending)
	}
	if len(session.snapshotStoredSequences()) != 0 {
		t.Fatalf("events were stored while every call failed")
	}

	session.failRecord = nil
	report := fixture.flush()
	if report.ErrorCode != "" || report.EventsDelivered != 7 || report.EventsDuplicate != 0 {
		t.Errorf("report after recovery = %+v, want 7 delivered", report)
	}
	state := LoadState(fixture.store)
	if state.ConsecutiveFailures != 0 || state.NextAttemptAt != nil || state.LastErrorCode != "" {
		t.Errorf("failure state was not cleared: %+v", state)
	}
	if state.LastSuccessAt == nil || !state.LastSuccessAt.Equal(fixture.clock.Now()) {
		t.Errorf("LastSuccessAt = %v, want %v", state.LastSuccessAt, fixture.clock.Now())
	}
	var expectedStored []string
	for sequence := 1; sequence <= 7; sequence++ {
		expectedStored = append(expectedStored, fmt.Sprintf("%s|session-one|%d", session.projectIDFor("git:aaa"), sequence))
	}
	if actualStored := session.snapshotStoredSequences(); !reflect.DeepEqual(actualStored, expectedStored) {
		t.Errorf("stored events = %v, want each exactly once in order %v", actualStored, expectedStored)
	}
	if session.duplicateEvents != 0 {
		t.Errorf("%d events were sent again after being stored", session.duplicateEvents)
	}
	if pending := fixture.pendingEvents(); pending != 0 {
		t.Errorf("%d events pending after recovery", pending)
	}
	if fixture.flush().BackingOff {
		t.Errorf("the sender is still backing off after a success")
	}
}

func TestFlushWhenAMultiEventBatchFailsValidationSendsEventsSinglyAndSkipsOnlyTheRejectedOne(t *testing.T) {
	fixture := newSenderFixture(t, agentKindClaudeCode)
	fixture.appendEvents(agentKindClaudeCode, "session-one", "git:aaa", 5)
	session := fixture.sessions[agentKindClaudeCode]
	session.failRecord = func(call recordedCall) error {
		for _, sequence := range call.ClientSequences {
			if sequence == 3 {
				return &pgengram.ValidationError{Message: "event 3 has a bad field " + secretConnectionText}
			}
		}
		return nil
	}

	report := fixture.flush()
	if report.EventsRejected != 1 || report.EventsDelivered != 4 || report.ErrorCode != "" {
		t.Errorf("report = %+v, want 4 delivered, 1 rejected and no error", report)
	}
	calls := session.snapshotRecordCalls()
	var callSequences [][]int64
	for _, call := range calls {
		callSequences = append(callSequences, call.ClientSequences)
	}
	expectedCallSequences := [][]int64{{1, 2, 3, 4, 5}, {1}, {2}, {3}, {4}, {5}}
	if !reflect.DeepEqual(callSequences, expectedCallSequences) {
		t.Errorf("calls carried %v, want the batch then single sends %v", callSequences, expectedCallSequences)
	}
	var expectedStored []string
	for _, sequence := range []int{1, 2, 4, 5} {
		expectedStored = append(expectedStored, fmt.Sprintf("%s|session-one|%d", session.projectIDFor("git:aaa"), sequence))
	}
	if actualStored := session.snapshotStoredSequences(); !reflect.DeepEqual(actualStored, expectedStored) {
		t.Errorf("stored events = %v, want %v", actualStored, expectedStored)
	}
	if pending := fixture.pendingEvents(); pending != 0 {
		t.Errorf("%d events pending; the rejected event must not block the queue", pending)
	}
	state := LoadState(fixture.store)
	if state.EventsRejected != 1 || state.EventsDelivered != 4 || state.ConsecutiveFailures != 0 {
		t.Errorf("state = %+v, want 1 rejected, 4 delivered, no failure", state)
	}
	if strings.Contains(string(fixture.stateFileBytes()), secretConnectionText) {
		t.Errorf("the state file holds the text of a validation error")
	}
}

func TestFlushWhenASingleSendFailsForAnotherReasonDuringTheValidationFallbackKeepsTheBatchQueued(t *testing.T) {
	fixture := newSenderFixture(t, agentKindClaudeCode)
	fixture.appendEvents(agentKindClaudeCode, "session-one", "git:aaa", 4)
	session := fixture.sessions[agentKindClaudeCode]
	session.failRecord = func(call recordedCall) error {
		if len(call.ClientSequences) > 1 {
			return &pgengram.ValidationError{Message: "one event is bad"}
		}
		if call.ClientSequences[0] == 3 {
			return pgengram.ErrDatabaseUnavailable
		}
		return nil
	}
	report := fixture.flush()
	if report.ErrorCode != "database_unavailable" {
		t.Errorf("report = %+v, want database_unavailable", report)
	}
	if pending := fixture.pendingEvents(); pending != 4 {
		t.Errorf("%d events pending, want the whole batch kept for a retry", pending)
	}
}

func TestFlushOfASessionAlternatingBetweenTwoProjectsEnrolsEachOnceSendsEachRunToItsProjectAndTellsBothTheSessionEnded(t *testing.T) {
	fixture := newSenderFixture(t, agentKindClaudeCode)
	const projectKeyA, projectKeyB = "git:aaa", "git:bbb"
	fixture.appendEvent(agentKindClaudeCode, "session-one", projectKeyA, capture.KindSessionStarted) // 1
	fixture.appendEvent(agentKindClaudeCode, "session-one", projectKeyB, capture.KindToolSucceeded)  // 2
	fixture.appendEvent(agentKindClaudeCode, "session-one", projectKeyB, capture.KindToolSucceeded)  // 3
	fixture.appendEvent(agentKindClaudeCode, "session-one", projectKeyA, capture.KindToolSucceeded)  // 4
	fixture.appendEvent(agentKindClaudeCode, "session-one", projectKeyB, capture.KindToolFailed)     // 5
	fixture.appendEvent(agentKindClaudeCode, "session-one", projectKeyA, capture.KindSessionEnded)   // 6

	report := fixture.flush()
	if report.ErrorCode != "" || report.EventsDelivered != 6 {
		t.Errorf("report = %+v, want 6 delivered (the copy of the session end is not counted)", report)
	}
	if report.ProjectsCreated != 2 {
		t.Errorf("ProjectsCreated = %d, want 2", report.ProjectsCreated)
	}
	session := fixture.sessions[agentKindClaudeCode]
	projectIDA, projectIDB := session.projectIDFor(projectKeyA), session.projectIDFor(projectKeyB)

	enrolCalls := session.snapshotEnrolCalls()
	expectedEnrolCalls := []pgengram.EnrolProjectInput{
		{ProjectKey: projectKeyA, ProjectTitle: "title of " + projectKeyA},
		{ProjectKey: projectKeyB, ProjectTitle: "title of " + projectKeyB},
	}
	if !reflect.DeepEqual(enrolCalls, expectedEnrolCalls) {
		t.Errorf("enrol calls = %+v, want each project once: %+v", enrolCalls, expectedEnrolCalls)
	}

	type projectAndSequences struct {
		ProjectID string
		Sequences []int64
	}
	var actualCalls []projectAndSequences
	for _, call := range session.snapshotRecordCalls() {
		actualCalls = append(actualCalls, projectAndSequences{call.ProjectID, call.ClientSequences})
	}
	expectedCalls := []projectAndSequences{
		{projectIDA, []int64{1}}, {projectIDB, []int64{2, 3}}, {projectIDA, []int64{4}}, {projectIDB, []int64{5}}, {projectIDA, []int64{6}},
		{projectIDB, []int64{6}}, // the session end, also told to the other project
	}
	if !reflect.DeepEqual(actualCalls, expectedCalls) {
		t.Errorf("record calls = %+v\nwant %+v", actualCalls, expectedCalls)
	}
	lastCall := session.snapshotRecordCalls()[len(expectedCalls)-1]
	if !reflect.DeepEqual(lastCall.EventKinds, []string{capture.KindSessionEnded}) {
		t.Errorf("the extra call to the other project carried %v, want the session_ended event", lastCall.EventKinds)
	}
	if pending := fixture.pendingEvents(); pending != 0 {
		t.Errorf("%d events pending", pending)
	}

	// The enrolments are cached in the state across flushes.
	state := LoadState(fixture.store)
	expectedProjects := map[string]string{agentKindClaudeCode + "|" + projectKeyA: projectIDA, agentKindClaudeCode + "|" + projectKeyB: projectIDB}
	if !reflect.DeepEqual(state.Projects, expectedProjects) {
		t.Errorf("cached projects = %v, want %v", state.Projects, expectedProjects)
	}
	if len(state.SessionProjects) != 0 {
		t.Errorf("the ended session's project list was kept in the state: %v", state.SessionProjects)
	}
	fixture.appendEvent(agentKindClaudeCode, "session-two", projectKeyB, capture.KindSessionStarted)
	fixture.appendEvent(agentKindClaudeCode, "session-two", projectKeyA, capture.KindToolSucceeded)
	if secondReport := fixture.flush(); secondReport.EventsDelivered != 2 || secondReport.ProjectsCreated != 0 {
		t.Errorf("second flush report = %+v, want 2 delivered and no project created", secondReport)
	}
	if enrolCallsAfter := session.snapshotEnrolCalls(); len(enrolCallsAfter) != 2 {
		t.Errorf("%d enrol calls after a second flush, want still 2 (cached)", len(enrolCallsAfter))
	}
}

func TestFlushTellsAProjectTouchedInAnEarlierFlushThatTheSessionEndedInALaterFlush(t *testing.T) {
	fixture := newSenderFixture(t, agentKindClaudeCode)
	const projectKeyA, projectKeyB = "git:aaa", "git:bbb"
	fixture.appendEvent(agentKindClaudeCode, "session-one", projectKeyB, capture.KindSessionStarted) // 1
	fixture.appendEvent(agentKindClaudeCode, "session-one", projectKeyA, capture.KindToolSucceeded)  // 2
	if report := fixture.flush(); report.EventsDelivered != 2 {
		t.Fatalf("first flush report = %+v", report)
	}
	fixture.appendEvent(agentKindClaudeCode, "session-one", projectKeyA, capture.KindSessionEnded) // 3
	if report := fixture.flush(); report.EventsDelivered != 1 || report.ErrorCode != "" {
		t.Fatalf("second flush report = %+v", report)
	}
	session := fixture.sessions[agentKindClaudeCode]
	endedInProject := map[string]bool{}
	for _, call := range session.snapshotRecordCalls() {
		for _, eventKind := range call.EventKinds {
			if eventKind == capture.KindSessionEnded {
				endedInProject[call.ProjectID] = true
			}
		}
	}
	if !endedInProject[session.projectIDFor(projectKeyA)] || !endedInProject[session.projectIDFor(projectKeyB)] {
		t.Errorf("session_ended reached projects %v, want both", endedInProject)
	}
}

func TestFlushWhenACachedProjectIDIsDeniedForgetsItEnrolsAgainAndRetriesOnce(t *testing.T) {
	fixture := newSenderFixture(t, agentKindClaudeCode)
	session := fixture.sessions[agentKindClaudeCode]
	fixture.appendEvents(agentKindClaudeCode, "session-one", "git:aaa", 2)
	if report := fixture.flush(); report.EventsDelivered != 2 {
		t.Fatalf("first flush report = %+v", report)
	}
	staleProjectID := session.projectIDFor("git:aaa")
	cacheKey := agentKindClaudeCode + "|git:aaa"
	if cached := LoadState(fixture.store).Projects[cacheKey]; cached != staleProjectID {
		t.Fatalf("cached project id = %q, want %q", cached, staleProjectID)
	}

	// The project is erased: the old id is refused, enrolment gives a new one.
	session.mutex.Lock()
	session.enrolmentGeneration++
	session.failRecord = func(call recordedCall) error {
		if call.ProjectID == staleProjectID {
			return fmt.Errorf("%w: %s", pgengram.ErrAccessDenied, secretConnectionText)
		}
		return nil
	}
	session.mutex.Unlock()
	freshProjectID := session.projectIDFor("git:aaa")
	fixture.appendEvents(agentKindClaudeCode, "session-one", "git:aaa", 3)
	callsBefore := len(session.snapshotRecordCalls())

	report := fixture.flush()
	if report.ErrorCode != "" || report.EventsDelivered != 3 {
		t.Errorf("report = %+v, want 3 delivered after enrolling again", report)
	}
	if enrolCalls := session.snapshotEnrolCalls(); len(enrolCalls) != 2 {
		t.Errorf("%d enrol calls, want 2 (the first and one more after the denial)", len(enrolCalls))
	}
	newCalls := session.snapshotRecordCalls()[callsBefore:]
	if len(newCalls) != 2 || newCalls[0].ProjectID != staleProjectID || newCalls[1].ProjectID != freshProjectID {
		t.Fatalf("calls after the denial = %+v, want one to the stale id then one retry to the new id", newCalls)
	}
	if !reflect.DeepEqual(newCalls[1].ClientSequences, []int64{3, 4, 5}) {
		t.Errorf("the retry carried %v, want 3,4,5", newCalls[1].ClientSequences)
	}
	if cached := LoadState(fixture.store).Projects[cacheKey]; cached != freshProjectID {
		t.Errorf("cached project id after the denial = %q, want the new id %q", cached, freshProjectID)
	}
	if pending := fixture.pendingEvents(); pending != 0 {
		t.Errorf("%d events pending", pending)
	}
}

func TestFlushWhenAccessIsStillDeniedAfterEnrollingAgainRetriesOnlyOnceAndKeepsTheEventsQueued(t *testing.T) {
	fixture := newSenderFixture(t, agentKindClaudeCode)
	session := fixture.sessions[agentKindClaudeCode]
	session.failRecord = func(recordedCall) error { return pgengram.ErrAccessDenied }
	fixture.appendEvents(agentKindClaudeCode, "session-one", "git:aaa", 2)

	report := fixture.flush()
	if report.ErrorCode != "access_denied" || report.EventsDelivered != 0 {
		t.Errorf("report = %+v, want access_denied", report)
	}
	if calls := session.snapshotRecordCalls(); len(calls) != 2 {
		t.Errorf("%d record calls, want the attempt and exactly one retry", len(calls))
	}
	if enrolCalls := session.snapshotEnrolCalls(); len(enrolCalls) != 2 {
		t.Errorf("%d enrol calls, want 2", len(enrolCalls))
	}
	if pending := fixture.pendingEvents(); pending != 2 {
		t.Errorf("%d events pending, want both kept", pending)
	}
}

func TestFlushLeavesASegmentOfAnAgentWithNoInstalledProfilePendingAndStillDeliversAnotherAgentsSegment(t *testing.T) {
	fixture := newSenderFixture(t, agentKindClaudeCode)
	// The uninstalled agent's events are older, so they are met first.
	fixture.appendEvents(agentKindCodex, "codex-session", "git:aaa", 4)
	time.Sleep(5 * time.Millisecond)
	fixture.appendEvents(agentKindClaudeCode, "claude-session", "git:aaa", 3)

	report := fixture.flush()
	if report.EventsDelivered != 3 {
		t.Errorf("report = %+v, want the installed agent's 3 events delivered", report)
	}
	session := fixture.sessions[agentKindClaudeCode]
	if actualBySession := sequencesBySession(session.snapshotRecordCalls()); !reflect.DeepEqual(actualBySession, map[string][]int64{"claude-session": {1, 2, 3}}) {
		t.Errorf("sequences sent = %v, want only claude-session 1,2,3", actualBySession)
	}
	if fixture.connectCalls[agentKindCodex] != 0 {
		t.Errorf("the sender connected for an agent that is not installed")
	}
	segments, err := fixture.queue.Pending()
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) != 1 || segments[0].AgentKind != agentKindCodex {
		t.Fatalf("pending segments = %+v, want only the uninstalled agent's", segments)
	}
	if pending := fixture.pendingEvents(); pending != 4 {
		t.Errorf("%d events pending, want the uninstalled agent's 4", pending)
	}
}

func TestFlushWhenTheConnectorFailsForOneAgentKindStillDeliversAnotherAgentsEvents(t *testing.T) {
	fixture := newSenderFixture(t, agentKindClaudeCode, agentKindCodex)
	fixture.connectFailure[agentKindCodex] = fmt.Errorf("%w: cannot reach %s", pgengram.ErrDatabaseUnavailable, secretConnectionText)
	// The unreachable agent's events are older, so its segment is met first.
	fixture.appendEvents(agentKindCodex, "codex-session", "git:aaa", 5)
	time.Sleep(5 * time.Millisecond)
	fixture.appendEvents(agentKindClaudeCode, "claude-session", "git:aaa", 3)

	report := fixture.flush()
	if report.EventsDelivered != 3 || report.ErrorCode != "database_unavailable" {
		t.Errorf("report = %+v, want 3 delivered and the other agent's failure reported", report)
	}
	if stored := fixture.sessions[agentKindClaudeCode].snapshotStoredSequences(); len(stored) != 3 {
		t.Errorf("%d events of the reachable agent were stored, want 3", len(stored))
	}
	if calls := fixture.sessions[agentKindCodex].snapshotRecordCalls(); len(calls) != 0 {
		t.Errorf("events were sent for the agent whose connection failed")
	}
	if pending := fixture.pendingEvents(); pending != 5 {
		t.Errorf("%d events pending, want the unreachable agent's 5", pending)
	}
	if strings.Contains(string(fixture.stateFileBytes()), secretConnectionText) {
		t.Errorf("the state file holds the text of a connection error")
	}

	// Once the connection works its events are delivered in order.
	delete(fixture.connectFailure, agentKindCodex)
	fixture.sender.IgnoreBackOff = true
	if recovered := fixture.flush(); recovered.EventsDelivered != 5 || recovered.ErrorCode != "" {
		t.Errorf("report after the connection recovered = %+v, want 5 delivered", recovered)
	}
	if actualBySession := sequencesBySession(fixture.sessions[agentKindCodex].snapshotRecordCalls()); !reflect.DeepEqual(actualBySession, map[string][]int64{"codex-session": {1, 2, 3, 4, 5}}) {
		t.Errorf("sequences sent after recovery = %v", actualBySession)
	}
}

func TestTwoConcurrentFlushCallsDeliverEachEventExactlyOnce(t *testing.T) {
	for round := 0; round < 5; round++ {
		fixture := newSenderFixture(t, agentKindClaudeCode)
		session := fixture.sessions[agentKindClaudeCode]
		session.recordDelay = 2 * time.Millisecond
		fixture.appendEvents(agentKindClaudeCode, "session-one", "git:aaa", 450)
		fixture.appendEvents(agentKindClaudeCode, "session-two", "git:bbb", 30)

		const concurrentFlushes = 2
		reports := make([]*Report, concurrentFlushes)
		flushErrors := make([]error, concurrentFlushes)
		start := make(chan struct{})
		var waitGroup sync.WaitGroup
		for index := 0; index < concurrentFlushes; index++ {
			waitGroup.Add(1)
			go func() {
				defer waitGroup.Done()
				<-start
				flushSender := &Sender{Store: fixture.store, Now: fixture.clock.Now, Connect: fixture.connect}
				reports[index], flushErrors[index] = flushSender.Flush(context.Background())
			}()
		}
		close(start)
		waitGroup.Wait()

		totalDelivered, alreadyRunningCount := 0, 0
		for index := range reports {
			if flushErrors[index] != nil {
				t.Fatalf("round %d: Flush %d: %v", round, index, flushErrors[index])
			}
			if reports[index].ErrorCode != "" {
				t.Errorf("round %d: Flush %d reported error code %q", round, index, reports[index].ErrorCode)
			}
			totalDelivered += reports[index].EventsDelivered
			if reports[index].AlreadyRunning {
				alreadyRunningCount++
				if reports[index].EventsDelivered != 0 {
					t.Errorf("round %d: a flush that found another running still delivered events", round)
				}
			}
		}
		if alreadyRunningCount == concurrentFlushes {
			t.Errorf("round %d: every flush reported AlreadyRunning; nobody delivered", round)
		}
		if totalDelivered != 480 {
			t.Errorf("round %d: the flushes delivered %d events in total, want 480", round, totalDelivered)
		}
		if session.duplicateEvents != 0 {
			t.Errorf("round %d: %d events were sent more than once", round, session.duplicateEvents)
		}
		sentCount := map[string]int{}
		for _, call := range session.snapshotRecordCalls() {
			for _, sequence := range call.ClientSequences {
				sentCount[fmt.Sprintf("%s|%d", call.AgentSessionID, sequence)]++
			}
		}
		if len(sentCount) != 480 {
			t.Errorf("round %d: %d distinct events were sent, want 480", round, len(sentCount))
		}
		for eventKey, count := range sentCount {
			if count != 1 {
				t.Errorf("round %d: event %s was sent %d times", round, eventKey, count)
			}
		}
		if actualBySession := sequencesBySession(session.snapshotRecordCalls()); !reflect.DeepEqual(actualBySession["session-one"], sequenceRange(1, 450)) ||
			!reflect.DeepEqual(actualBySession["session-two"], sequenceRange(1, 30)) {
			t.Errorf("round %d: events were not sent in order", round)
		}
		if pending := fixture.pendingEvents(); pending != 0 {
			t.Errorf("round %d: %d events pending", round, pending)
		}
	}
}

func TestFlushWhileAnotherSenderHoldsTheLockReportsAlreadyRunningAndSendsNothing(t *testing.T) {
	fixture := newSenderFixture(t, agentKindClaudeCode)
	fixture.appendEvents(agentKindClaudeCode, "session-one", "git:aaa", 2)
	release, locked, err := fixture.queue.TryLockSender()
	if err != nil || !locked {
		t.Fatalf("TryLockSender = %v, %v", locked, err)
	}
	report := fixture.flush()
	release()
	if !report.AlreadyRunning || report.EventsDelivered != 0 || len(fixture.sessions[agentKindClaudeCode].snapshotRecordCalls()) != 0 {
		t.Errorf("report = %+v, want AlreadyRunning and no call", report)
	}
	if afterRelease := fixture.flush(); afterRelease.AlreadyRunning || afterRelease.EventsDelivered != 2 {
		t.Errorf("report after the lock was released = %+v, want 2 delivered", afterRelease)
	}
}

func TestTheStateFileHoldsOnlyErrorCodesNeverTheTextOfAnError(t *testing.T) {
	errorsWithConnectionText := map[string]error{
		"database unavailable": fmt.Errorf("%w: dial %s: connection refused", pgengram.ErrDatabaseUnavailable, secretConnectionText),
		"unclassified error":   errors.New("unexpected failure talking to " + secretConnectionText),
		"validation error":     &pgengram.ValidationError{Message: "bad value near " + secretConnectionText},
		"access denied":        fmt.Errorf("%w for %s", pgengram.ErrAccessDenied, secretConnectionText),
	}
	for name, failure := range errorsWithConnectionText {
		for _, failingStep := range []string{"record", "enrol", "connect"} {
			t.Run(name+" from "+failingStep, func(t *testing.T) {
				fixture := newSenderFixture(t, agentKindClaudeCode)
				fixture.appendEvents(agentKindClaudeCode, "session-one", "git:aaa", 3)
				session := fixture.sessions[agentKindClaudeCode]
				switch failingStep {
				case "record":
					session.failRecord = func(recordedCall) error { return failure }
				case "enrol":
					session.failEnrol = func(pgengram.EnrolProjectInput) error { return failure }
				case "connect":
					fixture.connectFailure[agentKindClaudeCode] = failure
				}
				report := fixture.flush()
				stateBytes := fixture.stateFileBytes()
				for _, forbiddenText := range []string{secretConnectionText, "postgres://", "pw@host", "connection refused", "unexpected failure", "bad value"} {
					if strings.Contains(string(stateBytes), forbiddenText) {
						t.Errorf("the state file contains %q:\n%s", forbiddenText, stateBytes)
					}
				}
				if strings.Contains(report.ErrorCode, "postgres") || strings.ContainsAny(report.ErrorCode, " :/@") {
					t.Errorf("the report's error code %q is not a plain code", report.ErrorCode)
				}
				state := LoadState(fixture.store)
				if state.LastErrorCode != report.ErrorCode {
					t.Errorf("state error code %q differs from the report's %q", state.LastErrorCode, report.ErrorCode)
				}
				if info, err := os.Stat(fixture.store.SenderStatePath()); err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("the state file is not private (mode 0600): %v, %v", info, err)
				}
			})
		}
	}
}

func TestErrorCodeClassifiesErrorsWithoutTheirText(t *testing.T) {
	testCases := []struct {
		failure      error
		expectedCode string
	}{
		{nil, ""},
		{fmt.Errorf("wrapped: %w", pgengram.ErrDatabaseUnavailable), "database_unavailable"},
		{pgengram.ErrAccessDenied, "access_denied"},
		{&pgengram.ValidationError{Message: "x"}, "validation_failed"},
		{fmt.Errorf("%w: codex", agentstore.ErrNotInstalled), "agent_not_installed"},
		{context.DeadlineExceeded, "timed_out"},
		{errors.New("anything else " + secretConnectionText), "send_failed"},
	}
	for _, testCase := range testCases {
		if actualCode := ErrorCode(testCase.failure); actualCode != testCase.expectedCode {
			t.Errorf("ErrorCode(%v) = %q, want %q", testCase.failure, actualCode, testCase.expectedCode)
		}
	}
}
