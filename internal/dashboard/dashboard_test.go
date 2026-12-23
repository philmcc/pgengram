package dashboard_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/dashboard"
)

const (
	listener = "127.0.0.1:43210"
	hostile  = `<script>alert("x")</script>`
	base     = "/s/0123456789abcdef0123456789abcdef"
)

// fakeProject is one recorded project held in memory.
type fakeProject struct {
	title     string
	sessions  []pgengram.SessionHeader
	events    []pgengram.SessionEvent
	next      *int64
	proposals map[string]string // claim id to statement
	revisions []pgengram.ReviseClaimInput
	reviseErr error
	readErr   error
	lastRead  pgengram.GetSessionInput
}

func (f *fakeProject) WhoAmI(context.Context) (*pgengram.Identity, error) {
	return &pgengram.Identity{ProjectTitle: f.title}, f.readErr
}
func (f *fakeProject) ListSessions(context.Context, pgengram.ListSessionsInput) (*pgengram.SessionList, error) {
	return &pgengram.SessionList{Sessions: f.sessions}, f.readErr
}
func (f *fakeProject) GetSession(_ context.Context, input pgengram.GetSessionInput) (*pgengram.SessionDetail, error) {
	f.lastRead = input
	for _, header := range f.sessions {
		if header.SessionID == input.SessionID {
			return &pgengram.SessionDetail{Session: header, Events: f.events, NextAfterSequence: f.next}, nil
		}
	}
	return nil, pgengram.ErrUnavailable
}
func (f *fakeProject) ListPatterns(context.Context, pgengram.ListPatternsInput) (*pgengram.PatternList, error) {
	return &pgengram.PatternList{Patterns: []pgengram.Pattern{{PatternKind: "repeated_failure", Summary: "fails often " + hostile, Command: "go test ./..."}}}, nil
}
func (f *fakeProject) ListProposals(context.Context, pgengram.ListProposalsInput) (*pgengram.ProposalList, error) {
	list := &pgengram.ProposalList{}
	for claimID, statement := range f.proposals {
		encoded, _ := json.Marshal(map[string]any{"claim_id": claimID, "kind": "decision", "summary": statement, "recorded_at": time.Now(),
			"extracted_from": map[string]any{"session_id": "session-1", "event_seqs": []int{1, 3}}})
		list.Proposals = append(list.Proposals, encoded)
	}
	return list, nil
}
func (f *fakeProject) ReviseClaim(_ context.Context, input pgengram.ReviseClaimInput) (*pgengram.ClaimReceipt, error) {
	if f.reviseErr != nil {
		return nil, f.reviseErr
	}
	f.revisions = append(f.revisions, input)
	delete(f.proposals, input.ClaimID)
	return &pgengram.ClaimReceipt{}, nil
}

func newDashboard(t *testing.T, projects map[string]*fakeProject, status dashboard.CaptureStatus) http.Handler {
	t.Helper()
	handler, err := dashboard.NewHandler(dashboard.Options{
		Sources: func() ([]dashboard.Source, error) {
			sources := []dashboard.Source{}
			for projectID, project := range projects {
				sources = append(sources, dashboard.Source{ProjectID: projectID, Client: project})
			}
			return sources, nil
		},
		Status: func() (dashboard.CaptureStatus, error) { return status, nil },
		Health: func(context.Context) (dashboard.Health, error) {
			return dashboard.Health{CaptureLog: "/tmp/capture.log", ExcludedHosts: []string{"git.employer.example"},
				Agents: []dashboard.AgentHealth{{AgentKind: "codex", Checks: []dashboard.Check{{Name: "hooks_installed", Detail: "missing", FixSuggestion: "Run install."}}}}}, nil
		},
		SessionToken: strings.TrimPrefix(base, "/s/"), ListenerAddress: listener})
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

func get(t *testing.T, handler http.Handler, path string) (int, string) {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, base+path, nil)
	request.Host = listener
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	body := recorder.Body.String()
	if strings.Contains(body, "<script") {
		t.Fatalf("%s: stored text was not escaped", path)
	}
	return recorder.Code, body
}

