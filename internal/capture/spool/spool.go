// Package spool is the local on-disk queue between the hook command that
// records one agent event and the sender that later delivers batches to the
// database.
//
// A queue is one directory. Each agent session owns three files named after
// the agent kind and a hash of the session identifier:
//
//	<key>.jsonl  the segment: one JSON-encoded capture.Event per line
//	<key>.state  the next sequence number and the acknowledged offset
//	<key>.lock   the flock target that serialises every access to the two
//
// Every operation on a session takes an exclusive flock on its lock file, so
// several short-lived processes can append, read and acknowledge at once.
// The state file is replaced atomically (write temporary file, rename). If a
// writer dies between the segment write and the state write, the next
// operation repairs the state from the segment.
//
// When a session's files are removed, its next sequence number is kept in a
// small retired-<key>.json record for RetiredSessionRetentionAge, so a
// session that resumes later continues its sequence instead of restarting.
package spool

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/philmcc/pgengram/internal/capture"
)

// MaximumEncodedEventBytes is the largest JSON encoding of one event,
// including its trailing newline, that Append accepts.
const MaximumEncodedEventBytes = 64 * 1024

// IdleSegmentRemovalAge is how long a fully acknowledged segment may go
// without a new event before its files are removed.
const IdleSegmentRemovalAge = 24 * time.Hour

// RetiredSessionRetentionAge is how long the queue remembers the last
// sequence of a session whose files were removed. A session that resumes
// within this time continues its sequence; after it, the record is pruned
// and the session would start again at 1.
const RetiredSessionRetentionAge = 45 * 24 * time.Hour

const (
	directoryPermissions          = 0o700
	filePermissions               = 0o600
	segmentFileSuffix             = ".jsonl"
	stateFileSuffix               = ".state"
	lockFileSuffix                = ".lock"
	temporaryFileSuffix           = ".tmp"
	senderLockFileName            = "sender.lock"
	queueLockFileName             = "queue.lock"
	droppedEventsFileName         = "dropped-events.count"
	lastSendAttemptFileName       = "last-send-attempt"
	retiredRecordFilePrefix       = "retired-"
	retiredRecordFileSuffix       = ".json"
	retiredPruneMarkerFileName    = "retired-pruned-at"
	retiredPruneInterval          = time.Hour
	maximumAgentKindCharacters    = 40
	sessionHashHexadecimalLength  = 24
	maximumLockAcquisitionRetries = 100
)

// currentTime is the clock. Tests replace it.
var currentTime = time.Now

// Queue is a directory of per-session event segments. A Queue holds no open
// files, so it is safe to use from several goroutines and several processes.
type Queue struct {
	directory string
}

// Segment identifies one session's pending events.
type Segment struct {
	// AgentKind is the agent that produced the events, for example "claude-code".
	AgentKind string
	// AgentSessionID is the agent's own session identifier, exactly as recorded.
	AgentSessionID string
	// Path is the segment file. It is informational: operations locate the
	// files from AgentKind and AgentSessionID, never from Path.
	Path string
	// ModifiedAt is when the last event was appended.
	ModifiedAt time.Time
	// SizeBytes is the size of the unacknowledged events.
	SizeBytes int64
}

// Cursor marks a position in a segment returned by ReadBatch and accepted by
// Acknowledge.
type Cursor struct {
	// Offset is the byte offset just past the last event of the batch.
	Offset int64
	// LastSequence is the ClientSequence of the last event of the batch.
	LastSequence int64
}

// Stats summarises the queue.
type Stats struct {
	// PendingEvents is the number of unacknowledged events.
	PendingEvents int
	// PendingBytes is the encoded size of the unacknowledged events.
	PendingBytes int64
	// DroppedEvents is the persistent count of events discarded by Enforce.
	DroppedEvents int64
	// OldestPending is the earliest OccurredAt among unacknowledged events,
	// or the zero time when nothing is pending.
	OldestPending time.Time
	// LastAppendAt is when the most recent event was appended to a session
	// whose files still exist, or the zero time.
	LastAppendAt time.Time
}

// sessionState is the content of a session's state file.
type sessionState struct {
	AgentKind      string `json:"agent_kind"`
	AgentSessionID string `json:"agent_session_id"`
	// NextSequence is the ClientSequence the next appended event receives.
	NextSequence int64 `json:"next_sequence"`
	// AcknowledgedOffset is the segment offset below which everything was
	// delivered or dropped.
	AcknowledgedOffset int64 `json:"acknowledged_offset"`
	// AcknowledgedSequence is the highest delivered or dropped sequence.
	AcknowledgedSequence int64 `json:"acknowledged_sequence"`
	// SegmentSizeBytes is the segment size this state accounts for. A larger
	// segment means a writer died before updating the state.
	SegmentSizeBytes int64 `json:"segment_size_bytes"`
	// SessionEndedSequence is the sequence of the session-ended event when it
	// is the latest event of the session, otherwise 0.
	SessionEndedSequence int64     `json:"session_ended_sequence"`
	LastAppendAt         time.Time `json:"last_append_at"`
}

// retiredRecord is the tombstone that outlives a session's files so that a
// resumed session never reuses a sequence number.
type retiredRecord struct {
	// NextSequence is the ClientSequence the session's next event receives.
	NextSequence int64 `json:"next_sequence"`
	// RetiredAt is when the record was last written.
	RetiredAt time.Time `json:"retired_at"`
}

