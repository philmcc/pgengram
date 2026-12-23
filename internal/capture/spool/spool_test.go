package spool

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/philmcc/pgengram/internal/capture"
)

const (
	helperModeEnvironmentName      = "PGENGRAM_SPOOL_TEST_HELPER_MODE"
	helperDirectoryEnvironmentName = "PGENGRAM_SPOOL_TEST_HELPER_DIRECTORY"
	helperCountEnvironmentName     = "PGENGRAM_SPOOL_TEST_HELPER_EVENT_COUNT"
	helperWriterEnvironmentName    = "PGENGRAM_SPOOL_TEST_HELPER_WRITER_NAME"
	helperStartGateEnvironmentName = "PGENGRAM_SPOOL_TEST_HELPER_START_GATE_PATH"
	sharedSessionIdentifier        = "shared-session"
)

// TestMain lets the test binary act as a separate writer process when the
// helper environment variable is set.
func TestMain(m *testing.M) {
	if os.Getenv(helperModeEnvironmentName) == "append" {
		os.Exit(runAppendHelperProcess())
	}
	os.Exit(m.Run())
}

func runAppendHelperProcess() int {
	eventCount, err := strconv.Atoi(os.Getenv(helperCountEnvironmentName))
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper: bad event count:", err)
		return 2
	}
	startGatePath := os.Getenv(helperStartGateEnvironmentName)
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		if _, err := os.Stat(startGatePath); err == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	queue, err := Open(os.Getenv(helperDirectoryEnvironmentName))
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper: open:", err)
		return 2
	}
	for eventIndex := 0; eventIndex < eventCount; eventIndex++ {
		event := newTestEvent("claude-code", sharedSessionIdentifier, capture.KindToolSucceeded)
		event.Summary = fmt.Sprintf("%s event %d", os.Getenv(helperWriterEnvironmentName), eventIndex)
		if _, err := queue.Append(event); err != nil {
			fmt.Fprintln(os.Stderr, "helper: append:", err)
			return 2
		}
	}
	return 0
}

func newTestEvent(agentKind, agentSessionID, eventKind string) *capture.Event {
	return &capture.Event{
		AgentKind:      agentKind,
		AgentSessionID: agentSessionID,
		EventKind:      eventKind,
		OccurredAt:     time.Now().UTC(),
		ProjectKey:     "project-key",
		ProjectTitle:   "Project Title",
		Summary:        "ran a command",
	}
}

func openTestQueue(t *testing.T) (*Queue, string) {
	t.Helper()
	directory := filepath.Join(t.TempDir(), "queue")
	queue, err := Open(directory)
	if err != nil {
		t.Fatalf("Open(%q): %v", directory, err)
	}
	return queue, directory
}

func mustAppend(t *testing.T, queue *Queue, event *capture.Event) int64 {
	t.Helper()
	sequence, err := queue.Append(event)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	return sequence
}

func mustPending(t *testing.T, queue *Queue) []Segment {
	t.Helper()
	segments, err := queue.Pending()
	if err != nil {
		t.Fatalf("Pending: %v", err)
	}
	return segments
}

func mustReadBatch(t *testing.T, queue *Queue, segment Segment, maximum int) ([]capture.Event, Cursor) {
	t.Helper()
	events, cursor, err := queue.ReadBatch(segment, maximum)
	if err != nil {
		t.Fatalf("ReadBatch: %v", err)
	}
	return events, cursor
}

func mustAcknowledge(t *testing.T, queue *Queue, segment Segment, cursor Cursor) {
	t.Helper()
	if err := queue.Acknowledge(segment, cursor); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
}

func onlySegment(t *testing.T, queue *Queue) Segment {
	t.Helper()
	segments := mustPending(t, queue)
	if len(segments) != 1 {
		t.Fatalf("expected exactly 1 pending segment, got %d", len(segments))
	}
	return segments[0]
}

func sequencesOf(events []capture.Event) []int64 {
	sequences := make([]int64, 0, len(events))
	for _, event := range events {
		sequences = append(sequences, event.ClientSequence)
	}
	return sequences
}

func assertSequences(t *testing.T, events []capture.Event, expected ...int64) {
	t.Helper()
	actual := sequencesOf(events)
	if fmt.Sprint(actual) != fmt.Sprint(expected) {
		t.Fatalf("sequences = %v, expected %v", actual, expected)
	}
}

