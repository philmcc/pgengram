// Package dashboard serves a local web page over everything the coding
// agents installed on this computer have recorded: projects, sessions step
// by step, patterns, proposals waiting for review, and capture health.
//
// It reads through the installed agents' own logins, so it can show nothing
// those agents could not already read. Its only write is a person's answer
// to a proposal. The request rules are in package localweb; stored text is
// escaped by html/template and no script is ever sent.
package dashboard

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/capture"
	"github.com/philmcc/pgengram/internal/extract"
	"github.com/philmcc/pgengram/internal/localweb"
)

const (
	// sessionListLimit is the most sessions the database returns at once.
	sessionListLimit = 100
	proposalLimit    = 100
	eventPageLimit   = 200
	// activeWithin is how recent the last event of an open session must be
	// for it to be called active rather than idle.
	activeWithin = 15 * time.Minute
	// requestBudget bounds the database work behind one page.
	requestBudget = 25 * time.Second
	// parallelProjects bounds how many projects are read at once.
	parallelProjects   = 4
	maximumFormBytes   = 4096
	reviewedWithPrefix = "pgengram dashboard "
)

//go:embed page.gohtml
var pageTemplate string

//go:embed style.css
var styleSheet []byte

// ProjectClient is the part of the memory client the dashboard uses.
type ProjectClient interface {
	WhoAmI(ctx context.Context) (*pgengram.Identity, error)
	ListSessions(ctx context.Context, input pgengram.ListSessionsInput) (*pgengram.SessionList, error)
	GetSession(ctx context.Context, input pgengram.GetSessionInput) (*pgengram.SessionDetail, error)
	ListPatterns(ctx context.Context, input pgengram.ListPatternsInput) (*pgengram.PatternList, error)
	ListProposals(ctx context.Context, input pgengram.ListProposalsInput) (*pgengram.ProposalList, error)
	ReviseClaim(ctx context.Context, input pgengram.ReviseClaimInput) (*pgengram.ClaimReceipt, error)
}

// Source is one recorded project and a client that may read it.
type Source struct {
	ProjectID string
	Client    ProjectClient
}

// CaptureStatus is the state of recording on this computer. Reading it needs
// no database.
type CaptureStatus struct {
	Paused              bool
	EventsWaiting       int
	EventsDropped       int64
	EventsDelivered     int64
	EventsRejected      int64
	ConsecutiveFailures int
	LastErrorCode       string
	LastRecordedAt      *time.Time
	LastSentAt          *time.Time
}

// Check is one health check of one installed agent.
type Check struct {
	Name          string
	Passed        bool
	Detail        string
	FixSuggestion string
}

// AgentHealth is the health of one installed agent.
type AgentHealth struct {
	AgentKind string
	Healthy   bool
	Checks    []Check
}

// Health is everything the health page shows besides the capture status.
type Health struct {
	Agents        []AgentHealth
	ExcludedPaths []string
	ExcludedHosts []string
	CaptureLog    string
}

// Options configures one dashboard.
type Options struct {
	// Sources lists the recorded projects. It is called for every page, so
	// a project that is recorded for the first time appears on reload.
	Sources func() ([]Source, error)
	Status  func() (CaptureStatus, error)
	// Workspace lists the projects of every computer, when the owner allows
	// cross-project reads. Optional; an error only leaves the list out.
	Workspace func(ctx context.Context) (*pgengram.ProjectList, error)
	Health    func(ctx context.Context) (Health, error)
	// SessionToken is the random path prefix. Use localweb.NewSessionToken.
	SessionToken string
	// ListenerAddress is the 127.0.0.1 host:port the server listens on.
	ListenerAddress string
	Logger          *slog.Logger
}

type server struct {
	options   Options
	guard     *localweb.Guard
	templates *template.Template

	titlesLock sync.Mutex
	titles     map[string]string // project id to title
}