// segmentLine is one complete, newline-terminated line of a segment.
type segmentLine struct {
	startOffset int64
	endOffset   int64
	// decoded is false when the line is not a valid event; such a line is
	// skipped by readers and counted by Enforce.
	decoded bool
	event   capture.Event
}

// lockedSession is one session's files, held under its exclusive lock.
type lockedSession struct {
	queue       *Queue
	key         string
	lockFile    *os.File
	segmentFile *os.File
	state       sessionState
}

// Open creates the directory (mode 0700) if needed and refuses a directory
// that is group- or world-accessible, a symbolic link, not a directory, or
// owned by another user.
func Open(directory string) (*Queue, error) {
	if directory == "" {
		return nil, errors.New("spool: open queue: directory is empty")
	}
	absoluteDirectory, err := filepath.Abs(directory)
	if err != nil {
		return nil, fmt.Errorf("spool: resolve queue directory %q: %w", directory, err)
	}
	if err := os.MkdirAll(absoluteDirectory, directoryPermissions); err != nil {
		return nil, fmt.Errorf("spool: create queue directory %q: %w", absoluteDirectory, err)
	}
	information, err := os.Lstat(absoluteDirectory)
	if err != nil {
		return nil, fmt.Errorf("spool: inspect queue directory %q: %w", absoluteDirectory, err)
	}
	if information.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("spool: queue directory %q is a symbolic link; use a real directory", absoluteDirectory)
	}
	if !information.IsDir() {
		return nil, fmt.Errorf("spool: queue path %q is not a directory", absoluteDirectory)
	}
	if permissions := information.Mode().Perm(); permissions&0o077 != 0 {
		return nil, fmt.Errorf("spool: queue directory %q has mode %04o; it must not be group- or world-accessible (run: chmod 700 %q)",
			absoluteDirectory, permissions, absoluteDirectory)
	}
	if systemInformation, ok := information.Sys().(*syscall.Stat_t); ok && int(systemInformation.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("spool: queue directory %q is owned by user %d, not the current user %d",
			absoluteDirectory, systemInformation.Uid, os.Geteuid())
	}
	return &Queue{directory: absoluteDirectory}, nil
}

// Append assigns the next ClientSequence for event.AgentKind and
// event.AgentSessionID (starting at 1, gap-free and strictly increasing even
// across concurrent processes), writes the event as one JSON line to that
// session's segment file (mode 0600), syncs it to disk, and returns the
// sequence. It sets event.ClientSequence.
//
// The agent kind must match ^[a-z0-9-]{1,40}$. An event whose encoding
// exceeds MaximumEncodedEventBytes is rejected and consumes no sequence.
func (q *Queue) Append(event *capture.Event) (int64, error) {
	if event == nil {
		return 0, errors.New("spool: append: event is nil")
	}
	key, err := sessionKey(event.AgentKind, event.AgentSessionID)
	if err != nil {
		return 0, fmt.Errorf("spool: append: %w", err)
	}
	session, err := q.openLockedSession(key, true)
	if err != nil {
		return 0, fmt.Errorf("spool: append: %w", err)
	}
	defer session.close()

	previousClientSequence := event.ClientSequence
	sequence := session.state.NextSequence
	event.ClientSequence = sequence
	encodedEvent, err := json.Marshal(event)
	if err != nil {
		event.ClientSequence = previousClientSequence
		return 0, fmt.Errorf("spool: append: encode event: %w", err)
	}
	encodedEvent = append(encodedEvent, '\n')
	if len(encodedEvent) > MaximumEncodedEventBytes {
		event.ClientSequence = previousClientSequence
		return 0, fmt.Errorf("spool: append: encoded event is %d bytes, larger than the %d byte limit",
			len(encodedEvent), MaximumEncodedEventBytes)
	}

	if _, err := session.segmentFile.Write(encodedEvent); err != nil {
		_ = session.segmentFile.Truncate(session.state.SegmentSizeBytes)
		event.ClientSequence = previousClientSequence
		return 0, fmt.Errorf("spool: append: write segment %q: %w", session.segmentPath(), err)
	}
	if err := synchronizeFile(session.segmentFile); err != nil {
		_ = session.segmentFile.Truncate(session.state.SegmentSizeBytes)
		event.ClientSequence = previousClientSequence
		return 0, fmt.Errorf("spool: append: sync segment %q: %w", session.segmentPath(), err)
	}

	session.state.AgentKind = event.AgentKind
	session.state.AgentSessionID = event.AgentSessionID
	session.state.NextSequence = sequence + 1
	session.state.SegmentSizeBytes += int64(len(encodedEvent))
	session.state.LastAppendAt = currentTime().UTC()
	if event.EventKind == capture.KindSessionEnded {
		session.state.SessionEndedSequence = sequence
	} else {
		session.state.SessionEndedSequence = 0
	}
	if err := session.writeState(); err != nil {
		// The event is durable in the segment; the next operation on this
		// session repairs the state from it.
		return sequence, fmt.Errorf("spool: append: event %d stored but %w", sequence, err)
	}
	return sequence, nil
}