func fileNamesIn(t *testing.T, directory string) []string {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func sessionFileNamesIn(t *testing.T, directory string, agentKind string) []string {
	t.Helper()
	var names []string
	for _, name := range fileNamesIn(t, directory) {
		if strings.HasPrefix(name, agentKind+"-") {
			names = append(names, name)
		}
	}
	return names
}

func setTestClock(t *testing.T, now time.Time) {
	t.Helper()
	original := currentTime
	currentTime = func() time.Time { return now }
	t.Cleanup(func() { currentTime = original })
}

func TestAppend_EightConcurrentProcessesAppendingFiftyEventsEach_ProducesGapFreeSequencesInFileOrder(t *testing.T) {
	const writerProcessCount = 8
	const eventsPerWriter = 50
	_, directory := openTestQueue(t)
	startGatePath := filepath.Join(t.TempDir(), "start")

	commands := make([]*exec.Cmd, 0, writerProcessCount)
	for writerIndex := 0; writerIndex < writerProcessCount; writerIndex++ {
		command := exec.Command(os.Args[0])
		command.Env = append(os.Environ(),
			helperModeEnvironmentName+"=append",
			helperDirectoryEnvironmentName+"="+directory,
			helperCountEnvironmentName+"="+strconv.Itoa(eventsPerWriter),
			helperWriterEnvironmentName+"=writer-"+strconv.Itoa(writerIndex),
			helperStartGateEnvironmentName+"="+startGatePath,
		)
		command.Stderr = os.Stderr
		if err := command.Start(); err != nil {
			t.Fatalf("start writer %d: %v", writerIndex, err)
		}
		commands = append(commands, command)
	}
	if err := os.WriteFile(startGatePath, nil, 0o600); err != nil {
		t.Fatalf("write start gate: %v", err)
	}
	for writerIndex, command := range commands {
		if err := command.Wait(); err != nil {
			t.Fatalf("writer %d failed: %v", writerIndex, err)
		}
	}

	queue, err := Open(directory)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	segment := onlySegment(t, queue)

	segmentFile, err := os.Open(segment.Path)
	if err != nil {
		t.Fatalf("open segment: %v", err)
	}
	defer segmentFile.Close()
	scanner := bufio.NewScanner(segmentFile)
	scanner.Buffer(make([]byte, 0, 128*1024), 128*1024)
	expectedSequence := int64(1)
	eventsPerWriterSeen := map[string]int{}
	for scanner.Scan() {
		var event capture.Event
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatalf("line %d is not valid JSON: %v", expectedSequence, err)
		}
		if event.ClientSequence != expectedSequence {
			t.Fatalf("file line %d holds sequence %d", expectedSequence, event.ClientSequence)
		}
		eventsPerWriterSeen[strings.Fields(event.Summary)[0]]++
		expectedSequence++
	}
	if total := expectedSequence - 1; total != writerProcessCount*eventsPerWriter {
		t.Fatalf("file holds %d events, expected %d", total, writerProcessCount*eventsPerWriter)
	}
	if len(eventsPerWriterSeen) != writerProcessCount {
		t.Fatalf("saw %d writers, expected %d", len(eventsPerWriterSeen), writerProcessCount)
	}
	for writerName, count := range eventsPerWriterSeen {
		if count != eventsPerWriter {
			t.Fatalf("%s wrote %d events, expected %d", writerName, count, eventsPerWriter)
		}
	}

	events, _ := mustReadBatch(t, queue, segment, 1000)
	if len(events) != writerProcessCount*eventsPerWriter {
		t.Fatalf("ReadBatch returned %d events", len(events))
	}
	for eventIndex, event := range events {
		if event.ClientSequence != int64(eventIndex+1) {
			t.Fatalf("ReadBatch event %d has sequence %d", eventIndex, event.ClientSequence)
		}
	}
}

func TestAppend_TwoDifferentSessions_HaveIndependentSequencesStartingAtOne(t *testing.T) {
	queue, _ := openTestQueue(t)
	firstEvent := newTestEvent("claude-code", "session-one", capture.KindPrompt)
	if sequence := mustAppend(t, queue, firstEvent); sequence != 1 || firstEvent.ClientSequence != 1 {
		t.Fatalf("first session first sequence = %d (event field %d)", sequence, firstEvent.ClientSequence)
	}
	if sequence := mustAppend(t, queue, newTestEvent("claude-code", "session-one", capture.KindPrompt)); sequence != 2 {
		t.Fatalf("first session second sequence = %d", sequence)
	}
	if sequence := mustAppend(t, queue, newTestEvent("claude-code", "session-two", capture.KindPrompt)); sequence != 1 {
		t.Fatalf("second session first sequence = %d", sequence)
	}
	if sequence := mustAppend(t, queue, newTestEvent("codex", "session-one", capture.KindPrompt)); sequence != 1 {
		t.Fatalf("same session id under another agent kind first sequence = %d", sequence)
	}
	if sequence := mustAppend(t, queue, newTestEvent("claude-code", "session-one", capture.KindPrompt)); sequence != 3 {
		t.Fatalf("first session third sequence = %d", sequence)
	}
	if segments := mustPending(t, queue); len(segments) != 3 {
		t.Fatalf("expected 3 pending segments, got %d", len(segments))
	}
}