// NewHandler builds the dashboard's HTTP handler.
func NewHandler(options Options) (http.Handler, error) {
	if options.Sources == nil || options.Status == nil || options.Health == nil {
		return nil, errors.New("dashboard: sources, status and health are required")
	}
	guard, err := localweb.NewGuard(options.ListenerAddress, options.SessionToken, true)
	if err != nil {
		return nil, fmt.Errorf("dashboard: %w", err)
	}
	if options.Logger == nil {
		options.Logger = slog.New(slog.DiscardHandler)
	}
	templates, err := template.New("page").Funcs(template.FuncMap{
		"clock": func(instant time.Time) string { return instant.Local().Format("15:04:05") },
		"when":  func(instant time.Time) string { return instant.Local().Format("2 Jan 2006 15:04") },
		"iso":   func(instant time.Time) string { return instant.UTC().Format(time.RFC3339) },
		"ago":   func(instant time.Time) string { return ago(time.Since(instant)) },
		"words": func(name string) string { return strings.ReplaceAll(name, "_", " ") },
		"amount": func(number any, unit string) string {
			count, isCount := number.(int)
			if pointer, isPointer := number.(*int); isPointer && pointer != nil {
				count, isCount = *pointer, true
			}
			switch {
			case !isCount || count == 0:
				return ""
			case count == 1:
				return "1 " + unit
			}
			return strconv.Itoa(count) + " " + unit + "s"
		},
		"short": func(identifier string) string { return identifier[:min(len(identifier), 8)] },
	}).Parse(pageTemplate)
	if err != nil {
		return nil, err
	}
	return &server{options: options, guard: guard, templates: templates, titles: map[string]string{}}, nil
}

// ago says how long ago something was, in words.
func ago(elapsed time.Duration) string {
	count := func(number int, unit string) string {
		if number == 1 {
			return "1 " + unit + " ago"
		}
		return strconv.Itoa(number) + " " + unit + "s ago"
	}
	switch {
	case elapsed < time.Minute:
		return "just now"
	case elapsed < time.Hour:
		return count(int(elapsed.Minutes()), "minute")
	case elapsed < 48*time.Hour:
		return count(int(elapsed.Hours()), "hour")
	default:
		return count(int(elapsed.Hours()/24), "day")
	}
}

type pageData struct {
	Base    string
	Page    string // projects, project, session or health
	Title   string
	Notice  string
	Problem string
	Status  *CaptureStatus

	Workspace []workspaceProject
	Projects  []projectRow
	Project   *projectRow
	Session   *sessionPage
	Health    *Health
}

type projectRow struct {
	ProjectID    string
	Title        string
	Unavailable  string // error code when the project could not be read
	Sessions     []sessionRow
	MoreSessions bool
	EventCount   int
	LastEventAt  time.Time
	Agents       string
	Patterns     []pgengram.Pattern
	Proposals    []proposal
	// PartialProblem names what could not be read on the project page.
	PartialProblem string
}

// workspaceProject is one project of the workspace, from any computer.
type workspaceProject struct {
	pgengram.ProjectOverview
	IsRecordedHere bool // this computer has a page for it
}

type sessionRow struct {
	pgengram.SessionHeader
	State string // active, idle or ended
}

type proposal struct {
	ClaimID       string    `json:"claim_id"`
	Kind          string    `json:"kind"`
	Summary       string    `json:"summary"`
	Reason        string    `json:"reason"`
	RecordedAt    time.Time `json:"recorded_at"`
	ExtractedFrom struct {
		SessionID      string  `json:"session_id"`
		EventSequences []int64 `json:"event_seqs"`
	} `json:"extracted_from"`
	RequestID string `json:"-"`
}

type sessionPage struct {
	Session   sessionRow
	Events    []eventRow
	Next      string
	FirstPage bool
	Brief     bool
	Hidden    int
}

type eventRow struct {
	Sequence   int64
	OccurredAt time.Time
	Kind       string
	Label      string
	Text       string
	Extra      string
	ErrorLine  string
	Output     string
}