func post(handler http.Handler, path, origin string, form url.Values) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, base+path, strings.NewReader(form.Encode()))
	request.Host = listener
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func recordedProject(title string, lastEventAt time.Time) *fakeProject {
	return &fakeProject{title: title, proposals: map[string]string{"claim-1": "Use one database " + hostile},
		sessions: []pgengram.SessionHeader{{SessionID: "session-1", AgentKind: "claude-code", PrincipalAlias: "laptop/claude-code",
			StartedAt: lastEventAt.Add(-time.Hour), LastEventAt: lastEventAt, EventCount: 5}},
		events: []pgengram.SessionEvent{
			{ClientSequence: 1, EventKind: "prompt", Summary: "short", Detail: map[string]any{"prompt": "the full prompt " + hostile}},
			{ClientSequence: 2, EventKind: "tool_succeeded", ToolCategory: "read", Summary: "read secret-plan.md", Detail: map[string]any{"file_path": "secret-plan.md"}},
			{ClientSequence: 3, EventKind: "tool_failed", ToolCategory: "shell", Summary: "go test ./...", Detail: map[string]any{"exit_status": 1.0, "error_line": "undefined: total", "output_excerpt": "build failed: undefined: total " + hostile}},
			{ClientSequence: 4, EventKind: "tool_succeeded", ToolCategory: "edit", Summary: "edit total.go", Detail: map[string]any{"file_path": "total.go", "lines_added": 3.0, "lines_removed": 1.0}},
			{ClientSequence: 5, EventKind: "turn_ended", Summary: "Done " + hostile},
		}}
}

func TestProjectsPageListsEveryProjectNewestFirstAndKeepsGoingWhenOneCannotBeRead(t *testing.T) {
	broken := recordedProject("broken", time.Now())
	broken.readErr = pgengram.ErrAccessDenied
	recordedAt := time.Now().Add(-2 * time.Minute)
	handler := newDashboard(t, map[string]*fakeProject{
		"older-id":        recordedProject("older-project", time.Now().Add(-50*time.Hour)),
		"newer-id":        recordedProject("newer-project "+hostile, time.Now().Add(-time.Minute)),
		"broken-id-12345": broken}, dashboard.CaptureStatus{LastRecordedAt: &recordedAt})
	status, body := get(t, handler, "/")
	if status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	newer, older := strings.Index(body, "newer-project"), strings.Index(body, "older-project")
	if newer < 0 || older < 0 || newer > older {
		t.Fatalf("projects must be listed newest first: %d %d", newer, older)
	}
	for _, want := range []string{"Could not be read (access_denied)", "2 days ago", "last event 2 minutes ago", base + "/project/newer-id#proposals"} {
		if !strings.Contains(body, want) {
			t.Errorf("projects page lacks %q", want)
		}
	}
}

func TestProjectAndSessionPagesShowWhatWasRecordedAndEscapeIt(t *testing.T) {
	project := recordedProject("reports", time.Now())
	next := int64(5)
	project.next = &next
	handler := newDashboard(t, map[string]*fakeProject{"project-1": project}, dashboard.CaptureStatus{})

	status, body := get(t, handler, "/project/project-1")
	if status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	for _, want := range []string{"Use one database &lt;script&gt;", "repeated failure", "go test ./...", "laptop/claude-code", ">active<", "steps 1, 3", "/proposal/claim-1/accept"} {
		if !strings.Contains(body, want) {
			t.Errorf("project page lacks %q", want)
		}
	}

	status, body = get(t, handler, "/project/project-1/session/session-1")
	if status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	for _, want := range []string{"the full prompt &lt;script&gt;", "secret-plan.md", "build failed: undefined: total", "exit 1", "&#43;3 −1", "Done", `href="?after=5"`} {
		if !strings.Contains(body, want) {
			t.Errorf("session page lacks %q", want)
		}
	}
	_, body = get(t, handler, "/project/project-1/session/session-1?view=brief&after=2")
	if strings.Contains(body, "secret-plan.md") || !strings.Contains(body, "undefined: total") || !strings.Contains(body, "view=brief") || project.lastRead.AfterSequence != 2 {
		t.Error("the brief view must hide reads, keep failures and page on")
	}
}