// Pending lists segments that still hold unacknowledged events, oldest
// first. As a side effect it removes the files of fully acknowledged
// sessions that have been idle for IdleSegmentRemovalAge and prunes retired
// session records older than RetiredSessionRetentionAge.
func (q *Queue) Pending() ([]Segment, error) {
	q.pruneRetiredRecords()
	keys, err := q.sessionKeys()
	if err != nil {
		return nil, fmt.Errorf("spool: pending: %w", err)
	}
	var segments []Segment
	for _, key := range keys {
		session, err := q.openLockedSession(key, false)
		if err != nil {
			return nil, fmt.Errorf("spool: pending: %w", err)
		}
		if session == nil {
			continue
		}
		pendingBytes := session.state.SegmentSizeBytes - session.state.AcknowledgedOffset
		if pendingBytes > 0 {
			segments = append(segments, Segment{
				AgentKind:      session.state.AgentKind,
				AgentSessionID: session.state.AgentSessionID,
				Path:           session.segmentPath(),
				ModifiedAt:     session.lastAppendTime(),
				SizeBytes:      pendingBytes,
			})
		} else if session.isFinished() {
			// On failure the files stay and the next call tries again.
			_ = session.removeFiles()
		}
		session.close()
	}
	sort.SliceStable(segments, func(first, second int) bool {
		return segments[first].ModifiedAt.Before(segments[second].ModifiedAt)
	})
	return segments, nil
}

// ReadBatch returns up to maximum events after everything already
// acknowledged, in sequence order, and the cursor to pass to Acknowledge. A
// partial trailing line (a writer was killed mid-write) is ignored, not an
// error. With nothing to read it returns no events and a cursor that is safe
// to acknowledge.
func (q *Queue) ReadBatch(segment Segment, maximum int) ([]capture.Event, Cursor, error) {
	key, err := sessionKey(segment.AgentKind, segment.AgentSessionID)
	if err != nil {
		return nil, Cursor{}, fmt.Errorf("spool: read batch: %w", err)
	}
	session, err := q.openLockedSession(key, false)
	if err != nil {
		return nil, Cursor{}, fmt.Errorf("spool: read batch: %w", err)
	}
	if session == nil {
		return nil, Cursor{}, nil
	}
	defer session.close()

	cursor := Cursor{Offset: session.state.AcknowledgedOffset, LastSequence: session.state.AcknowledgedSequence}
	if maximum <= 0 {
		return nil, cursor, nil
	}
	lines, err := session.readLines(session.state.AcknowledgedOffset, session.state.SegmentSizeBytes)
	if err != nil {
		return nil, Cursor{}, fmt.Errorf("spool: read batch: %w", err)
	}
	var events []capture.Event
	for _, line := range lines {
		if len(events) == maximum {
			break
		}
		cursor.Offset = line.endOffset
		if !line.decoded {
			continue
		}
		events = append(events, line.event)
		cursor.LastSequence = line.event.ClientSequence
	}
	return events, cursor, nil
}

// Acknowledge durably records that everything up to cursor was delivered.
// When a segment is fully acknowledged and its session has ended (an event
// with EventKind capture.KindSessionEnded was acknowledged) or the segment
// has not been written for IdleSegmentRemovalAge, its files are removed.
// Otherwise the per-session sequence counter is kept so later events keep
// increasing. Acknowledging a cursor that was already acknowledged, or one
// overtaken by Enforce, does nothing.
func (q *Queue) Acknowledge(segment Segment, cursor Cursor) error {
	key, err := sessionKey(segment.AgentKind, segment.AgentSessionID)
	if err != nil {
		return fmt.Errorf("spool: acknowledge: %w", err)
	}
	session, err := q.openLockedSession(key, false)
	if err != nil {
		return fmt.Errorf("spool: acknowledge: %w", err)
	}
	if session == nil {
		return nil
	}
	defer session.close()

	isAlreadyAcknowledged := cursor.LastSequence <= session.state.AcknowledgedSequence
	isOffsetInRange := cursor.Offset > session.state.AcknowledgedOffset && cursor.Offset <= session.state.SegmentSizeBytes
	if !isOffsetInRange {
		if isAlreadyAcknowledged {
			return nil
		}
		return fmt.Errorf("spool: acknowledge: cursor offset %d is outside the unacknowledged range (%d, %d] of %q",
			cursor.Offset, session.state.AcknowledgedOffset, session.state.SegmentSizeBytes, session.segmentPath())
	}
	lines, err := session.readLines(session.state.AcknowledgedOffset, cursor.Offset)
	if err != nil {
		return fmt.Errorf("spool: acknowledge: %w", err)
	}
	endsOnLineBoundary := len(lines) > 0 && lines[len(lines)-1].endOffset == cursor.Offset
	lastSequenceInRange := int64(0)
	for _, line := range lines {
		if line.decoded {
			lastSequenceInRange = line.event.ClientSequence
		}
	}
	if isAlreadyAcknowledged && lastSequenceInRange != 0 {
		// A stale cursor: the range now holds newer events than it names.
		return nil
	}
	if !endsOnLineBoundary || (lastSequenceInRange != 0 && lastSequenceInRange != cursor.LastSequence) {
		return fmt.Errorf("spool: acknowledge: cursor (offset %d, sequence %d) does not match the events in %q",
			cursor.Offset, cursor.LastSequence, session.segmentPath())
	}
	acknowledgedSequence := session.state.AcknowledgedSequence
	if lastSequenceInRange != 0 {
		acknowledgedSequence = lastSequenceInRange
	}
	if err := session.advanceAcknowledgement(cursor.Offset, acknowledgedSequence); err != nil {
		return fmt.Errorf("spool: acknowledge: %w", err)
	}
	return nil
}