func TestReadBatch_TruncatedTrailingLine_IsIgnoredAndNextAppendKeepsQueueReadableAndOrdered(t *testing.T) {
	queue, _ := openTestQueue(t)
	mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt))
	mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt))
	segment := onlySegment(t, queue)

	segmentFile, err := os.OpenFile(segment.Path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open segment: %v", err)
	}
	if _, err := segmentFile.WriteString(`{"agent_kind":"claude-code","agent_session_id":"session","client_seq":3,"summ`); err != nil {
		t.Fatalf("write partial line: %v", err)
	}
	segmentFile.Close()

	events, _ := mustReadBatch(t, queue, segment, 10)
	assertSequences(t, events, 1, 2)

	if sequence := mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt)); sequence != 3 {
		t.Fatalf("sequence after truncated line = %d, expected 3", sequence)
	}
	events, _ = mustReadBatch(t, queue, onlySegment(t, queue), 10)
	assertSequences(t, events, 1, 2, 3)

	content, err := os.ReadFile(segment.Path)
	if err != nil {
		t.Fatalf("read segment: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
	if len(lines) != 3 || !strings.HasSuffix(string(content), "\n") {
		t.Fatalf("segment should hold 3 newline-terminated lines, got %q", content)
	}
	for _, line := range lines {
		if !json.Valid([]byte(line)) {
			t.Fatalf("segment line is not valid JSON: %q", line)
		}
	}
}

func TestAppend_EventWrittenButStateNotUpdated_NextAppendDoesNotReuseTheSequence(t *testing.T) {
	queue, directory := openTestQueue(t)
	mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt))
	segment := onlySegment(t, queue)
	statePath := strings.TrimSuffix(segment.Path, ".jsonl") + ".state"
	stateBeforeSecondAppend, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state in %s: %v", directory, err)
	}
	mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt))
	// Simulate a writer killed after the segment write but before the state write.
	if err := os.WriteFile(statePath, stateBeforeSecondAppend, 0o600); err != nil {
		t.Fatalf("restore state: %v", err)
	}
	if sequence := mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt)); sequence != 3 {
		t.Fatalf("sequence after lost state write = %d, expected 3", sequence)
	}
	events, _ := mustReadBatch(t, queue, segment, 10)
	assertSequences(t, events, 1, 2, 3)
}

func TestReadBatch_AfterAcknowledge_ReturnsOnlyLaterEvents(t *testing.T) {
	queue, _ := openTestQueue(t)
	for range 5 {
		mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt))
	}
	segment := onlySegment(t, queue)

	events, cursor := mustReadBatch(t, queue, segment, 2)
	assertSequences(t, events, 1, 2)
	if cursor.LastSequence != 2 {
		t.Fatalf("cursor.LastSequence = %d, expected 2", cursor.LastSequence)
	}
	// Reading again without acknowledging returns the same events.
	events, _ = mustReadBatch(t, queue, segment, 2)
	assertSequences(t, events, 1, 2)

	mustAcknowledge(t, queue, segment, cursor)
	// Acknowledging the same cursor twice is harmless.
	mustAcknowledge(t, queue, segment, cursor)

	events, cursor = mustReadBatch(t, queue, segment, 10)
	assertSequences(t, events, 3, 4, 5)
	mustAcknowledge(t, queue, segment, cursor)

	if segments := mustPending(t, queue); len(segments) != 0 {
		t.Fatalf("expected no pending segments after full acknowledgement, got %d", len(segments))
	}
}

func TestAppend_AfterFullyAcknowledgedBatchWhileSessionAlive_SequenceKeepsIncreasing(t *testing.T) {
	queue, _ := openTestQueue(t)
	for range 3 {
		mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt))
	}
	segment := onlySegment(t, queue)
	_, cursor := mustReadBatch(t, queue, segment, 10)
	mustAcknowledge(t, queue, segment, cursor)

	// A stale cursor from before the acknowledgement must not swallow later events.
	if sequence := mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt)); sequence != 4 {
		t.Fatalf("sequence after full acknowledgement = %d, expected 4", sequence)
	}
	mustAcknowledge(t, queue, segment, cursor)
	mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt))

	events, cursor := mustReadBatch(t, queue, onlySegment(t, queue), 10)
	assertSequences(t, events, 4, 5)
	mustAcknowledge(t, queue, segment, cursor)
	if sequence := mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt)); sequence != 6 {
		t.Fatalf("sequence after second full acknowledgement = %d, expected 6", sequence)
	}
}

