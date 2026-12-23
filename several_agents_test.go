package pgengram_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/philmcc/pgengram"
)

// allowCrossProjectReads switches the workspace on as its owner would.
func (f *agentFixture) allowCrossProjectReads(t testing.TB, isEnabled bool) {
	t.Helper()
	if _, err := f.Deployment.AdminPool.Exec(testContext(t), `UPDATE engram.workspace SET cross_project_reads = $2 WHERE workspace_id = $1`,
		f.WorkspaceID, isEnabled); err != nil {
		t.Fatal(err)
	}
}

// joinWorkspace adds another agent login to the fixture's workspace.
func (f *agentFixture) joinWorkspace(t testing.TB, agentKind string) *agentFixture {
	t.Helper()
	login := f.Deployment.MustAgentLogin(t, f.WorkspaceID, f.DeviceID, agentKind)
	agent, err := pgengram.NewAgentClient(login.Pool, f.Deployment.DeploymentID)
	if err != nil {
		t.Fatal(err)
	}
	return &agentFixture{Deployment: f.Deployment, WorkspaceID: f.WorkspaceID, DeviceID: f.DeviceID, Login: login, Agent: agent}
}

func projectTitles(list *pgengram.ProjectList) string {
	titles := make([]string, 0, len(list.Projects))
	for _, project := range list.Projects {
		titles = append(titles, project.ProjectTitle)
	}
	return strings.Join(titles, ",")
}