// Stats reports how much is pending, how much was dropped and when the queue
// was last written.
func (q *Queue) Stats() (Stats, error) {
	var stats Stats
	droppedEvents, err := q.readDroppedEvents()
	if err != nil {
		return Stats{}, fmt.Errorf("spool: stats: %w", err)
	}
	stats.DroppedEvents = droppedEvents
	keys, err := q.sessionKeys()
	if err != nil {
		return Stats{}, fmt.Errorf("spool: stats: %w", err)
	}
	for _, key := range keys {
		session, err := q.openLockedSession(key, false)
		if err != nil {
			return Stats{}, fmt.Errorf("spool: stats: %w", err)
		}
		if session == nil {
			continue
		}
		lines, err := session.readLines(session.state.AcknowledgedOffset, session.state.SegmentSizeBytes)
		lastAppendTime := session.lastAppendTime()
		session.close()
		if err != nil {
			return Stats{}, fmt.Errorf("spool: stats: %w", err)
		}
		if lastAppendTime.After(stats.LastAppendAt) {
			stats.LastAppendAt = lastAppendTime
		}
		for _, line := range lines {
			stats.PendingEvents++
			stats.PendingBytes += line.endOffset - line.startOffset
			occurredAt := line.effectiveTime(lastAppendTime)
			if stats.OldestPending.IsZero() || occurredAt.Before(stats.OldestPending) {
				stats.OldestPending = occurredAt
			}
		}
	}
	return stats, nil
}

// Enforce drops the oldest unacknowledged data until the queue holds at most
// maximumBytes of pending events and no pending event is older than
// maximumAge (judged by the event's OccurredAt). It returns how many events
// were dropped and adds them to a persistent dropped counter reported by
// Stats. A limit of zero or less is not applied.
//
// Events of one session are only ever dropped from the front, so an old
// event buried behind newer ones takes the earlier events of its session
// with it.
func (q *Queue) Enforce(maximumBytes int64, maximumAge time.Duration) (droppedEvents int, err error) {
	type sessionPlan struct {
		key             string
		lines           []segmentLine
		lastAppendTime  time.Time
		droppedLines    int
		dropThroughLine int
	}
	q.pruneRetiredRecords()
	keys, err := q.sessionKeys()
	if err != nil {
		return 0, fmt.Errorf("spool: enforce: %w", err)
	}
	var plans []*sessionPlan
	var pendingBytes int64
	for _, key := range keys {
		session, err := q.openLockedSession(key, false)
		if err != nil {
			return 0, fmt.Errorf("spool: enforce: %w", err)
		}
		if session == nil {
			continue
		}
		lines, err := session.readLines(session.state.AcknowledgedOffset, session.state.SegmentSizeBytes)
		lastAppendTime := session.lastAppendTime()
		if err == nil && len(lines) == 0 && session.isFinished() {
			_ = session.removeFiles()
		}
		session.close()
		if err != nil {
			return 0, fmt.Errorf("spool: enforce: %w", err)
		}
		if len(lines) == 0 {
			continue
		}
		plans = append(plans, &sessionPlan{key: key, lines: lines, lastAppendTime: lastAppendTime})
		pendingBytes += lines[len(lines)-1].endOffset - lines[0].startOffset
	}

	dropLine := func(plan *sessionPlan) {
		line := plan.lines[plan.droppedLines]
		pendingBytes -= line.endOffset - line.startOffset
		plan.droppedLines++
	}
	if maximumAge > 0 {
		oldestAllowedTime := currentTime().Add(-maximumAge)
		for _, plan := range plans {
			lastTooOldLine := -1
			for lineIndex, line := range plan.lines {
				if line.effectiveTime(plan.lastAppendTime).Before(oldestAllowedTime) {
					lastTooOldLine = lineIndex
				}
			}
			for plan.droppedLines <= lastTooOldLine {
				dropLine(plan)
			}
		}
	}
	if maximumBytes > 0 {
		for pendingBytes > maximumBytes {
			var oldestPlan *sessionPlan
			var oldestTime time.Time
			for _, plan := range plans {
				if plan.droppedLines == len(plan.lines) {
					continue
				}
				headTime := plan.lines[plan.droppedLines].effectiveTime(plan.lastAppendTime)
				if oldestPlan == nil || headTime.Before(oldestTime) {
					oldestPlan, oldestTime = plan, headTime
				}
			}
			if oldestPlan == nil {
				break
			}
			dropLine(oldestPlan)
		}
	}

	var firstError error
	for _, plan := range plans {
		if plan.droppedLines == 0 {
			continue
		}
		droppedFromSession, err := q.dropLeadingEvents(plan.key, plan.lines[plan.droppedLines-1].endOffset)
		droppedEvents += droppedFromSession
		if err != nil && firstError == nil {
			firstError = err
		}
	}
	if droppedEvents > 0 {
		if err := q.addDroppedEvents(int64(droppedEvents)); err != nil && firstError == nil {
			firstError = err
		}
	}
	if firstError != nil {
		return droppedEvents, fmt.Errorf("spool: enforce: %w", firstError)
	}
	return droppedEvents, nil
}

// dropLeadingEvents marks the unacknowledged events that end at or before
// dropThroughOffset as dealt with and returns how many there were. It
// re-reads the segment under the lock, so events acknowledged since the plan
// was made are not counted as dropped.
func (q *Queue) dropLeadingEvents(key string, dropThroughOffset int64) (int, error) {
	session, err := q.openLockedSession(key, false)
	if err != nil {
		return 0, err
	}
	if session == nil {
		return 0, nil
	}
	defer session.close()
	if dropThroughOffset <= session.state.AcknowledgedOffset || dropThroughOffset > session.state.SegmentSizeBytes {
		return 0, nil
	}
	lines, err := session.readLines(session.state.AcknowledgedOffset, dropThroughOffset)
	if err != nil {
		return 0, err
	}
	if len(lines) == 0 || lines[len(lines)-1].endOffset != dropThroughOffset {
		return 0, nil
	}
	acknowledgedSequence := session.state.AcknowledgedSequence
	for _, line := range lines {
		if line.decoded {
			acknowledgedSequence = line.event.ClientSequence
		}
	}
	if err := session.advanceAcknowledgement(dropThroughOffset, acknowledgedSequence); err != nil {
		return 0, err
	}
	return len(lines), nil
}