func (s *server) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	rest, admitted := s.guard.Admit(writer, request)
	if !admitted {
		return
	}
	if rest == "style.css" {
		writer.Header().Set("Content-Type", "text/css; charset=utf-8")
		_, _ = writer.Write(styleSheet)
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), requestBudget)
	defer cancel()
	parts := strings.Split(rest, "/")
	if request.Method == http.MethodPost {
		if len(parts) == 5 && parts[0] == "project" && parts[2] == "proposal" && (parts[4] == "accept" || parts[4] == "reject") {
			s.review(ctx, writer, request, parts[1], parts[3], parts[4] == "accept")
			return
		}
		http.NotFound(writer, request)
		return
	}

	data := &pageData{Base: s.guard.Base()}
	if status, err := s.options.Status(); err == nil {
		data.Status = &status
	}
	var err error
	switch {
	case rest == "":
		data.Page, data.Title = "projects", "Projects"
		data.Projects, err = s.projects(ctx)
		if err == nil {
			data.Workspace = s.workspace(ctx, data.Projects)
		}
	case rest == "health":
		data.Page, data.Title = "health", "Health"
		var health Health
		if health, err = s.options.Health(ctx); err == nil {
			data.Health = &health
		}
	case len(parts) == 2 && parts[0] == "project":
		data.Page, data.Title = "project", "Project"
		switch request.URL.Query().Get("reviewed") {
		case "accept":
			data.Notice = "Proposal accepted. It is now part of this project's memory."
		case "reject":
			data.Notice = "Proposal rejected. It will not be shown to agents again."
		case "stale":
			data.Problem = "That proposal has already been reviewed, or is no longer available."
		case "failed":
			data.Problem = "The answer could not be saved. The proposal is unchanged; try again."
		}
		if data.Project, err = s.project(ctx, parts[1]); err == nil {
			data.Title = data.Project.Title
		}
	case len(parts) == 4 && parts[0] == "project" && parts[2] == "session":
		data.Page, data.Title = "session", "Session"
		data.Project, data.Session, err = s.session(ctx, parts[1], parts[3], request.URL.Query())
	default:
		http.NotFound(writer, request)
		return
	}
	status := http.StatusOK
	if err != nil {
		// One message for every failure, so a wrong id looks the same as an
		// id this computer may not read.
		code := pgengram.ErrorCode(err)
		s.options.Logger.Error("dashboard_request_failed", "page", data.Page, "error_code", code,
			"fix_suggestion", "Run `pgengram doctor` to check the database connection.")
		data.Problem, status = "This page could not be read ("+code+"). Run pgengram doctor if every page fails.", http.StatusNotFound
		data.Projects, data.Project, data.Session, data.Health = nil, nil, nil, nil
		data.Page = "problem"
	}
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.WriteHeader(status)
	if request.Method == http.MethodHead {
		return
	}
	if renderError := s.templates.Execute(writer, data); renderError != nil {
		s.options.Logger.Error("dashboard_render_failed", "fix_suggestion", "Report this as a pgengram bug.")
	}
}

// source finds a recorded project by id. An id that this computer has not
// recorded is refused before the database is asked.
func (s *server) source(projectID string) (Source, error) {
	sources, err := s.options.Sources()
	if err != nil {
		return Source{}, err
	}
	for _, source := range sources {
		if source.ProjectID == projectID {
			return source, nil
		}
	}
	return Source{}, pgengram.ErrUnavailable
}

func (s *server) title(ctx context.Context, source Source) (string, error) {
	s.titlesLock.Lock()
	title, known := s.titles[source.ProjectID]
	s.titlesLock.Unlock()
	if known {
		return title, nil
	}
	identity, err := source.Client.WhoAmI(ctx)
	if err != nil {
		return "", err
	}
	s.titlesLock.Lock()
	s.titles[source.ProjectID] = identity.ProjectTitle
	s.titlesLock.Unlock()
	return identity.ProjectTitle, nil
}

// projects reads every recorded project, most recently active first. One
// that cannot be read is listed as unavailable rather than failing the page.
func (s *server) projects(ctx context.Context) ([]projectRow, error) {
	sources, err := s.options.Sources()
	if err != nil {
		return nil, err
	}
	rows := make([]projectRow, len(sources))
	slots := make(chan struct{}, parallelProjects)
	var waiting sync.WaitGroup
	for index, source := range sources {
		waiting.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			row, err := s.overview(ctx, source)
			if err == nil {
				row.Proposals, err = listProposals(ctx, source.Client)
			}
			if err != nil {
				row = &projectRow{ProjectID: source.ProjectID, Title: "Project " + source.ProjectID[:min(8, len(source.ProjectID))], Unavailable: pgengram.ErrorCode(err)}
			}
			rows[index] = *row
		})
	}
	waiting.Wait()
	sort.SliceStable(rows, func(first, second int) bool { return rows[first].LastEventAt.After(rows[second].LastEventAt) })
	return rows, nil
}

// workspace lists what is going on across every computer, or nothing when the
// owner has not allowed it or it cannot be read.
func (s *server) workspace(ctx context.Context, recordedHere []projectRow) []workspaceProject {
	if s.options.Workspace == nil {
		return nil
	}
	list, err := s.options.Workspace(ctx)
	if err != nil {
		if !errors.Is(err, pgengram.ErrForbidden) {
			s.options.Logger.Warn("dashboard_workspace_unavailable", "error_code", pgengram.ErrorCode(err),
				"fix_suggestion", "Run `pgengram doctor` to check the database connection.")
		}
		return nil
	}
	isRecordedHere := map[string]bool{}
	for _, row := range recordedHere {
		isRecordedHere[row.ProjectID] = row.Unavailable == ""
	}
	projects := make([]workspaceProject, 0, len(list.Projects))
	for _, project := range list.Projects {
		if project.LastActiveAt != nil {
			projects = append(projects, workspaceProject{ProjectOverview: project, IsRecordedHere: isRecordedHere[project.ProjectID]})
		}
	}
	return projects
}