func TestCrossProjectReadsCoverOnlyThePersonalWorkspaceThatAllowsThem(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	ctx := testContext(t)
	alpha, alphaID := fixture.mustEnrol(t, "alpha")
	beta, betaID := fixture.mustEnrol(t, "beta")
	mustOpenCase(t, ctx, alpha, "quokka timeout in alpha")
	mustOpenCase(t, ctx, beta, "quokka timeout in beta")
	// Another workspace and an explicit project hold the same words.
	stranger := newAgentFixture(t, deployment, "personal", "claude-code")
	strangerClient, _ := stranger.mustEnrol(t, "stranger")
	mustOpenCase(t, ctx, strangerClient, "quokka timeout in stranger")
	explicit := deployment.MustProject(t, fixture.WorkspaceID, "closed", "closed")
	mustOpenCase(t, ctx, clientFor(t, deployment, deployment.MustLogin(t, explicit, fixture.DeviceID, "explicit")), "quokka timeout in closed")

	search := pgengram.SearchProjectsInput{Query: "quokka timeout"}
	if _, err := alpha.ListProjects(ctx, pgengram.ListProjectsInput{}); !errors.Is(err, pgengram.ErrForbidden) {
		t.Fatalf("off by default: list_projects gave %v", err)
	}
	if _, err := alpha.SearchProjects(ctx, search); !errors.Is(err, pgengram.ErrForbidden) {
		t.Fatalf("off by default: search_projects gave %v", err)
	}

	fixture.allowCrossProjectReads(t, true)
	// Codex has enrolled only a project of its own.
	codex := fixture.joinWorkspace(t, "codex")
	gamma, _ := codex.mustEnrol(t, "gamma")
	list, err := gamma.ListProjects(ctx, pgengram.ListProjectsInput{})
	if err != nil {
		t.Fatal(err)
	}
	if projectTitles(list) != "beta,alpha,gamma" || list.ProjectCount != 3 {
		t.Fatalf("want exactly the three automatic projects, most recent first: %s", encodedJSON(t, list))
	}
	if len(list.Projects[0].OpenWork) != 1 || !list.Projects[2].IsCurrent || list.Projects[0].IsCurrent {
		t.Fatalf("overview: %s", encodedJSON(t, list))
	}
	found, err := gamma.SearchProjects(ctx, search)
	if err != nil {
		t.Fatal(err)
	}
	text := encodedJSON(t, found)
	if len(found.Results) != 2 || strings.Contains(text, "stranger") || strings.Contains(text, "closed") {
		t.Fatalf("want one case from alpha and one from beta: %s", text)
	}

	// The wider read must not widen any ordinary call, even with the flag
	// set by hand, and must not leave a grant behind.
	connection, err := codex.Login.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()
	if _, err := connection.Exec(ctx, `SELECT set_config('engram.cross_project_read', 'on', false), set_config('engram.pinned_project', $1, false)`, alphaID); err != nil {
		t.Fatal(err)
	}
	var result []byte
	for _, function := range []string{"search_memory", "list_sessions", "list_activity", "get_briefing", "list_projects"} {
		input := `{}`
		if function == "search_memory" {
			input = `{"query": "quokka timeout"}`
		}
		err = connection.QueryRow(ctx, fmt.Sprintf(`SELECT engram.%s($1::uuid, $2::uuid, $3::jsonb)`, function), deployment.DeploymentID, alphaID, input).Scan(&result)
		if !isSQLState(err, "PE001") {
			t.Fatalf("%s naming an ungranted project with the flag set by hand: %v %s", function, err, result)
		}
	}
	err = connection.QueryRow(ctx, `SELECT engram.open_case($1::uuid, $2::uuid, $3::jsonb)`, deployment.DeploymentID, alphaID,
		fmt.Sprintf(`{"request_id": %q, "title": "intruder"}`, newRequestID())).Scan(&result)
	if !isSQLState(err, "PE001") {
		t.Fatalf("writing to an ungranted project: %v", err)
	}
	if _, err := connection.Exec(ctx, `SELECT count(*) FROM engram.work_case`); !isSQLState(err, "42501") {
		t.Fatalf("tables must stay closed: %v", err)
	}
	// In one transaction, an ordinary call after a wide one is narrow again.
	transaction, err := codex.Login.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	whoami, err := gamma.WhoAmI(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `SELECT engram.list_projects($1::uuid, $2::uuid, '{}'::jsonb)`, deployment.DeploymentID, whoami.ProjectID).Scan(&result); err != nil {
		t.Fatal(err)
	}
	var flag, pinned string
	if err := transaction.QueryRow(ctx, `SELECT current_setting('engram.cross_project_read', true), current_setting('engram.pinned_project', true)`).Scan(&flag, &pinned); err != nil {
		t.Fatal(err)
	}
	if flag != "" || pinned != whoami.ProjectID {
		t.Fatalf("the wide read left flag %q and pin %q", flag, pinned)
	}

	// A project whose access was revoked for this agent disappears.
	if _, err := codex.Agent.EnrolProject(ctx, pgengram.EnrolProjectInput{ProjectKey: checkoutKey("beta"), ProjectTitle: "beta"}); err != nil {
		t.Fatal(err)
	}
	if _, err := deployment.AdminPool.Exec(ctx, `UPDATE engram.grant_entry SET revoked_at = now() WHERE project_id = $1 AND principal_id = $2`, betaID, codex.Login.PrincipalID); err != nil {
		t.Fatal(err)
	}
	if list, err = gamma.ListProjects(ctx, pgengram.ListProjectsInput{}); err != nil || projectTitles(list) != "alpha,gamma" {
		t.Fatalf("revoked project: %v %s", err, encodedJSON(t, list))
	}
	if found, err = gamma.SearchProjects(ctx, search); err != nil || len(found.Results) != 1 {
		t.Fatalf("revoked project in search: %v %s", err, encodedJSON(t, found))
	}

	// A device without shared reads, then switching off, close it again.
	if _, err := deployment.AdminPool.Exec(ctx, `UPDATE engram.device SET allows_borrowed_reads = false WHERE device_id = $1`, fixture.DeviceID); err != nil {
		t.Fatal(err)
	}
	if _, err := gamma.ListProjects(ctx, pgengram.ListProjectsInput{}); !errors.Is(err, pgengram.ErrForbidden) {
		t.Fatalf("device without shared reads: %v", err)
	}
	if _, err := deployment.AdminPool.Exec(ctx, `UPDATE engram.device SET allows_borrowed_reads = true WHERE device_id = $1`, fixture.DeviceID); err != nil {
		t.Fatal(err)
	}
	fixture.allowCrossProjectReads(t, false)
	if _, err := gamma.SearchProjects(ctx, search); !errors.Is(err, pgengram.ErrForbidden) {
		t.Fatalf("switched off again: %v", err)
	}
}