func TestUnknownProjectsAndSessionsAreRefusedAlike(t *testing.T) {
	project := recordedProject("reports", time.Now())
	handler := newDashboard(t, map[string]*fakeProject{"project-1": project}, dashboard.CaptureStatus{})
	_, unknownProject := get(t, handler, "/project/project-2")
	_, unknownSession := get(t, handler, "/project/project-1/session/session-2")
	message := regexp.MustCompile(`This page could not be read \([a-z_]+\)`)
	if first, second := message.FindString(unknownProject), message.FindString(unknownSession); first == "" || first != second {
		t.Fatalf("%q and %q must match", first, second)
	}
	for _, path := range []string{"/nothing", "/project/project-1/other/x", "/project"} {
		if status, _ := get(t, handler, path); status != http.StatusNotFound {
			t.Errorf("%s: status %d", path, status)
		}
	}
}

func TestReviewingAProposalRecordsOneAnswerAndOnlyForAWaitingProposal(t *testing.T) {
	const own = "http://" + listener
	form := url.Values{"request_id": {"11111111-1111-4111-8111-111111111111"}}
	project := recordedProject("reports", time.Now())
	project.proposals["claim-2"] = "Second"
	handler := newDashboard(t, map[string]*fakeProject{"project-1": project}, dashboard.CaptureStatus{})
	expect := func(path, origin string, form url.Values, wantStatus int, wantOutcome string) {
		t.Helper()
		answer := post(handler, path, origin, form)
		if answer.Code != wantStatus || !strings.Contains(answer.Header().Get("Location"), wantOutcome) {
			t.Fatalf("%s from %q: status %d location %q", path, origin, answer.Code, answer.Header().Get("Location"))
		}
	}
	accept := "/project/project-1/proposal/claim-1/accept"
	expect(accept, "", form, http.StatusForbidden, "")
	expect(accept, "https://evil.example", form, http.StatusForbidden, "")
	expect(accept, own, url.Values{}, http.StatusBadRequest, "")
	expect("/project/project-2/proposal/claim-1/accept", own, form, http.StatusNotFound, "")
	expect("/project/project-1/proposal/claim-1/delete", own, form, http.StatusNotFound, "")
	expect("/project/project-1/proposal/ordinary-claim/reject", own, form, http.StatusSeeOther, "reviewed=stale")
	if len(project.revisions) != 0 {
		t.Fatalf("a refused request revised a claim: %+v", project.revisions)
	}

	expect(accept, own, form, http.StatusSeeOther, "reviewed=accept")
	expect(accept, own, form, http.StatusSeeOther, "reviewed=stale")
	expect("/project/project-1/proposal/claim-2/reject", own, form, http.StatusSeeOther, "reviewed=reject")
	if len(project.revisions) != 2 {
		t.Fatalf("want two answers, got %+v", project.revisions)
	}
	accepted, rejected := project.revisions[0], project.revisions[1]
	if accepted.Status != "supported" || accepted.ExpectedRevision != 1 || len(accepted.Evidence) != 1 || accepted.Evidence[0].SourceType != "human_review" {
		t.Errorf("accept: %+v", accepted)
	}
	if rejected.Status != "withdrawn" || rejected.ClaimID != "claim-2" {
		t.Errorf("reject: %+v", rejected)
	}

	project.proposals["claim-3"] = "Third"
	project.reviseErr = &pgengram.ConflictError{CurrentRevision: 2}
	expect("/project/project-1/proposal/claim-3/accept", own, form, http.StatusSeeOther, "reviewed=stale")
	project.reviseErr = errors.New("connection reset")
	expect("/project/project-1/proposal/claim-3/accept", own, form, http.StatusSeeOther, "reviewed=failed")
}