func TestAcknowledge_FullyAcknowledgedSegmentWhoseSessionEnded_RemovesSessionFiles(t *testing.T) {
	queue, directory := openTestQueue(t)
	mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt))
	mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindSessionEnded))
	segment := onlySegment(t, queue)

	events, cursor := mustReadBatch(t, queue, segment, 1)
	assertSequences(t, events, 1)
	mustAcknowledge(t, queue, segment, cursor)
	if names := sessionFileNamesIn(t, directory, "claude-code"); len(names) == 0 {
		t.Fatalf("files removed before the session-ended event was acknowledged")
	}

	events, cursor = mustReadBatch(t, queue, segment, 10)
	assertSequences(t, events, 2)
	mustAcknowledge(t, queue, segment, cursor)
	if names := sessionFileNamesIn(t, directory, "claude-code"); len(names) != 0 {
		t.Fatalf("session files remain after ended session was fully acknowledged: %v", names)
	}
}

func TestAcknowledge_FullyAcknowledgedSegmentOfLiveSession_KeepsFilesUntilIdleForTwentyFourHours(t *testing.T) {
	queue, directory := openTestQueue(t)
	startTime := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	setTestClock(t, startTime)
	mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt))
	segment := onlySegment(t, queue)
	_, cursor := mustReadBatch(t, queue, segment, 10)
	mustAcknowledge(t, queue, segment, cursor)

	setTestClock(t, startTime.Add(23*time.Hour))
	mustPending(t, queue)
	if names := sessionFileNamesIn(t, directory, "claude-code"); len(names) == 0 {
		t.Fatalf("live session files were removed after only 23 idle hours")
	}

	setTestClock(t, startTime.Add(25*time.Hour))
	mustPending(t, queue)
	if names := sessionFileNamesIn(t, directory, "claude-code"); len(names) != 0 {
		t.Fatalf("session files remain after 25 idle hours: %v", names)
	}
}

func TestAcknowledge_SegmentIdleForTwentyFourHoursWhenAcknowledged_RemovesSessionFiles(t *testing.T) {
	queue, directory := openTestQueue(t)
	startTime := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	setTestClock(t, startTime)
	mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt))
	segment := onlySegment(t, queue)

	setTestClock(t, startTime.Add(25*time.Hour))
	if segments := mustPending(t, queue); len(segments) != 1 {
		t.Fatalf("an idle segment with unacknowledged events must stay pending")
	}
	_, cursor := mustReadBatch(t, queue, segment, 10)
	mustAcknowledge(t, queue, segment, cursor)
	if names := sessionFileNamesIn(t, directory, "claude-code"); len(names) != 0 {
		t.Fatalf("session files remain after idle segment was fully acknowledged: %v", names)
	}
}

func TestPending_SeveralSegments_AreListedOldestFirst(t *testing.T) {
	queue, _ := openTestQueue(t)
	startTime := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	for sessionIndex, sessionIdentifier := range []string{"zeta", "alpha", "mid"} {
		setTestClock(t, startTime.Add(time.Duration(sessionIndex)*time.Minute))
		mustAppend(t, queue, newTestEvent("claude-code", sessionIdentifier, capture.KindPrompt))
	}
	segments := mustPending(t, queue)
	var order []string
	for _, segment := range segments {
		order = append(order, segment.AgentSessionID)
		if segment.AgentKind != "claude-code" || segment.SizeBytes <= 0 || segment.ModifiedAt.IsZero() {
			t.Fatalf("segment metadata incomplete: %+v", segment)
		}
	}
	if fmt.Sprint(order) != "[zeta alpha mid]" {
		t.Fatalf("pending order = %v", order)
	}
}

func TestEnforce_MaximumAge_DropsOnlyEventsOlderThanTheLimitAndCountsThem(t *testing.T) {
	queue, directory := openTestQueue(t)
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	setTestClock(t, now)
	for _, age := range []time.Duration{72 * time.Hour, 50 * time.Hour, time.Hour} {
		event := newTestEvent("claude-code", "old-session", capture.KindPrompt)
		event.OccurredAt = now.Add(-age)
		mustAppend(t, queue, event)
	}
	recentEvent := newTestEvent("claude-code", "recent-session", capture.KindPrompt)
	recentEvent.OccurredAt = now.Add(-time.Minute)
	mustAppend(t, queue, recentEvent)

	droppedEvents, err := queue.Enforce(1<<30, 48*time.Hour)
	if err != nil {
		t.Fatalf("Enforce: %v", err)
	}
	if droppedEvents != 2 {
		t.Fatalf("dropped %d events, expected 2", droppedEvents)
	}
	stats, err := queue.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.PendingEvents != 2 || stats.DroppedEvents != 2 {
		t.Fatalf("stats after age enforcement = %+v", stats)
	}
	if !stats.OldestPending.Equal(now.Add(-time.Hour)) {
		t.Fatalf("OldestPending = %v, expected %v", stats.OldestPending, now.Add(-time.Hour))
	}
	for _, segment := range mustPending(t, queue) {
		events, _ := mustReadBatch(t, queue, segment, 10)
		if segment.AgentSessionID == "old-session" {
			assertSequences(t, events, 3)
		} else {
			assertSequences(t, events, 1)
		}
	}

	reopenedQueue, err := Open(directory)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	reopenedStats, err := reopenedQueue.Stats()
	if err != nil {
		t.Fatalf("Stats after reopen: %v", err)
	}
	if reopenedStats.DroppedEvents != 2 {
		t.Fatalf("DroppedEvents after reopen = %d, expected 2", reopenedStats.DroppedEvents)
	}
}