func TestCrossProjectReadsAreRefusedForRestrictedWorkspacesAndPerProjectLogins(t *testing.T) {
	deployment := standardDeployment(t)
	ctx := testContext(t)
	restricted := newAgentFixture(t, deployment, "restricted", "claude-code")
	client, _ := restricted.mustEnrol(t, "work")
	if _, err := deployment.AdminPool.Exec(ctx, `UPDATE engram.workspace SET cross_project_reads = true WHERE workspace_id = $1`, restricted.WorkspaceID); !isSQLState(err, "23514") {
		t.Fatalf("a restricted workspace must not be switchable: %v", err)
	}
	if _, err := client.ListProjects(ctx, pgengram.ListProjectsInput{}); !errors.Is(err, pgengram.ErrForbidden) {
		t.Fatalf("restricted workspace: %v", err)
	}
	personal := newAgentFixture(t, deployment, "personal", "claude-code")
	personal.allowCrossProjectReads(t, true)
	explicit := deployment.MustProject(t, personal.WorkspaceID, "closed", "closed")
	perProject := clientFor(t, deployment, deployment.MustLogin(t, explicit, personal.DeviceID, "explicit"))
	if _, err := perProject.SearchProjects(ctx, pgengram.SearchProjectsInput{Query: "anything"}); !errors.Is(err, pgengram.ErrForbidden) {
		t.Fatalf("per-project login: %v", err)
	}
}

func TestListActivityShowsOpenRecentSessionsOfThisProjectWithTheFilesTheyEdited(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	codex := fixture.joinWorkspace(t, "codex")
	ctx := testContext(t)
	claudeClient, _ := fixture.mustEnrol(t, "alpha")
	codexClient, _ := codex.mustEnrol(t, "alpha")
	otherClient, _ := fixture.mustEnrol(t, "beta")
	edit := func(sequence int64, path string, at time.Time) []byte {
		return sessionEventAt(at, sequence, "tool_succeeded", "edit "+path, map[string]any{"tool_name": "Edit", "tool_category": "edit",
			"source_branch": "feature", "detail": map[string]any{"file_path": path, "other_file_paths": []string{path + ".second"}}})
	}
	now := time.Now().UTC()
	mustRecordEvents(t, codexClient, "codex", "codex-1", sessionEventAt(now.Add(-3*time.Hour), 1, "prompt", "build the login page", nil),
		edit(2, "old.go", now.Add(-150*time.Minute)), edit(3, "login.go", now.Add(-2*time.Minute)),
		sessionEventAt(now, 4, "prompt", "build the login page", map[string]any{"source_branch": "main"}))
	mustRecordEvents(t, claudeClient, "claude-code", "claude-1", sessionEventAt(now, 1, "prompt", "fix the header", nil))
	mustRecordEvents(t, claudeClient, "claude-code", "claude-ended", sessionEventAt(now, 1, "prompt", "done", nil), sessionEventAt(now, 2, "session_ended", "ended", nil))
	mustRecordEvents(t, claudeClient, "claude-code", "claude-idle", sessionEventAt(now.Add(-45*time.Minute), 1, "prompt", "idle", nil))
	mustRecordEvents(t, otherClient, "claude-code", "claude-beta", sessionEventAt(now, 1, "prompt", "elsewhere", nil))

	activity, err := claudeClient.ListActivity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(activity.Sessions) != 2 {
		t.Fatalf("want the two live sessions of alpha: %s", encodedJSON(t, activity))
	}
	for _, session := range activity.Sessions {
		if session.AgentKind != "codex" {
			continue
		}
		if session.LastRequest != "build the login page" || len(session.EditedFiles) != 2 || !strings.HasPrefix(session.EditedFiles[0].FilePath, "login.go") ||
			session.SourceBranch != "main" || session.EditedFiles[0].SourceBranch != "feature" {
			t.Fatalf("codex session: %s", encodedJSON(t, session))
		}
	}
}