func TestHealthPageAndHeaderReportProblems(t *testing.T) {
	for _, testCase := range []struct {
		status dashboard.CaptureStatus
		want   string
	}{
		{dashboard.CaptureStatus{Paused: true}, "Recording paused"},
		{dashboard.CaptureStatus{ConsecutiveFailures: 2, EventsWaiting: 7, LastErrorCode: "memory_unavailable"}, "Not reaching the database, 7 waiting"},
	} {
		handler := newDashboard(t, map[string]*fakeProject{}, testCase.status)
		status, body := get(t, handler, "/health")
		for _, want := range []string{testCase.want, "hooks installed", "failed", "Run install.", "git.employer.example", "/tmp/capture.log"} {
			if status != http.StatusOK || !strings.Contains(body, want) {
				t.Errorf("health page lacks %q (status %d)", want, status)
			}
		}
	}
	if _, body := get(t, newDashboard(t, nil, dashboard.CaptureStatus{}), "/"); !strings.Contains(body, "Nothing has been recorded") {
		t.Error("an empty dashboard must say so")
	}
	if status, _ := get(t, newDashboard(t, nil, dashboard.CaptureStatus{}), "/style.css"); status != http.StatusOK {
		t.Error(fmt.Sprint("style sheet status ", status))
	}
}

func TestProjectsPageListsTheWorkspaceWhenAllowedAndLinksOnlyWhatThisComputerRecorded(t *testing.T) {
	lastActiveAt, uncommittedFiles := time.Now().Add(-5*time.Minute), 3
	answer := func() (*pgengram.ProjectList, error) {
		return &pgengram.ProjectList{Projects: []pgengram.ProjectOverview{
			{ProjectID: "here", ProjectTitle: "website", LastActiveAt: &lastActiveAt, LastAgent: "codex", WorkingNow: []string{"laptop/codex"}, LastRequest: "fix it " + hostile,
				MoreSessions: 2, RecentSessions: []pgengram.ProjectSession{
					{PrincipalAlias: "laptop/codex", LastEventAt: lastActiveAt, LastRequest: "fix it " + hostile, LastMessage: "Release it now? " + hostile, EndsWithQuestion: true, UncommittedFiles: &uncommittedFiles},
					{PrincipalAlias: "desktop/claude-code", LastEventAt: lastActiveAt, LastRequest: "tidy up"}}},
			{ProjectID: "elsewhere", ProjectTitle: "backend", LastActiveAt: &lastActiveAt, OpenWork: []pgengram.OpenWorkItem{{Title: "Timeouts", NextStep: "Raise the limit"}}},
			{ProjectID: "never-used", ProjectTitle: "empty"},
		}}, nil
	}
	newHandler := func(workspace func(context.Context) (*pgengram.ProjectList, error)) http.Handler {
		handler, err := dashboard.NewHandler(dashboard.Options{Workspace: workspace,
			Sources: func() ([]dashboard.Source, error) {
				return []dashboard.Source{{ProjectID: "here", Client: recordedProject("website", lastActiveAt)}}, nil
			},
			Status:       func() (dashboard.CaptureStatus, error) { return dashboard.CaptureStatus{}, nil },
			Health:       func(context.Context) (dashboard.Health, error) { return dashboard.Health{}, nil },
			SessionToken: strings.TrimPrefix(base, "/s/"), ListenerAddress: listener})
		if err != nil {
			t.Fatal(err)
		}
		return handler
	}
	status, body := get(t, newHandler(func(context.Context) (*pgengram.ProjectList, error) { return answer() }), "/")
	for _, want := range []string{"Working now: laptop/codex", "backend", "Next: Raise the limit", "5 minutes ago with codex", base + "/project/here", "Asked you", "Release it now?", "tidy up", "3 uncommitted files", "2 more sessions"} {
		if status != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("status %d, page lacks %q", status, want)
		}
	}
	if strings.Contains(body, "/project/elsewhere") || strings.Contains(body, "empty") {
		t.Errorf("linked or listed too much:\n%s", body)
	}
	status, body = get(t, newHandler(func(context.Context) (*pgengram.ProjectList, error) { return nil, pgengram.ErrForbidden }), "/")
	if status != http.StatusOK || strings.Contains(body, "Recorded on this computer") || !strings.Contains(body, "website") {
		t.Errorf("without permission the page must be as before: %d\n%s", status, body)
	}
}