func TestEnforce_MaximumBytes_DropsOldestEventsFirstAcrossSessionsUntilUnderTheLimit(t *testing.T) {
	queue, directory := openTestQueue(t)
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	setTestClock(t, now)
	// Ten same-sized events alternating between two sessions, oldest first.
	for eventIndex := 0; eventIndex < 10; eventIndex++ {
		event := newTestEvent("claude-code", []string{"session-a", "session-b"}[eventIndex%2], capture.KindPrompt)
		event.OccurredAt = now.Add(time.Duration(eventIndex-20) * time.Minute)
		mustAppend(t, queue, event)
	}
	statsBefore, err := queue.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if statsBefore.PendingEvents != 10 || statsBefore.PendingBytes == 0 || statsBefore.LastAppendAt.IsZero() {
		t.Fatalf("stats before enforcement = %+v", statsBefore)
	}
	bytesPerEvent := statsBefore.PendingBytes / 10
	maximumBytes := bytesPerEvent*4 + bytesPerEvent/2

	droppedEvents, err := queue.Enforce(maximumBytes, 1000*time.Hour)
	if err != nil {
		t.Fatalf("Enforce: %v", err)
	}
	if droppedEvents != 6 {
		t.Fatalf("dropped %d events, expected 6", droppedEvents)
	}
	statsAfter, err := queue.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if statsAfter.PendingBytes > maximumBytes || statsAfter.PendingEvents != 4 || statsAfter.DroppedEvents != 6 {
		t.Fatalf("stats after enforcement = %+v (limit %d bytes)", statsAfter, maximumBytes)
	}
	for _, segment := range mustPending(t, queue) {
		events, _ := mustReadBatch(t, queue, segment, 10)
		// Each session held sequences 1..5; the six oldest overall are 1..3 of each.
		assertSequences(t, events, 4, 5)
	}

	// A second enforcement adds to the persistent counter; both limits apply together.
	droppedEvents, err = queue.Enforce(bytesPerEvent*3+bytesPerEvent/2, 13*time.Minute)
	if err != nil {
		t.Fatalf("second Enforce: %v", err)
	}
	// Remaining events are 14, 13, 12 and 11 minutes old: age drops one, bytes drops none further.
	if droppedEvents != 1 {
		t.Fatalf("second enforcement dropped %d events, expected 1", droppedEvents)
	}
	reopenedQueue, err := Open(directory)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	reopenedStats, err := reopenedQueue.Stats()
	if err != nil {
		t.Fatalf("Stats after reopen: %v", err)
	}
	if reopenedStats.DroppedEvents != 7 || reopenedStats.PendingEvents != 3 {
		t.Fatalf("stats after reopen = %+v", reopenedStats)
	}
	if sequence := mustAppend(t, reopenedQueue, newTestEvent("claude-code", "session-a", capture.KindPrompt)); sequence != 6 {
		t.Fatalf("sequence after enforcement = %d, expected 6", sequence)
	}
}

func TestOpen_NewDirectoryAndQueueFiles_AreOwnerOnly(t *testing.T) {
	queue, directory := openTestQueue(t)
	mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt))
	if err := queue.MarkSendAttempt(time.Now()); err != nil {
		t.Fatalf("MarkSendAttempt: %v", err)
	}
	release, ok, err := queue.TryLockSender()
	if err != nil || !ok {
		t.Fatalf("TryLockSender: ok=%v err=%v", ok, err)
	}
	release()
	if _, err := queue.Enforce(1, time.Hour); err != nil {
		t.Fatalf("Enforce: %v", err)
	}
	mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt))

	directoryInformation, err := os.Stat(directory)
	if err != nil {
		t.Fatalf("stat directory: %v", err)
	}
	if permissions := directoryInformation.Mode().Perm(); permissions != 0o700 {
		t.Fatalf("directory mode = %o, expected 700", permissions)
	}
	names := fileNamesIn(t, directory)
	if len(names) < 4 {
		t.Fatalf("expected several queue files, got %v", names)
	}
	for _, name := range names {
		fileInformation, err := os.Stat(filepath.Join(directory, name))
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}
		if permissions := fileInformation.Mode().Perm(); permissions != 0o600 {
			t.Fatalf("file %s mode = %o, expected 600", name, permissions)
		}
	}
}

