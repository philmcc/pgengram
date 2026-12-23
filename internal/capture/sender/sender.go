// Package sender delivers queued events to the database. It is run by a
// short-lived process: it takes the queue's sender lock, sends what is
// pending in order, and exits. A failed delivery leaves the queue intact and
// records a back-off, so the next attempt is not made too soon.
package sender

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/agentstore"
	"github.com/philmcc/pgengram/internal/capture"
	"github.com/philmcc/pgengram/internal/capture/spool"
	"github.com/philmcc/pgengram/internal/coordinate"
)

// Limits from the design.
const (
	MaximumQueueBytes    = 50 * 1024 * 1024
	MaximumQueueAge      = 14 * 24 * time.Hour
	MaximumBatchBytes    = 600 * 1024
	MaximumBackOff       = 5 * time.Minute
	initialBackOff       = 5 * time.Second
	maximumBatchesPerRun = 2000
)

// AgentSession is the part of a database session the sender needs. It is
// owned by this package so that tests can supply a fake without a database;
// NewAgentSession adapts the real client.
type AgentSession interface {
	// EnrolProject returns the project id for a project key, creating the
	// project when it is new.
	EnrolProject(ctx context.Context, input pgengram.EnrolProjectInput) (*pgengram.EnrolledProject, error)
	// RecordEvents stores one batch of one session's events in a project.
	RecordEvents(ctx context.Context, projectID string, input pgengram.RecordEventsInput) (*pgengram.RecordEventsResult, error)
}

// activityReader is implemented by sessions that can say who is working in a
// project. It is optional: a sender without it only delivers.
type activityReader interface {
	ListActivity(ctx context.Context, projectID string) (*pgengram.Activity, error)
}

// activityBudget bounds the reading of one project's activity after a send.
const activityBudget = 5 * time.Second

// agentClientSession adapts a *pgengram.AgentClient to AgentSession.
type agentClientSession struct {
	agent *pgengram.AgentClient
}

// NewAgentSession returns the AgentSession backed by a real agent login.
//
// Example:
//
//	session := sender.NewAgentSession(connection.Agent)
func NewAgentSession(agent *pgengram.AgentClient) AgentSession {
	return &agentClientSession{agent: agent}
}

func (s *agentClientSession) EnrolProject(ctx context.Context, input pgengram.EnrolProjectInput) (*pgengram.EnrolledProject, error) {
	return s.agent.EnrolProject(ctx, input)
}

func (s *agentClientSession) RecordEvents(ctx context.Context, projectID string, input pgengram.RecordEventsInput) (*pgengram.RecordEventsResult, error) {
	client, err := s.agent.ForProject(projectID)
	if err != nil {
		// Not a database verdict on the events: the error type is dropped so
		// the sender keeps them queued instead of counting them as rejected.
		return nil, fmt.Errorf("open project client: %v", err)
	}
	return client.RecordEvents(ctx, input)
}

func (s *agentClientSession) ListActivity(ctx context.Context, projectID string) (*pgengram.Activity, error) {
	client, err := s.agent.ForProject(projectID)
	if err != nil {
		return nil, fmt.Errorf("open project client: %w", err)
	}
	return client.ListActivity(ctx)
}

// Connector opens the database session of an installed agent. The returned
// function closes it.
type Connector func(ctx context.Context, profile *agentstore.Profile) (AgentSession, func(), error)

// State is the sender's small persistent record.
type State struct {
	ConsecutiveFailures int        `json:"consecutive_failures"`
	NextAttemptAt       *time.Time `json:"next_attempt_at,omitempty"`
	LastErrorCode       string     `json:"last_error_code,omitempty"`
	LastErrorAt         *time.Time `json:"last_error_at,omitempty"`
	LastSuccessAt       *time.Time `json:"last_success_at,omitempty"`
	EventsDelivered     int64      `json:"events_delivered"`
	EventsRejected      int64      `json:"events_rejected"`
	// Projects maps "<agent kind>|<project key>" to the enrolled project id.
	Projects map[string]string `json:"projects,omitempty"`
	// SessionProjects maps a segment path to the project keys its session
	// has touched, so the end of a session reaches each of them.
	SessionProjects map[string][]string `json:"session_projects,omitempty"`
}