// overview reads a project's title and sessions.
func (s *server) overview(ctx context.Context, source Source) (*projectRow, error) {
	title, err := s.title(ctx, source)
	if err != nil {
		return nil, err
	}
	list, err := source.Client.ListSessions(ctx, pgengram.ListSessionsInput{Limit: sessionListLimit})
	if err != nil {
		return nil, err
	}
	row := &projectRow{ProjectID: source.ProjectID, Title: title, MoreSessions: len(list.Sessions) == sessionListLimit}
	agents := []string{}
	for _, header := range list.Sessions {
		row.Sessions = append(row.Sessions, newSessionRow(header))
		row.EventCount += header.EventCount
		if header.LastEventAt.After(row.LastEventAt) {
			row.LastEventAt = header.LastEventAt
		}
		if !strings.Contains(" "+strings.Join(agents, " ")+" ", " "+header.AgentKind+" ") {
			agents = append(agents, header.AgentKind)
		}
	}
	sort.Strings(agents)
	row.Agents = strings.Join(agents, ", ")
	return row, nil
}

func newSessionRow(header pgengram.SessionHeader) sessionRow {
	row := sessionRow{SessionHeader: header, State: "idle"}
	switch {
	case header.Ended:
		row.State = "ended"
	case time.Since(header.LastEventAt) < activeWithin:
		row.State = "active"
	}
	return row
}

func (s *server) project(ctx context.Context, projectID string) (*projectRow, error) {
	source, err := s.source(projectID)
	if err != nil {
		return nil, err
	}
	row, err := s.overview(ctx, source)
	if err != nil {
		return nil, err
	}
	problems := []string{}
	if patterns, err := source.Client.ListPatterns(ctx, pgengram.ListPatternsInput{}); err != nil {
		problems = append(problems, "patterns ("+pgengram.ErrorCode(err)+")")
	} else {
		row.Patterns = patterns.Patterns
	}
	if row.Proposals, err = listProposals(ctx, source.Client); err != nil {
		problems = append(problems, "proposals ("+pgengram.ErrorCode(err)+")")
	}
	row.PartialProblem = strings.Join(problems, " and ")
	return row, nil
}

func listProposals(ctx context.Context, client ProjectClient) ([]proposal, error) {
	list, err := client.ListProposals(ctx, pgengram.ListProposalsInput{Limit: proposalLimit})
	if err != nil {
		return nil, err
	}
	proposals := make([]proposal, 0, len(list.Proposals))
	for _, encoded := range list.Proposals {
		decoded := proposal{RequestID: newRequestID()}
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			return nil, fmt.Errorf("decode proposal: %w", err)
		}
		proposals = append(proposals, decoded)
	}
	return proposals, nil
}