func TestOpen_GroupOrWorldAccessibleDirectory_IsRefused(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "queue")
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(directory, 0o755); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if _, err := Open(directory); err == nil {
		t.Fatalf("Open accepted a 0755 directory")
	}
}

func TestOpen_SymbolicLinkToDirectory_IsRefused(t *testing.T) {
	temporaryDirectory := t.TempDir()
	realDirectory := filepath.Join(temporaryDirectory, "real")
	if err := os.Mkdir(realDirectory, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	linkPath := filepath.Join(temporaryDirectory, "link")
	if err := os.Symlink(realDirectory, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := Open(linkPath); err == nil {
		t.Fatalf("Open accepted a symbolic link")
	}
}

func TestAppend_HostileAgentKind_IsRejectedAndWritesNothing(t *testing.T) {
	queue, directory := openTestQueue(t)
	parentNamesBefore := fileNamesIn(t, filepath.Dir(directory))
	for _, hostileAgentKind := range []string{"../x", "", "Claude", "a/b", "a.b", strings.Repeat("a", 41), "a\x00b"} {
		if _, err := queue.Append(newTestEvent(hostileAgentKind, "session", capture.KindPrompt)); err == nil {
			t.Fatalf("Append accepted agent kind %q", hostileAgentKind)
		}
	}
	if names := fileNamesIn(t, directory); len(names) != 0 {
		t.Fatalf("rejected appends left files behind: %v", names)
	}
	if parentNamesAfter := fileNamesIn(t, filepath.Dir(directory)); fmt.Sprint(parentNamesAfter) != fmt.Sprint(parentNamesBefore) {
		t.Fatalf("parent directory changed: %v -> %v", parentNamesBefore, parentNamesAfter)
	}
}

func TestAppend_SessionIdentifierContainingSlashes_WorksAndStaysInsideTheDirectory(t *testing.T) {
	queue, directory := openTestQueue(t)
	hostileSessionIdentifier := "../../etc/passwd/../" + strings.Repeat("x/", 50)
	parentNamesBefore := fileNamesIn(t, filepath.Dir(directory))
	if sequence := mustAppend(t, queue, newTestEvent("claude-code", hostileSessionIdentifier, capture.KindPrompt)); sequence != 1 {
		t.Fatalf("sequence = %d", sequence)
	}
	if sequence := mustAppend(t, queue, newTestEvent("claude-code", hostileSessionIdentifier, capture.KindPrompt)); sequence != 2 {
		t.Fatalf("sequence = %d", sequence)
	}
	segment := onlySegment(t, queue)
	if segment.AgentSessionID != hostileSessionIdentifier {
		t.Fatalf("segment session id = %q", segment.AgentSessionID)
	}
	if filepath.Dir(segment.Path) != directory {
		t.Fatalf("segment path %q is outside %q", segment.Path, directory)
	}
	for _, name := range fileNamesIn(t, directory) {
		if strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") || strings.Contains(name, "passwd") {
			t.Fatalf("unsafe file name %q", name)
		}
	}
	if parentNamesAfter := fileNamesIn(t, filepath.Dir(directory)); fmt.Sprint(parentNamesAfter) != fmt.Sprint(parentNamesBefore) {
		t.Fatalf("parent directory changed: %v -> %v", parentNamesBefore, parentNamesAfter)
	}
	events, _ := mustReadBatch(t, queue, segment, 10)
	assertSequences(t, events, 1, 2)
}

func TestAppend_EncodedEventLargerThanSixtyFourKibibytes_IsRejectedWithoutConsumingASequence(t *testing.T) {
	queue, _ := openTestQueue(t)
	oversizedEvent := newTestEvent("claude-code", "session", capture.KindPrompt)
	oversizedEvent.Summary = strings.Repeat("a", 70*1024)
	if _, err := queue.Append(oversizedEvent); err == nil {
		t.Fatalf("Append accepted an oversized event")
	}
	if sequence := mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt)); sequence != 1 {
		t.Fatalf("sequence after rejected event = %d, expected 1", sequence)
	}
}