// Report says what one run did.
type Report struct {
	AlreadyRunning  bool   `json:"already_running"`
	BackingOff      bool   `json:"backing_off"`
	EventsDelivered int    `json:"events_delivered"`
	EventsDuplicate int    `json:"events_duplicate"`
	EventsRejected  int    `json:"events_rejected"`
	EventsDropped   int    `json:"events_dropped"`
	ProjectsCreated int    `json:"projects_created"`
	ErrorCode       string `json:"error_code,omitempty"`
}

// Sender delivers the queue of one store.
type Sender struct {
	Store   *agentstore.Store
	Connect Connector
	Now     func() time.Time
	// IgnoreBackOff sends even when a back-off is pending (an explicit
	// `pgengram flush` by the owner).
	IgnoreBackOff bool
}

// LoadState reads the sender state; a missing file is an empty state.
func LoadState(store *agentstore.Store) *State {
	state := &State{}
	if err := agentstore.ReadJSON(store.SenderStatePath(), state); err != nil {
		state = &State{}
	}
	if state.Projects == nil {
		state.Projects = map[string]string{}
	}
	if state.SessionProjects == nil {
		state.SessionProjects = map[string][]string{}
	}
	return state
}

// IsBackingOff reports whether a send attempt is not yet due.
func (s *State) IsBackingOff(now time.Time) bool {
	return s.NextAttemptAt != nil && now.Before(*s.NextAttemptAt)
}

// ErrorCode classifies an error for logs and state without its text, which
// could carry connection detail.
func ErrorCode(err error) string {
	var validation *pgengram.ValidationError
	switch {
	case err == nil:
		return ""
	case errors.Is(err, pgengram.ErrAccessDenied):
		return "access_denied"
	case errors.Is(err, pgengram.ErrForbidden):
		return "forbidden"
	case errors.Is(err, pgengram.ErrScopeMismatch):
		return "scope_mismatch"
	case errors.Is(err, pgengram.ErrUnavailable):
		return "unavailable"
	case errors.Is(err, pgengram.ErrDatabaseUnavailable):
		return "database_unavailable"
	case errors.Is(err, pgengram.ErrConnectionLimit):
		return "connection_limit"
	case errors.Is(err, pgengram.ErrSchemaIncompatible):
		return "schema_incompatible"
	case errors.As(err, &validation):
		return "validation_failed"
	case errors.Is(err, agentstore.ErrNotInstalled):
		return "agent_not_installed"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timed_out"
	default:
		return "send_failed"
	}
}

// Flush sends everything pending. It returns an error only for local
// problems (the queue cannot be opened); a delivery failure is reported in
// the Report and recorded in the state.
func (s *Sender) Flush(ctx context.Context) (*Report, error) {
	report := &Report{}
	queue, err := spool.Open(s.Store.SpoolDirectory())
	if err != nil {
		return nil, fmt.Errorf("open queue: %w", err)
	}
	release, locked, err := queue.TryLockSender()
	if err != nil {
		return nil, fmt.Errorf("lock queue: %w", err)
	}
	if !locked {
		report.AlreadyRunning = true
		return report, nil
	}
	defer release()

	now := s.Now()
	state := LoadState(s.Store)
	if state.IsBackingOff(now) && !s.IgnoreBackOff {
		report.BackingOff = true
		return report, nil
	}
	_ = queue.MarkSendAttempt(now)
	if dropped, err := queue.Enforce(MaximumQueueBytes, MaximumQueueAge); err == nil {
		report.EventsDropped = dropped
	}

	deliveryError := s.deliver(ctx, queue, state, report)
	finished := s.Now()
	state.EventsDelivered += int64(report.EventsDelivered)
	state.EventsRejected += int64(report.EventsRejected)
	if deliveryError != nil {
		report.ErrorCode = ErrorCode(deliveryError)
		state.ConsecutiveFailures++
		backOff := initialBackOff << min(state.ConsecutiveFailures-1, 10)
		if backOff > MaximumBackOff || backOff <= 0 {
			backOff = MaximumBackOff
		}
		next := finished.Add(backOff)
		state.NextAttemptAt, state.LastErrorCode, state.LastErrorAt = &next, report.ErrorCode, &finished
	} else {
		state.ConsecutiveFailures, state.NextAttemptAt, state.LastErrorCode = 0, nil, ""
		state.LastSuccessAt = &finished
	}
	if err := agentstore.WritePrivateJSON(s.Store.SenderStatePath(), state); err != nil {
		return report, fmt.Errorf("write sender state: %w", err)
	}
	return report, nil
}