// newRequestID returns a random UUID. Each rendered form carries one, so
// pressing a button twice records one answer.
func newRequestID() string {
	var random [16]byte
	_, _ = rand.Read(random[:]) // never fails: crypto/rand aborts the program instead
	random[6], random[8] = random[6]&0x0f|0x40, random[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", random[0:4], random[4:6], random[6:8], random[8:10], random[10:])
}

// review records the person's answer to one proposal, then sends the browser
// back to the project so that a reload does not repeat it.
func (s *server) review(ctx context.Context, writer http.ResponseWriter, request *http.Request, projectID, claimID string, accept bool) {
	source, err := s.source(projectID)
	if err != nil {
		http.NotFound(writer, request)
		return
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumFormBytes)
	if err := request.ParseForm(); err != nil || request.PostForm.Get("request_id") == "" {
		http.Error(writer, "refused: incomplete form", http.StatusBadRequest)
		return
	}
	outcome := "reject"
	if accept {
		outcome = "accept"
	}
	// Only something still waiting for review may be answered here; the
	// address of another claim must not become a way to revise it.
	isWaiting := false
	proposals, err := listProposals(ctx, source.Client)
	for _, candidate := range proposals {
		isWaiting = isWaiting || candidate.ClaimID == claimID
	}
	var conflict *pgengram.ConflictError
	switch {
	case err != nil:
		outcome = "failed"
	case !isWaiting:
		outcome = "stale"
	default:
		_, err = source.Client.ReviseClaim(ctx, extract.ReviewInput(claimID, request.PostForm.Get("request_id"), accept, reviewedWithPrefix+claimID))
		if errors.As(err, &conflict) {
			outcome = "stale"
		} else if err != nil {
			outcome = "failed"
		}
	}
	if outcome == "failed" {
		s.options.Logger.Error("dashboard_review_failed", "error_code", pgengram.ErrorCode(err),
			"fix_suggestion", "Run `pgengram doctor`; the agent's login needs write access to answer a proposal.")
	}
	http.Redirect(writer, request, s.guard.Base()+"/project/"+url.PathEscape(projectID)+"?reviewed="+outcome, http.StatusSeeOther)
}

func (s *server) session(ctx context.Context, projectID, sessionID string, query url.Values) (*projectRow, *sessionPage, error) {
	source, err := s.source(projectID)
	if err != nil {
		return nil, nil, err
	}
	title, err := s.title(ctx, source)
	if err != nil {
		return nil, nil, err
	}
	afterSequence, _ := strconv.ParseInt(query.Get("after"), 10, 64)
	detail, err := source.Client.GetSession(ctx, pgengram.GetSessionInput{SessionID: sessionID, AfterSequence: max(afterSequence, 0), Limit: eventPageLimit})
	if err != nil {
		return nil, nil, err
	}
	page := &sessionPage{Session: newSessionRow(detail.Session), FirstPage: afterSequence <= 0, Brief: query.Get("view") == "brief"}
	for _, event := range detail.Events {
		if page.Brief && (event.ToolCategory == capture.CategoryRead || event.ToolCategory == capture.CategorySearch) && event.EventKind != capture.KindToolFailed {
			page.Hidden++
			continue
		}
		page.Events = append(page.Events, newEventRow(event))
	}
	if detail.NextAfterSequence != nil {
		next := url.Values{"after": {strconv.FormatInt(*detail.NextAfterSequence, 10)}}
		if page.Brief {
			next.Set("view", "brief")
		}
		page.Next = "?" + next.Encode()
	}
	return &projectRow{ProjectID: projectID, Title: title}, page, nil
}

// newEventRow chooses what to show of one event. Every value is stored text
// and is escaped when it is rendered.
func newEventRow(event pgengram.SessionEvent) eventRow {
	text := func(name string) string { value, _ := event.Detail[name].(string); return value }
	number := func(name string) (int64, bool) {
		value, isNumber := event.Detail[name].(float64)
		return int64(value), isNumber
	}
	row := eventRow{Sequence: event.ClientSequence, OccurredAt: event.OccurredAt, Kind: "note", Text: event.Summary}
	extras := []string{}
	switch event.EventKind {
	case capture.KindPrompt:
		row.Kind, row.Label = "prompt", "You"
		if full := text("prompt"); full != "" {
			row.Text = full
		}
	case capture.KindTurnEnded:
		row.Kind, row.Label = "reply", "Agent"
		if full := text("last_message"); full != "" {
			row.Text = full
		}
	case capture.KindToolSucceeded, capture.KindToolFailed:
		row.Kind, row.Label = "tool", event.ToolCategory
		if row.Label == "" || row.Label == capture.CategoryOther || row.Label == capture.CategoryMCP {
			row.Label = event.ToolName
		}
		if event.EventKind == capture.KindToolFailed {
			row.Kind = "failed"
			row.ErrorLine, row.Output = text("error_line"), text("output_excerpt")
		}
		if path := text("file_path"); path != "" {
			row.Text = path
		}
		added, hasAdded := number("lines_added")
		removed, hasRemoved := number("lines_removed")
		if hasAdded || hasRemoved {
			extras = append(extras, fmt.Sprintf("+%d −%d", added, removed))
		}
		if status, has := number("exit_status"); has && status != 0 {
			extras = append(extras, fmt.Sprintf("exit %d", status))
		}
		if milliseconds, has := number("duration_ms"); has && milliseconds >= 1000 {
			extras = append(extras, fmt.Sprintf("%.1f s", float64(milliseconds)/1000))
		}
	default:
		row.Label = strings.ReplaceAll(event.EventKind, "_", " ")
	}
	row.Extra = strings.Join(extras, " · ")
	return row
}