// TryLockSender takes an exclusive non-blocking lock used by the sender
// process; ok is false when another sender holds it. release unlocks and is
// safe to call more than once.
func (q *Queue) TryLockSender() (release func(), ok bool, err error) {
	lockPath := filepath.Join(q.directory, senderLockFileName)
	lockFile, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, filePermissions)
	if err != nil {
		return nil, false, fmt.Errorf("spool: open sender lock %q: %w", lockPath, err)
	}
	if err := flockRetryingInterrupts(lockFile, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lockFile.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return func() {}, false, nil
		}
		return nil, false, fmt.Errorf("spool: lock sender lock %q: %w", lockPath, err)
	}
	isReleased := false
	return func() {
		if isReleased {
			return
		}
		isReleased = true
		_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
		lockFile.Close()
	}, true, nil
}

// LastSendAttempt returns the time recorded by MarkSendAttempt, or the zero
// time when no attempt was ever marked.
func (q *Queue) LastSendAttempt() (time.Time, error) {
	markerPath := filepath.Join(q.directory, lastSendAttemptFileName)
	information, err := os.Lstat(markerPath)
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("spool: read last send attempt %q: %w", markerPath, err)
	}
	return information.ModTime(), nil
}

// MarkSendAttempt records at as the time of the latest send attempt.
func (q *Queue) MarkSendAttempt(at time.Time) error {
	markerPath := filepath.Join(q.directory, lastSendAttemptFileName)
	markerFile, err := os.OpenFile(markerPath, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW, filePermissions)
	if err != nil {
		return fmt.Errorf("spool: create send attempt marker %q: %w", markerPath, err)
	}
	markerFile.Close()
	if err := os.Chtimes(markerPath, at, at); err != nil {
		return fmt.Errorf("spool: set send attempt time on %q: %w", markerPath, err)
	}
	return nil
}

// sessionKey returns the file name stem for a session. Both inputs are
// untrusted: the agent kind is validated and the session identifier is only
// ever used hashed.
func sessionKey(agentKind, agentSessionID string) (string, error) {
	if !isValidAgentKind(agentKind) {
		return "", fmt.Errorf("invalid agent kind %q: it must match ^[a-z0-9-]{1,40}$", agentKind)
	}
	sessionHash := sha256.Sum256([]byte(agentSessionID))
	return agentKind + "-" + hex.EncodeToString(sessionHash[:])[:sessionHashHexadecimalLength], nil
}

func isValidAgentKind(agentKind string) bool {
	if len(agentKind) < 1 || len(agentKind) > maximumAgentKindCharacters {
		return false
	}
	for _, character := range []byte(agentKind) {
		isLowercaseLetter := character >= 'a' && character <= 'z'
		isDigit := character >= '0' && character <= '9'
		if !isLowercaseLetter && !isDigit && character != '-' {
			return false
		}
	}
	return true
}

// isValidSessionKey reports whether a file name stem has the shape
// sessionKey produces.
func isValidSessionKey(key string) bool {
	separatorIndex := len(key) - sessionHashHexadecimalLength - 1
	if separatorIndex < 1 || key[separatorIndex] != '-' || !isValidAgentKind(key[:separatorIndex]) {
		return false
	}
	for _, character := range []byte(key[separatorIndex+1:]) {
		isHexadecimalDigit := (character >= '0' && character <= '9') || (character >= 'a' && character <= 'f')
		if !isHexadecimalDigit {
			return false
		}
	}
	return true
}