func TestCrossProjectReadsStayFastWithManyProjects(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	fixture.allowCrossProjectReads(t, true)
	ctx := testContext(t)
	var last *pgengram.Client
	for number := range 40 {
		client, _ := fixture.mustEnrol(t, fmt.Sprintf("project-%d", number))
		mustOpenCase(t, ctx, client, fmt.Sprintf("payment timeout number %d", number))
		mustRecordEvents(t, client, "claude-code", fmt.Sprintf("session-%d", number), sessionEvent(1, "prompt", "look at payments", nil))
		last = client
	}
	// One long session, as real ones are.
	for batch := range 10 {
		events := make([]json.RawMessage, 0, 200)
		for number := range 200 {
			events = append(events, sessionEventAt(time.Now().UTC(), int64(batch*200+number+1), "tool_succeeded", "edit file", map[string]any{
				"tool_name": "Edit", "tool_category": "edit", "detail": map[string]any{"file_path": fmt.Sprintf("file-%d.go", number)}}))
		}
		mustRecordEvents(t, last, "claude-code", "long-session", events...)
	}
	started := time.Now()
	if activity, err := last.ListActivity(ctx); err != nil || len(activity.Sessions) == 0 || len(activity.Sessions[0].EditedFiles) != 100 {
		t.Fatalf("activity: %v", err)
	}
	t.Logf("2,000 edits in one session: list_activity %s", time.Since(started))
	if _, err := last.ListProjects(ctx, pgengram.ListProjectsInput{}); err != nil {
		t.Fatal(err)
	}
	started = time.Now()
	if list, err := last.ListProjects(ctx, pgengram.ListProjectsInput{}); err != nil || len(list.Projects) != 30 {
		t.Fatalf("list: %v", err)
	}
	listed := time.Since(started)
	started = time.Now()
	if found, err := last.SearchProjects(ctx, pgengram.SearchProjectsInput{Query: "payment timeout"}); err != nil || found.ProjectsSearched != 40 {
		t.Fatalf("search: %v", err)
	}
	t.Logf("40 projects: list_projects %s, search_projects %s", listed, time.Since(started))
	if listed > time.Second || time.Since(started) > time.Second {
		t.Fatal("each must stay under one second")
	}
}