type openSession struct {
	session AgentSession
	close   func()
	// deliveredKeys are the projects this session sent events to.
	deliveredKeys map[string]bool
}

// saveActivity stores who is working in each project just written to, for
// the notices other agents on this computer get. Failure is ignored: the
// events are delivered, and an older database has no such call.
func (s *Sender) saveActivity(ctx context.Context, agentKind string, open *openSession, state *State) {
	reader, isReader := open.session.(activityReader)
	if !isReader {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, activityBudget)
	defer cancel()
	for projectKey := range open.deliveredKeys {
		projectID := state.Projects[agentKind+"|"+projectKey]
		if projectID == "" {
			continue
		}
		activity, err := reader.ListActivity(ctx, projectID)
		if err != nil {
			return
		}
		board := coordinate.Open(s.Store, projectKey)
		board.Now = s.Now
		_ = board.SaveSnapshot(activity)
	}
}

func (s *Sender) deliver(ctx context.Context, queue *spool.Queue, state *State, report *Report) error {
	sessions := map[string]*openSession{}
	defer func() {
		for agentKind, open := range sessions {
			s.saveActivity(ctx, agentKind, open, state)
			open.close()
		}
	}()
	var firstError error
	batches := 0
	for {
		segments, err := queue.Pending()
		if err != nil {
			return fmt.Errorf("list queue: %w", err)
		}
		progressed := false
		for _, segment := range segments {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			profile, err := s.Store.LoadProfile(segment.AgentKind)
			if err != nil {
				// Not installed any more: leave it for the age limit to drop.
				// This is not a delivery failure, so it must not make the
				// sender back off and delay other agents' events.
				if !errors.Is(err, agentstore.ErrNotInstalled) && firstError == nil {
					firstError = err
				}
				continue
			}
			open := sessions[segment.AgentKind]
			if open == nil {
				session, closeSession, err := s.Connect(ctx, profile)
				if err != nil {
					// One unreachable database must not stop another agent's queue.
					if firstError == nil {
						firstError = err
					}
					continue
				}
				open = &openSession{session: session, close: closeSession, deliveredKeys: map[string]bool{}}
				sessions[segment.AgentKind] = open
			}
			events, cursor, err := queue.ReadBatch(segment, capture.MaximumEventsPerBatch)
			if err != nil {
				return fmt.Errorf("read queue: %w", err)
			}
			if len(events) == 0 {
				continue
			}
			if err := s.sendBatch(ctx, open.session, segment, events, state, report); err != nil {
				if firstError == nil {
					firstError = err
				}
				continue
			}
			for index := range events {
				open.deliveredKeys[events[index].ProjectKey] = true
			}
			if err := queue.Acknowledge(segment, cursor); err != nil {
				return fmt.Errorf("acknowledge queue: %w", err)
			}
			if len(events) > 0 && events[len(events)-1].EventKind == capture.KindSessionEnded {
				delete(state.SessionProjects, segment.Path)
			}
			progressed = true
			batches++
		}
		if !progressed || batches >= maximumBatchesPerRun {
			return firstError
		}
	}
}