// sessionKeys lists the sessions that have a segment file.
func (q *Queue) sessionKeys() ([]string, error) {
	entries, err := os.ReadDir(q.directory)
	if err != nil {
		return nil, fmt.Errorf("list queue directory %q: %w", q.directory, err)
	}
	var keys []string
	for _, entry := range entries {
		key, isSegment := strings.CutSuffix(entry.Name(), segmentFileSuffix)
		if isSegment && isValidSessionKey(key) {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

// openLockedSession takes the session's exclusive lock, opens its segment
// and loads (and if necessary repairs) its state. With createIfMissing false
// it returns nil when the session has no segment file.
func (q *Queue) openLockedSession(key string, createIfMissing bool) (*lockedSession, error) {
	session := &lockedSession{queue: q, key: key}
	lockFile, err := lockFileExclusively(session.lockPath())
	if err != nil {
		return nil, err
	}
	session.lockFile = lockFile

	openFlags := os.O_RDWR | os.O_APPEND | syscall.O_NOFOLLOW
	if createIfMissing {
		openFlags |= os.O_CREATE
	}
	segmentFile, err := os.OpenFile(session.segmentPath(), openFlags, filePermissions)
	if err != nil {
		if !createIfMissing && errors.Is(err, fs.ErrNotExist) {
			// Nothing to protect: do not leave a stray lock file behind.
			_ = os.Remove(session.statePath())
			_ = os.Remove(session.lockPath())
			session.close()
			return nil, nil
		}
		session.close()
		return nil, fmt.Errorf("open segment %q: %w", session.segmentPath(), err)
	}
	session.segmentFile = segmentFile
	if err := session.loadState(); err != nil {
		session.close()
		return nil, err
	}
	return session, nil
}

// lockFileExclusively opens (creating if needed) and flocks a lock file. A
// holder may delete the lock file while others wait on it, so after the lock
// is granted the path is checked to still name the locked file.
func lockFileExclusively(lockPath string) (*os.File, error) {
	for range maximumLockAcquisitionRetries {
		lockFile, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, filePermissions)
		if err != nil {
			return nil, fmt.Errorf("open lock file %q: %w", lockPath, err)
		}
		if err := flockRetryingInterrupts(lockFile, syscall.LOCK_EX); err != nil {
			lockFile.Close()
			return nil, fmt.Errorf("lock %q: %w", lockPath, err)
		}
		lockedInformation, err := lockFile.Stat()
		if err != nil {
			lockFile.Close()
			return nil, fmt.Errorf("inspect lock file %q: %w", lockPath, err)
		}
		pathInformation, err := os.Lstat(lockPath)
		if err == nil && os.SameFile(lockedInformation, pathInformation) {
			return lockFile, nil
		}
		lockFile.Close()
	}
	return nil, fmt.Errorf("lock %q: the lock file kept being replaced", lockPath)
}

func flockRetryingInterrupts(file *os.File, operation int) error {
	for {
		err := syscall.Flock(int(file.Fd()), operation)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func (s *lockedSession) segmentPath() string {
	return filepath.Join(s.queue.directory, s.key+segmentFileSuffix)
}

func (s *lockedSession) statePath() string {
	return filepath.Join(s.queue.directory, s.key+stateFileSuffix)
}

func (s *lockedSession) lockPath() string {
	return filepath.Join(s.queue.directory, s.key+lockFileSuffix)
}

// close releases the lock and closes the files.
func (s *lockedSession) close() {
	if s.segmentFile != nil {
		s.segmentFile.Close()
		s.segmentFile = nil
	}
	if s.lockFile != nil {
		s.lockFile.Close()
		s.lockFile = nil
	}
}

// loadState reads the state file and reconciles it with the segment: a
// missing or unreadable state is rebuilt from the retired record and the
// sequences found in the segment, events a dead writer stored
// without recording are accounted for, and a partial trailing line is cut
// off. Afterwards the segment holds exactly state.SegmentSizeBytes bytes of
// complete lines.
func (s *lockedSession) loadState() error {
	s.state = sessionState{NextSequence: 1}
	isStateChanged := false
	isStateMissing := false
	encodedState, err := os.ReadFile(s.statePath())
	switch {
	case err == nil:
		if json.Unmarshal(encodedState, &s.state) != nil || s.state.NextSequence < 1 ||
			s.state.AcknowledgedOffset < 0 || s.state.SegmentSizeBytes < 0 {
			s.state = sessionState{NextSequence: 1}
			isStateChanged = true
			isStateMissing = true
		}
	case errors.Is(err, fs.ErrNotExist):
		isStateMissing = true
	default:
		return fmt.Errorf("read state %q: %w", s.statePath(), err)
	}

	if isStateMissing {
		// A new, resumed or damaged session: continue after the sequence its
		// retired record remembers. The segment scan below raises it further
		// when the segment still holds later events.
		if record, ok := s.readRetiredRecord(); ok && record.NextSequence > s.state.NextSequence {
			s.state.NextSequence = record.NextSequence
		}
	}

	segmentInformation, err := s.segmentFile.Stat()
	if err != nil {
		return fmt.Errorf("inspect segment %q: %w", s.segmentPath(), err)
	}
	segmentSizeBytes := segmentInformation.Size()
	if s.state.SegmentSizeBytes > segmentSizeBytes {
		// The segment was emptied but the state write was lost.
		s.state.SegmentSizeBytes = segmentSizeBytes
		isStateChanged = true
	}
	if s.state.AcknowledgedOffset > s.state.SegmentSizeBytes {
		s.state.AcknowledgedOffset = 0
		isStateChanged = true
	}
	if segmentSizeBytes > s.state.SegmentSizeBytes {
		lines, err := s.readLines(s.state.SegmentSizeBytes, segmentSizeBytes)
		if err != nil {
			return err
		}
		completeSizeBytes := s.state.SegmentSizeBytes
		for _, line := range lines {
			completeSizeBytes = line.endOffset
			if !line.decoded {
				continue
			}
			if line.event.ClientSequence >= s.state.NextSequence {
				s.state.NextSequence = line.event.ClientSequence + 1
			}
			s.state.AgentKind = line.event.AgentKind
			s.state.AgentSessionID = line.event.AgentSessionID
			s.state.SessionEndedSequence = 0
			if line.event.EventKind == capture.KindSessionEnded {
				s.state.SessionEndedSequence = line.event.ClientSequence
			}
		}
		if completeSizeBytes < segmentSizeBytes {
			// The lock is held, so the writer of the partial line is gone.
			if err := s.segmentFile.Truncate(completeSizeBytes); err != nil {
				return fmt.Errorf("remove partial line from segment %q: %w", s.segmentPath(), err)
			}
		}
		if s.state.LastAppendAt.Before(segmentInformation.ModTime()) && len(lines) > 0 {
			s.state.LastAppendAt = segmentInformation.ModTime().UTC()
		}
		s.state.SegmentSizeBytes = completeSizeBytes
		isStateChanged = true
	}
	if s.state.AgentKind == "" {
		// Only reachable for a session that never completed an append.
		s.state.AgentKind = s.key[:len(s.key)-sessionHashHexadecimalLength-1]
	}
	if isStateChanged {
		return s.writeState()
	}
	return nil
}

// writeState replaces the state file atomically.
func (s *lockedSession) writeState() error {
	encodedState, err := json.Marshal(&s.state)
	if err != nil {
		return fmt.Errorf("encode state for %q: %w", s.statePath(), err)
	}
	if err := writeFileAtomically(s.statePath(), encodedState); err != nil {
		return fmt.Errorf("write state: %w", err)
	}
	return nil
}

// writeFileAtomically writes content to a temporary sibling and renames it
// over path. The caller must hold a lock that makes it the only writer.
func writeFileAtomically(path string, content []byte) error {
	temporaryPath := path + temporaryFileSuffix
	temporaryFile, err := os.OpenFile(temporaryPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, filePermissions)
	if err != nil {
		return fmt.Errorf("create %q: %w", temporaryPath, err)
	}
	_, writeError := temporaryFile.Write(content)
	closeError := temporaryFile.Close()
	if writeError != nil || closeError != nil {
		_ = os.Remove(temporaryPath)
		return fmt.Errorf("write %q: %w", temporaryPath, errors.Join(writeError, closeError))
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		_ = os.Remove(temporaryPath)
		return fmt.Errorf("rename %q to %q: %w", temporaryPath, path, err)
	}
	return nil
}

// readLines returns the complete lines of the segment between two offsets.
// Bytes after the last newline are not returned.
func (s *lockedSession) readLines(fromOffset, toOffset int64) ([]segmentLine, error) {
	if toOffset <= fromOffset {
		return nil, nil
	}
	content := make([]byte, toOffset-fromOffset)
	bytesRead, err := s.segmentFile.ReadAt(content, fromOffset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read segment %q: %w", s.segmentPath(), err)
	}
	content = content[:bytesRead]
	var lines []segmentLine
	lineStartOffset := fromOffset
	for len(content) > 0 {
		newlineIndex := bytes.IndexByte(content, '\n')
		if newlineIndex < 0 {
			break
		}
		line := segmentLine{startOffset: lineStartOffset, endOffset: lineStartOffset + int64(newlineIndex) + 1}
		if json.Unmarshal(content[:newlineIndex], &line.event) == nil && line.event.ClientSequence > 0 {
			line.decoded = true
		}
		lines = append(lines, line)
		lineStartOffset = line.endOffset
		content = content[newlineIndex+1:]
	}
	return lines, nil
}

// effectiveTime is the event's OccurredAt, or fallbackTime for a line that
// carries none.
func (l segmentLine) effectiveTime(fallbackTime time.Time) time.Time {
	if !l.decoded || l.event.OccurredAt.IsZero() {
		return fallbackTime
	}
	return l.event.OccurredAt
}

// lastAppendTime is when the session was last written.
func (s *lockedSession) lastAppendTime() time.Time {
	if !s.state.LastAppendAt.IsZero() {
		return s.state.LastAppendAt
	}
	if segmentInformation, err := s.segmentFile.Stat(); err == nil {
		return segmentInformation.ModTime()
	}
	return time.Time{}
}

// isFinished reports whether a fully acknowledged session's files may be
// removed: its session-ended event was acknowledged, or it has been idle for
// IdleSegmentRemovalAge.
func (s *lockedSession) isFinished() bool {
	if s.state.AcknowledgedOffset < s.state.SegmentSizeBytes {
		return false
	}
	hasSessionEnded := s.state.SessionEndedSequence > 0 && s.state.SessionEndedSequence <= s.state.AcknowledgedSequence
	isIdle := currentTime().Sub(s.lastAppendTime()) >= IdleSegmentRemovalAge
	return hasSessionEnded || isIdle
}

// advanceAcknowledgement records a new acknowledged position. A fully
// acknowledged segment is removed when its session is finished and otherwise
// emptied, keeping the state file so the sequence keeps increasing. Either
// way the retired record is refreshed first, so the sequence survives the
// loss of the state file as well.
func (s *lockedSession) advanceAcknowledgement(acknowledgedOffset, acknowledgedSequence int64) error {
	s.state.AcknowledgedOffset = acknowledgedOffset
	s.state.AcknowledgedSequence = acknowledgedSequence
	if acknowledgedOffset < s.state.SegmentSizeBytes {
		return s.writeState()
	}
	if s.isFinished() {
		if err := s.removeFiles(); err != nil {
			// Keep the files and record the acknowledgement; removal is
			// retried by the next Pending or Enforce.
			return errors.Join(err, s.writeState())
		}
		return nil
	}
	if err := s.writeRetiredRecord(); err != nil {
		return errors.Join(err, s.writeState())
	}
	if err := s.segmentFile.Truncate(0); err != nil {
		return fmt.Errorf("empty acknowledged segment %q: %w", s.segmentPath(), err)
	}
	s.state.AcknowledgedOffset = 0
	s.state.SegmentSizeBytes = 0
	return s.writeState()
}

// removeFiles deletes the session's files while its lock is held, after
// saving the session's next sequence in its retired record. Nothing is
// deleted when the record cannot be written. The lock file goes last; a
// process waiting on it notices the replacement and starts over.
func (s *lockedSession) removeFiles() error {
	if err := s.writeRetiredRecord(); err != nil {
		return err
	}
	_ = os.Remove(s.segmentPath())
	_ = os.Remove(s.statePath())
	_ = os.Remove(s.statePath() + temporaryFileSuffix)
	_ = os.Remove(s.lockPath())
	return nil
}

func (s *lockedSession) retiredRecordPath() string {
	return filepath.Join(s.queue.directory, retiredRecordFilePrefix+s.key+retiredRecordFileSuffix)
}

// writeRetiredRecord saves the session's next sequence atomically. The
// caller holds the session lock.
func (s *lockedSession) writeRetiredRecord() error {
	encodedRecord, err := json.Marshal(retiredRecord{NextSequence: s.state.NextSequence, RetiredAt: currentTime().UTC()})
	if err != nil {
		return fmt.Errorf("encode retired record for %q: %w", s.retiredRecordPath(), err)
	}
	if err := writeFileAtomically(s.retiredRecordPath(), encodedRecord); err != nil {
		return fmt.Errorf("write retired record: %w", err)
	}
	return nil
}

// readRetiredRecord returns the session's retired record; ok is false when
// there is none or it is unreadable.
func (s *lockedSession) readRetiredRecord() (record retiredRecord, ok bool) {
	return readRetiredRecordFile(s.retiredRecordPath())
}

func readRetiredRecordFile(recordPath string) (record retiredRecord, ok bool) {
	encodedRecord, err := os.ReadFile(recordPath)
	if err != nil || json.Unmarshal(encodedRecord, &record) != nil || record.NextSequence < 1 {
		return retiredRecord{}, false
	}
	return record, true
}

// pruneRetiredRecords deletes retired records older than
// RetiredSessionRetentionAge. It is best effort and scans the directory at
// most once per retiredPruneInterval, tracked by a marker file's
// modification time.
func (q *Queue) pruneRetiredRecords() {
	now := currentTime()
	markerPath := filepath.Join(q.directory, retiredPruneMarkerFileName)
	if markerInformation, err := os.Lstat(markerPath); err == nil {
		sinceLastPrune := now.Sub(markerInformation.ModTime())
		if sinceLastPrune >= 0 && sinceLastPrune < retiredPruneInterval {
			return
		}
	}
	if markerFile, err := os.OpenFile(markerPath, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW, filePermissions); err == nil {
		markerFile.Close()
		_ = os.Chtimes(markerPath, now, now)
	}
	entries, err := os.ReadDir(q.directory)
	if err != nil {
		return
	}
	for _, entry := range entries {
		key, isRetiredRecord := strings.CutPrefix(entry.Name(), retiredRecordFilePrefix)
		if !isRetiredRecord {
			continue
		}
		key, isRetiredRecord = strings.CutSuffix(key, retiredRecordFileSuffix)
		if !isRetiredRecord || !isValidSessionKey(key) {
			continue
		}
		recordPath := filepath.Join(q.directory, entry.Name())
		if record, ok := readRetiredRecordFile(recordPath); ok && now.Sub(record.RetiredAt) < RetiredSessionRetentionAge {
			continue
		}
		q.removeExpiredRetiredRecord(key, now)
	}
}

// removeExpiredRetiredRecord deletes one retired record under its session
// lock, re-checking its age there because the session may have been retired
// again in the meantime.
func (q *Queue) removeExpiredRetiredRecord(key string, now time.Time) {
	session := &lockedSession{queue: q, key: key}
	lockFile, err := lockFileExclusively(session.lockPath())
	if err != nil {
		return
	}
	session.lockFile = lockFile
	defer session.close()
	if record, ok := session.readRetiredRecord(); !ok || now.Sub(record.RetiredAt) >= RetiredSessionRetentionAge {
		_ = os.Remove(session.retiredRecordPath())
	}
	if _, err := os.Lstat(session.segmentPath()); errors.Is(err, fs.ErrNotExist) {
		// The lock file was created only for this check.
		_ = os.Remove(session.lockPath())
	}
}

// readDroppedEvents returns the persistent dropped-event counter.
func (q *Queue) readDroppedEvents() (int64, error) {
	counterPath := filepath.Join(q.directory, droppedEventsFileName)
	content, err := os.ReadFile(counterPath)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read dropped counter %q: %w", counterPath, err)
	}
	droppedEvents, err := strconv.ParseInt(strings.TrimSpace(string(content)), 10, 64)
	if err != nil || droppedEvents < 0 {
		// An unreadable counter must not stop the queue from working.
		return 0, nil
	}
	return droppedEvents, nil
}

// addDroppedEvents adds to the persistent dropped-event counter under the
// queue-wide lock.
func (q *Queue) addDroppedEvents(additionalDroppedEvents int64) error {
	lockPath := filepath.Join(q.directory, queueLockFileName)
	lockFile, err := lockFileExclusively(lockPath)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	droppedEvents, err := q.readDroppedEvents()
	if err != nil {
		return err
	}
	counterPath := filepath.Join(q.directory, droppedEventsFileName)
	content := []byte(strconv.FormatInt(droppedEvents+additionalDroppedEvents, 10) + "\n")
	if err := writeFileAtomically(counterPath, content); err != nil {
		return fmt.Errorf("write dropped counter: %w", err)
	}
	return nil
}

// synchronizeFile flushes a file's data to the storage device with fsync(2).
//
// It deliberately does not use os.File.Sync: on macOS that issues
// F_FULLFSYNC, which also forces the drive to empty its write cache and
// costs several milliseconds per event, more than the hook's whole budget.
// fsync(2) protects an event against a crash of the process or the operating
// system on both macOS and Linux; on macOS the most recent events can still
// be lost to a sudden power cut.
func synchronizeFile(file *os.File) error {
	for {
		err := syscall.Fsync(int(file.Fd()))
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