func TestListProjectsShowsEachRecentSessionWithItsClosingMessage(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	fixture.allowCrossProjectReads(t, true)
	ctx := testContext(t)
	client, _ := fixture.mustEnrol(t, "alpha")
	now := time.Now().UTC()
	longMessage := strings.Repeat("word ", 700) + "Shall I release it?"
	mustRecordEvents(t, client, "claude-code", "asked", sessionEventAt(now.Add(-60*time.Minute), 1, "prompt", "write the guide", nil),
		sessionEventAt(now.Add(-59*time.Minute), 2, "turn_ended", longMessage[:2000], map[string]any{"source_branch": "guides",
			"detail": map[string]any{"last_message": longMessage, "uncommitted_files": 106, "unpushed_commits": 2}}))
	mustRecordEvents(t, client, "claude-code", "answered", sessionEventAt(now.Add(-50*time.Minute), 1, "prompt", "first", nil),
		sessionEventAt(now.Add(-49*time.Minute), 2, "turn_ended", "Which one?", nil), sessionEventAt(now.Add(-48*time.Minute), 3, "prompt", "the second one", nil))
	mustRecordEvents(t, client, "claude-code", "finished", sessionEventAt(now.Add(-40*time.Minute), 1, "prompt", "tidy up", nil),
		sessionEventAt(now.Add(-39*time.Minute), 2, "turn_ended", "All done. Why it broke? A typo.", nil), sessionEventAt(now.Add(-38*time.Minute), 3, "session_ended", "ended", nil))
	// Not listed: nobody asked for it, it ended with nothing to show, or it is old.
	mustRecordEvents(t, client, "claude-code", "no-prompt", sessionEventAt(now, 1, "turn_ended", "{}", nil))
	mustRecordEvents(t, client, "claude-code", "nothing-said", sessionEventAt(now, 1, "prompt", "suggest", nil), sessionEventAt(now, 2, "session_ended", "ended", nil))
	mustRecordEvents(t, client, "claude-code", "old", sessionEventAt(now.Add(-15*24*time.Hour), 1, "prompt", "long ago", nil))

	list, err := client.ListProjects(ctx, pgengram.ListProjectsInput{})
	if err != nil {
		t.Fatal(err)
	}
	found, err := client.SearchProjects(ctx, pgengram.SearchProjectsInput{Query: "shall I release it"})
	if err != nil || len(found.Results) != 1 || found.Results[0].Record != "session" || found.Results[0].SessionID == "" ||
		!strings.HasSuffix(found.Results[0].Summary, "Shall I release it?") || found.Results[0].Label == "" {
		t.Fatalf("search for a closing message: %v %s", err, encodedJSON(t, found))
	}
	sessions := list.Projects[0].RecentSessions
	if len(sessions) != 3 || list.Projects[0].MoreSessions != 0 {
		t.Fatalf("want three sessions: %s", encodedJSON(t, list))
	}
	finished, answered, asked := sessions[0], sessions[1], sessions[2]
	if !finished.Ended || finished.EndsWithQuestion || finished.LastMessage != "All done. Why it broke? A typo." || finished.UncommittedFiles != nil {
		t.Errorf("finished: %s", encodedJSON(t, finished))
	}
	if answered.LastRequest != "the second one" || answered.LastMessage != "" || answered.EndsWithQuestion {
		t.Errorf("a question already answered must not be shown: %s", encodedJSON(t, answered))
	}
	if !asked.EndsWithQuestion || !strings.HasSuffix(asked.LastMessage, "Shall I release it?") || len([]rune(asked.LastMessage)) > 401 ||
		asked.SourceBranch != "guides" || asked.UncommittedFiles == nil || *asked.UncommittedFiles != 106 || asked.UnpushedCommits == nil || *asked.UnpushedCommits != 2 {
		t.Errorf("asked: %s", encodedJSON(t, asked))
	}
}

func TestListProjectsBoundsTheSessionsItReturnsAndSaysHowManyItLeftOut(t *testing.T) {
	deployment := standardDeployment(t)
	fixture := newAgentFixture(t, deployment, "personal", "claude-code")
	fixture.allowCrossProjectReads(t, true)
	var last *pgengram.Client
	for projectNumber := range 10 {
		last, _ = fixture.mustEnrol(t, fmt.Sprintf("project-%d", projectNumber))
		for sessionNumber := range 7 {
			mustRecordEvents(t, last, "claude-code", fmt.Sprintf("session-%d-%d", projectNumber, sessionNumber), sessionEvent(1, "prompt", "work", nil),
				sessionEvent(2, "turn_ended", "Done.", nil))
		}
	}
	list, err := last.ListProjects(testContext(t), pgengram.ListProjectsInput{})
	if err != nil {
		t.Fatal(err)
	}
	shown, omitted := 0, 0
	for _, project := range list.Projects {
		if len(project.RecentSessions) > 5 {
			t.Fatalf("too many sessions of one project: %d", len(project.RecentSessions))
		}
		shown, omitted = shown+len(project.RecentSessions), omitted+project.MoreSessions
	}
	if shown != 40 || omitted != 30 {
		t.Fatalf("shown %d, left out %d; want 40 and 30", shown, omitted)
	}
}