// sendBatch delivers one batch read from one session's segment, in order.
// Events are grouped into runs that share a project and fit the byte limit.
func (s *Sender) sendBatch(ctx context.Context, session AgentSession, segment spool.Segment, events []capture.Event,
	state *State, report *Report) error {
	type run struct {
		projectKey   string
		projectTitle string
		encoded      []json.RawMessage
		bytes        int
	}
	var runs []*run
	for index := range events {
		encoded, err := json.Marshal(&events[index])
		if err != nil {
			report.EventsRejected++
			continue
		}
		last := (*run)(nil)
		if len(runs) > 0 {
			last = runs[len(runs)-1]
		}
		if last == nil || last.projectKey != events[index].ProjectKey || last.bytes+len(encoded) > MaximumBatchBytes {
			last = &run{projectKey: events[index].ProjectKey, projectTitle: events[index].ProjectTitle}
			runs = append(runs, last)
		}
		last.encoded = append(last.encoded, encoded)
		last.bytes += len(encoded)
		rememberSessionProject(state, segment.Path, events[index].ProjectKey)
	}
	for _, current := range runs {
		if err := s.sendRun(ctx, session, segment, current.projectKey, current.projectTitle, current.encoded, state, report); err != nil {
			return err
		}
	}
	// The end of a session is told to every other project it touched, so
	// none of them looks interrupted.
	if final := events[len(events)-1]; final.EventKind == capture.KindSessionEnded {
		encodedFinal, err := json.Marshal(&final)
		if err == nil {
			for _, otherKey := range state.SessionProjects[segment.Path] {
				if otherKey == final.ProjectKey {
					continue
				}
				if err := s.sendRun(ctx, session, segment, otherKey, "", []json.RawMessage{encodedFinal}, state, &Report{}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func rememberSessionProject(state *State, segmentPath, projectKey string) {
	for _, known := range state.SessionProjects[segmentPath] {
		if known == projectKey {
			return
		}
	}
	state.SessionProjects[segmentPath] = append(state.SessionProjects[segmentPath], projectKey)
}

func (s *Sender) sendRun(ctx context.Context, session AgentSession, segment spool.Segment, projectKey, projectTitle string,
	encoded []json.RawMessage, state *State, report *Report) error {
	cacheKey := segment.AgentKind + "|" + projectKey
	for attempt := 1; ; attempt++ {
		projectID := state.Projects[cacheKey]
		if projectID == "" {
			if projectTitle == "" {
				projectTitle = "project"
			}
			enrolled, err := session.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: projectKey, ProjectTitle: projectTitle})
			if err != nil {
				return err
			}
			projectID = enrolled.ProjectID
			state.Projects[cacheKey] = projectID
			if enrolled.Created {
				report.ProjectsCreated++
			}
		}
		result, err := session.RecordEvents(ctx, projectID, pgengram.RecordEventsInput{AgentKind: segment.AgentKind,
			AgentSessionID: segment.AgentSessionID, Events: encoded})
		if err == nil {
			report.EventsDelivered += result.Accepted
			report.EventsDuplicate += result.Duplicates
			return nil
		}
		// The cached project may have been erased or its grant revoked:
		// forget it and enrol once more before giving up.
		if attempt == 1 && (errors.Is(err, pgengram.ErrAccessDenied) || errors.Is(err, pgengram.ErrScopeMismatch) || errors.Is(err, pgengram.ErrUnavailable)) {
			delete(state.Projects, cacheKey)
			continue
		}
		var validation *pgengram.ValidationError
		if errors.As(err, &validation) && len(encoded) > 1 {
			// One bad event must not block the queue: send them singly and
			// skip only the ones the database refuses.
			for _, single := range encoded {
				singleResult, singleError := session.RecordEvents(ctx, projectID, pgengram.RecordEventsInput{AgentKind: segment.AgentKind,
					AgentSessionID: segment.AgentSessionID, Events: []json.RawMessage{single}})
				switch {
				case singleError == nil:
					report.EventsDelivered += singleResult.Accepted
					report.EventsDuplicate += singleResult.Duplicates
				case errors.As(singleError, &validation):
					report.EventsRejected++
				default:
					return singleError
				}
			}
			return nil
		}
		if errors.As(err, &validation) {
			report.EventsRejected++
			return nil
		}
		return err
	}
}

// QueueStats is a convenience for status commands.
func QueueStats(store *agentstore.Store) (spool.Stats, error) {
	if _, err := os.Stat(store.SpoolDirectory()); err != nil {
		return spool.Stats{}, nil
	}
	queue, err := spool.Open(store.SpoolDirectory())
	if err != nil {
		return spool.Stats{}, err
	}
	return queue.Stats()
}