func TestTryLockSender_SecondHolder_IsExcludedUntilTheFirstReleases(t *testing.T) {
	firstQueue, directory := openTestQueue(t)
	secondQueue, err := Open(directory)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	releaseFirst, ok, err := firstQueue.TryLockSender()
	if err != nil || !ok {
		t.Fatalf("first TryLockSender: ok=%v err=%v", ok, err)
	}
	if _, ok, err := secondQueue.TryLockSender(); err != nil || ok {
		t.Fatalf("second TryLockSender while held: ok=%v err=%v", ok, err)
	}
	releaseFirst()
	releaseSecond, ok, err := secondQueue.TryLockSender()
	if err != nil || !ok {
		t.Fatalf("second TryLockSender after release: ok=%v err=%v", ok, err)
	}
	releaseSecond()
}

func TestMarkSendAttempt_ThenLastSendAttempt_ReturnsTheMarkedTimeAndZeroBeforeAnyMark(t *testing.T) {
	queue, _ := openTestQueue(t)
	lastAttempt, err := queue.LastSendAttempt()
	if err != nil {
		t.Fatalf("LastSendAttempt: %v", err)
	}
	if !lastAttempt.IsZero() {
		t.Fatalf("LastSendAttempt before any mark = %v, expected zero", lastAttempt)
	}
	markedTime := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := queue.MarkSendAttempt(markedTime); err != nil {
		t.Fatalf("MarkSendAttempt: %v", err)
	}
	lastAttempt, err = queue.LastSendAttempt()
	if err != nil {
		t.Fatalf("LastSendAttempt: %v", err)
	}
	if !lastAttempt.Equal(markedTime) {
		t.Fatalf("LastSendAttempt = %v, expected %v", lastAttempt, markedTime)
	}
}

func BenchmarkAppend(b *testing.B) {
	queue, err := Open(filepath.Join(b.TempDir(), "queue"))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	event := newTestEvent("claude-code", "benchmark-session", capture.KindToolSucceeded)
	event.Summary = strings.Repeat("go test ./... ", 30)
	event.Detail = map[string]any{"exit_status": 0, "duration_ms": 1234}
	b.ResetTimer()
	for b.Loop() {
		if _, err := queue.Append(event); err != nil {
			b.Fatalf("Append: %v", err)
		}
	}
}

func acknowledgeEverything(t *testing.T, queue *Queue, segment Segment) {
	t.Helper()
	_, cursor := mustReadBatch(t, queue, segment, 1000)
	mustAcknowledge(t, queue, segment, cursor)
}

func TestAppend_AfterEndedSessionWasAcknowledgedAndItsFilesRemoved_ContinuesFromTheLastSequence(t *testing.T) {
	queue, directory := openTestQueue(t)
	mustAppend(t, queue, newTestEvent("claude-code", "resumed-session", capture.KindPrompt))
	mustAppend(t, queue, newTestEvent("claude-code", "resumed-session", capture.KindPrompt))
	mustAppend(t, queue, newTestEvent("claude-code", "resumed-session", capture.KindSessionEnded))
	acknowledgeEverything(t, queue, onlySegment(t, queue))
	if names := sessionFileNamesIn(t, directory, "claude-code"); len(names) != 0 {
		t.Fatalf("session files remain: %v", names)
	}

	if sequence := mustAppend(t, queue, newTestEvent("claude-code", "resumed-session", capture.KindSessionStarted)); sequence != 4 {
		t.Fatalf("sequence after resuming a removed session = %d, expected 4", sequence)
	}
	// Ending and removing a second time keeps counting.
	mustAppend(t, queue, newTestEvent("claude-code", "resumed-session", capture.KindSessionEnded))
	segment := onlySegment(t, queue)
	events, cursor := mustReadBatch(t, queue, segment, 10)
	assertSequences(t, events, 4, 5)
	mustAcknowledge(t, queue, segment, cursor)
	reopenedQueue, err := Open(directory)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if sequence := mustAppend(t, reopenedQueue, newTestEvent("claude-code", "resumed-session", capture.KindPrompt)); sequence != 6 {
		t.Fatalf("sequence after second removal = %d, expected 6", sequence)
	}
	if sequence := mustAppend(t, reopenedQueue, newTestEvent("claude-code", "other-session", capture.KindPrompt)); sequence != 1 {
		t.Fatalf("unrelated session first sequence = %d, expected 1", sequence)
	}
}

func TestAppend_AfterIdleSessionFilesWereRemoved_ContinuesFromTheLastSequence(t *testing.T) {
	queue, directory := openTestQueue(t)
	startTime := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	setTestClock(t, startTime)
	mustAppend(t, queue, newTestEvent("claude-code", "idle-session", capture.KindPrompt))
	mustAppend(t, queue, newTestEvent("claude-code", "idle-session", capture.KindPrompt))
	acknowledgeEverything(t, queue, onlySegment(t, queue))

	setTestClock(t, startTime.Add(25*time.Hour))
	mustPending(t, queue)
	if names := sessionFileNamesIn(t, directory, "claude-code"); len(names) != 0 {
		t.Fatalf("session files remain after 25 idle hours: %v", names)
	}
	if sequence := mustAppend(t, queue, newTestEvent("claude-code", "idle-session", capture.KindPrompt)); sequence != 3 {
		t.Fatalf("sequence after idle removal = %d, expected 3", sequence)
	}
}

func TestAppend_AfterEnforceDroppedTheWholeSession_ContinuesFromTheLastSequence(t *testing.T) {
	queue, directory := openTestQueue(t)
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	setTestClock(t, now)
	for _, eventKind := range []string{capture.KindPrompt, capture.KindPrompt, capture.KindSessionEnded} {
		event := newTestEvent("claude-code", "dropped-session", eventKind)
		event.OccurredAt = now.Add(-100 * time.Hour)
		mustAppend(t, queue, event)
	}
	liveEvent := newTestEvent("codex", "dropped-live-session", capture.KindPrompt)
	liveEvent.OccurredAt = now.Add(-100 * time.Hour)
	mustAppend(t, queue, liveEvent)

	droppedEvents, err := queue.Enforce(0, 48*time.Hour)
	if err != nil || droppedEvents != 4 {
		t.Fatalf("Enforce dropped %d events (err %v), expected 4", droppedEvents, err)
	}
	if names := sessionFileNamesIn(t, directory, "claude-code"); len(names) != 0 {
		t.Fatalf("ended session files remain after everything was dropped: %v", names)
	}
	if sequence := mustAppend(t, queue, newTestEvent("claude-code", "dropped-session", capture.KindPrompt)); sequence != 4 {
		t.Fatalf("sequence after dropped ended session = %d, expected 4", sequence)
	}
	if sequence := mustAppend(t, queue, newTestEvent("codex", "dropped-live-session", capture.KindPrompt)); sequence != 2 {
		t.Fatalf("sequence after dropped live session = %d, expected 2", sequence)
	}
}

func TestPending_RetiredSessionRecordsOlderThanFortyFiveDays_ArePrunedAndNewSessionsStillStartAtOne(t *testing.T) {
	queue, directory := openTestQueue(t)
	startTime := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	setTestClock(t, startTime)
	mustAppend(t, queue, newTestEvent("claude-code", "long-gone-session", capture.KindPrompt))
	mustAppend(t, queue, newTestEvent("claude-code", "long-gone-session", capture.KindSessionEnded))
	acknowledgeEverything(t, queue, onlySegment(t, queue))
	namesAfterRemoval := fileNamesIn(t, directory)

	setTestClock(t, startTime.Add(44*24*time.Hour))
	mustPending(t, queue)
	if names := fileNamesIn(t, directory); len(names) != len(namesAfterRemoval) {
		t.Fatalf("retired record pruned before 45 days: %v -> %v", namesAfterRemoval, names)
	}

	setTestClock(t, startTime.Add(46*24*time.Hour))
	mustPending(t, queue)
	for _, name := range fileNamesIn(t, directory) {
		if strings.HasPrefix(name, "retired-") && strings.HasSuffix(name, ".json") {
			t.Fatalf("retired record %q survived 46 days", name)
		}
	}
	if sequence := mustAppend(t, queue, newTestEvent("claude-code", "brand-new-session", capture.KindPrompt)); sequence != 1 {
		t.Fatalf("brand-new session first sequence = %d, expected 1", sequence)
	}
}

func TestAppend_StateFileLostWhileSegmentHoldsCompleteLines_SeedsFromTheLastLineSequence(t *testing.T) {
	queue, _ := openTestQueue(t)
	for range 3 {
		mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt))
	}
	segment := onlySegment(t, queue)
	if err := os.Remove(strings.TrimSuffix(segment.Path, ".jsonl") + ".state"); err != nil {
		t.Fatalf("remove state: %v", err)
	}
	if sequence := mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt)); sequence != 4 {
		t.Fatalf("sequence after lost state = %d, expected 4", sequence)
	}
}

func TestAppend_StateFileLostAfterLiveSessionWasFullyAcknowledged_ContinuesFromTheLastSequence(t *testing.T) {
	queue, _ := openTestQueue(t)
	for range 3 {
		mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt))
	}
	segment := onlySegment(t, queue)
	acknowledgeEverything(t, queue, segment)
	if err := os.Remove(strings.TrimSuffix(segment.Path, ".jsonl") + ".state"); err != nil {
		t.Fatalf("remove state: %v", err)
	}
	if sequence := mustAppend(t, queue, newTestEvent("claude-code", "session", capture.KindPrompt)); sequence != 4 {
		t.Fatalf("sequence after lost state on an empty segment = %d, expected 4", sequence)
	}
}
