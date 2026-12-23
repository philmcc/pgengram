package explore_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/explore"
	"github.com/philmcc/pgengram/internal/testpg"
)

type viewerFixture struct {
	address string
	token   string
	base    string
}

func (f *viewerFixture) request(t *testing.T, method, path string, headers map[string]string) (int, string, http.Header) {
	t.Helper()
	request, err := http.NewRequest(method, "http://"+f.address+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		if name == "Host" {
			request.Host = value
		} else {
			request.Header.Set(name, value)
		}
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body), response.Header
}

func startViewer(t *testing.T, client *pgengram.Client) *viewerFixture {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	token, err := explore.NewSessionToken()
	if err != nil {
		t.Fatal(err)
	}
	identity, err := client.WhoAmI(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	handler, err := explore.NewHandler(explore.Options{Reader: client, Identity: *identity, SessionToken: token, ListenerAddress: listener.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return &viewerFixture{address: listener.Addr().String(), token: token, base: "/s/" + token}
}

func TestViewerShowsOnlyTheBoundProjectEscapesStoredTextAndRefusesEverythingElse(t *testing.T) {
	cluster := testpg.Clusters(t, 1)[0]
	deployment := testpg.NewDeployment(t, cluster, "standard")
	ctx := context.Background()
	workspaceID := deployment.MustWorkspace(t, "personal")
	scopeP, scopeQ := deployment.MustProject(t, workspaceID, "p", "Same title"), deployment.MustProject(t, workspaceID, "q", "Same title")
	deviceID := deployment.MustDevice(t, workspaceID, "laptop", true)
	newClient := func(scope testpg.Scope, alias string) *pgengram.Client {
		login := deployment.MustLogin(t, scope, deviceID, alias, "read", "write", "verify")
		client, err := pgengram.New(login.Pool, pgengram.Binding{DeploymentID: deployment.DeploymentID, ProjectID: scope.ProjectID})
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	clientP, clientQ := newClient(scopeP, "claude-code"), newClient(scopeQ, "codex")
	const hostile = `<script>alert("x")</script><img src=x onerror=alert(1)>`
	ownMarker, foreignMarker := "viewerownmarker"+testpg.RandomToken(6), "viewerforeignmarker"+testpg.RandomToken(6)
	own, err := clientP.LeaveHandover(ctx, pgengram.HandoverInput{Title: "Own case " + ownMarker + " " + hostile, Observed: "observed " + hostile, NextStep: "next " + hostile,
		RuledOut: []pgengram.RuledOutInput{{Explanation: "ruled out " + ownMarker + " " + hostile, Reason: "because " + hostile}}})
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := clientQ.LeaveHandover(ctx, pgengram.HandoverInput{Title: "Foreign case " + foreignMarker, Observed: "observed " + foreignMarker, NextStep: "next " + foreignMarker,
		RuledOut: []pgengram.RuledOutInput{{Explanation: "ruled out " + foreignMarker, Reason: "because"}}})
	if err != nil {
		t.Fatal(err)
	}
	// A second revision, so the claim page has history to show.
	if _, err := clientP.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: own.RuledOutClaimIDs[0], RequestID: "33333333-3333-4333-8333-333333333333", ExpectedRevision: 2,
		Status: "withdrawn", Reason: "withdrawn " + ownMarker}); err != nil {
		t.Fatal(err)
	}
	viewer := startViewer(t, clientP)
	// For looking at the pages by hand: PGENGRAM_VIEWER_HOLD=2m go test -run Escapes -v
	if hold, err := time.ParseDuration(os.Getenv("PGENGRAM_VIEWER_HOLD")); err == nil && hold > 0 {
		t.Logf("viewer: http://%s%s/ case: %s claim: %s", viewer.address, viewer.base, own.CaseID, own.RuledOutClaimIDs[0])
		_ = os.WriteFile(os.Getenv("PGENGRAM_VIEWER_HOLD_FILE"), []byte("http://"+viewer.address+viewer.base+"/ "+own.CaseID+" "+own.RuledOutClaimIDs[0]), 0o600)
		time.Sleep(hold)
	}

	// Every page: the project's own content, escaped; nothing of the other project.
	pages := map[string]string{
		"activity": viewer.base + "/",
		"case":     viewer.base + "/case/" + own.CaseID,
		"claim":    viewer.base + "/claim/" + own.RuledOutClaimIDs[0],
		"search":   viewer.base + "/search?q=" + ownMarker,
	}
	for name, path := range pages {
		status, body, headers := viewer.request(t, http.MethodGet, path, nil)
		if status != http.StatusOK || !strings.Contains(body, ownMarker) {
			t.Fatalf("%s: status %d, own content shown=%v", name, status, strings.Contains(body, ownMarker))
		}
		if strings.Contains(body, "<script") || strings.Contains(body, "<img") || strings.Contains(body, "onerror=alert(1)>") && !strings.Contains(body, "&lt;img") {
			t.Fatalf("%s: stored text reached the page unescaped", name)
		}
		if !strings.Contains(body, "&lt;script&gt;") {
			t.Fatalf("%s: the hostile text should be visible as escaped text", name)
		}
		if strings.Contains(body, foreignMarker) {
			t.Fatalf("%s: another project's content is shown", name)
		}
		if headers.Get("Cache-Control") != "no-store" || !strings.Contains(headers.Get("Content-Security-Policy"), "default-src 'none'") ||
			strings.Contains(headers.Get("Content-Security-Policy"), "script-src") || headers.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: missing protective headers: %v", name, headers)
		}
		if !strings.Contains(body, "read-only") || !strings.Contains(body, "Same title") {
			t.Fatalf("%s: the scope banner must name the project and say read-only", name)
		}
	}
	// The claim page shows the earlier revision as well as the one in force.
	if _, body, _ := viewer.request(t, http.MethodGet, pages["claim"], nil); !strings.Contains(body, "withdrawn") || !strings.Contains(body, "ruled_out") || !strings.Contains(body, "because") {
		t.Fatal("claim history must show earlier revisions, statuses and evidence")
	}

	// Another project's ids look exactly like ids that do not exist.
	for name, path := range map[string]string{
		"foreign case":    viewer.base + "/case/" + foreign.CaseID,
		"foreign claim":   viewer.base + "/claim/" + foreign.RuledOutClaimIDs[0],
		"absent case":     viewer.base + "/case/00000000-0000-4000-8000-000000000000",
		"malformed claim": viewer.base + "/claim/not-a-uuid",
	} {
		status, body, _ := viewer.request(t, http.MethodGet, path, nil)
		if status != http.StatusNotFound || strings.Contains(body, foreignMarker) {
			t.Fatalf("%s: want 404 without content, got %d", name, status)
		}
	}
	if _, body, _ := viewer.request(t, http.MethodGet, viewer.base+"/search?q="+foreignMarker, nil); strings.Contains(body, "Foreign case") || !strings.Contains(body, "No results.") {
		t.Fatal("search must not find another project's records")
	}
	// Positive control: the other project's own viewer does show them.
	if _, body, _ := startViewer(t, clientQ).request(t, http.MethodGet, "/s/"+"x", nil); strings.Contains(body, foreignMarker) {
		t.Fatal("a wrong token must show nothing")
	}
	otherViewer := startViewer(t, clientQ)
	if status, body, _ := otherViewer.request(t, http.MethodGet, otherViewer.base+"/case/"+foreign.CaseID, nil); status != http.StatusOK || !strings.Contains(body, foreignMarker) {
		t.Fatal("control: the rightful project must see its own case")
	}

	refusals := []struct {
		name, method, path string
		headers            map[string]string
		wantStatus         int
	}{
		{"no token", http.MethodGet, "/", nil, http.StatusNotFound},
		{"wrong token", http.MethodGet, "/s/" + strings.Repeat("0", 32) + "/", nil, http.StatusNotFound},
		{"token as a prefix of a longer one", http.MethodGet, "/s/" + viewer.token + "0/", nil, http.StatusNotFound},
		{"unknown page", http.MethodGet, viewer.base + "/admin", nil, http.StatusNotFound},
		{"another host name (DNS rebinding)", http.MethodGet, viewer.base + "/", map[string]string{"Host": "attacker.example:80"}, http.StatusForbidden},
		{"another port on loopback", http.MethodGet, viewer.base + "/", map[string]string{"Host": "127.0.0.1:1"}, http.StatusForbidden},
		{"cross-origin request", http.MethodGet, viewer.base + "/", map[string]string{"Origin": "https://attacker.example"}, http.StatusForbidden},
		{"POST", http.MethodPost, viewer.base + "/", nil, http.StatusMethodNotAllowed},
		{"DELETE", http.MethodDelete, viewer.base + "/case/" + own.CaseID, nil, http.StatusMethodNotAllowed},
	}
	for _, refusal := range refusals {
		status, body, _ := viewer.request(t, refusal.method, refusal.path, refusal.headers)
		if status != refusal.wantStatus || strings.Contains(body, ownMarker) {
			t.Fatalf("%s: want %d and no content, got %d", refusal.name, refusal.wantStatus, status)
		}
	}
	// The style sheet is served locally; the page references nothing remote.
	if status, _, headers := viewer.request(t, http.MethodGet, viewer.base+"/style.css", nil); status != http.StatusOK || !strings.HasPrefix(headers.Get("Content-Type"), "text/css") {
		t.Fatal("the style sheet must be a local asset")
	}
	if _, body, _ := viewer.request(t, http.MethodGet, viewer.base+"/", nil); strings.Contains(body, "http://") || strings.Contains(body, "https://") || strings.Contains(body, "//cdn") {
		t.Fatal("the page must not reference any remote resource")
	}
}

func TestNewHandlerRefusesNonLoopbackListenerAndShortToken(t *testing.T) {
	for name, options := range map[string]explore.Options{
		"public listener": {Reader: &pgengram.Client{}, SessionToken: strings.Repeat("a", 32), ListenerAddress: "0.0.0.0:8080"},
		"short token":     {Reader: &pgengram.Client{}, SessionToken: "short", ListenerAddress: "127.0.0.1:8080"},
		"no reader":       {SessionToken: strings.Repeat("a", 32), ListenerAddress: "127.0.0.1:8080"},
	} {
		if _, err := explore.NewHandler(options); err == nil {
			t.Fatalf("%s must be refused", name)
		}
	}
}

type countingReader struct{ calls int }

func (r *countingReader) GetCase(context.Context, pgengram.GetCaseInput) (*pgengram.CaseDetail, error) {
	r.calls++
	return &pgengram.CaseDetail{}, nil
}

func (r *countingReader) GetTimeline(context.Context, pgengram.TimelineInput) (*pgengram.Timeline, error) {
	r.calls++
	return &pgengram.Timeline{}, nil
}

func (r *countingReader) SearchMemory(context.Context, pgengram.SearchMemoryInput) (*pgengram.SearchOutput, error) {
	r.calls++
	return &pgengram.SearchOutput{}, nil
}

func TestViewerReadsNothingWhenTheCheckoutGuardRefusesOrTheRequestIsRefused(t *testing.T) {
	reader := &countingReader{}
	guardError := errors.New("wrong checkout")
	token := strings.Repeat("ab", 16)
	handler, err := explore.NewHandler(explore.Options{Reader: reader, SessionToken: token, ListenerAddress: "127.0.0.1:4444",
		Guard: func(context.Context) error { return guardError }})
	if err != nil {
		t.Fatal(err)
	}
	serve := func(method, path, host string) int {
		request := httptest.NewRequest(method, "http://127.0.0.1:4444"+path, nil)
		request.Host = host
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code
	}
	if status := serve(http.MethodGet, "/s/"+token+"/", "127.0.0.1:4444"); status != http.StatusForbidden || reader.calls != 0 {
		t.Fatalf("a refusing guard must stop the page before any read: status %d, reads %d", status, reader.calls)
	}
	guardError = nil
	if status := serve(http.MethodGet, "/s/"+token+"/", "127.0.0.1:4444"); status != http.StatusOK || reader.calls != 1 {
		t.Fatalf("with the guard passing the page is served: status %d, reads %d", status, reader.calls)
	}
	for name, status := range map[string]int{
		"wrong host":  serve(http.MethodGet, "/s/"+token+"/", "evil.example"),
		"wrong token": serve(http.MethodGet, "/s/"+strings.Repeat("0", 32)+"/", "127.0.0.1:4444"),
		"post":        serve(http.MethodPost, "/s/"+token+"/", "127.0.0.1:4444"),
	} {
		if status == http.StatusOK || reader.calls != 1 {
			t.Fatalf("%s: must be refused before any read (status %d, reads %d)", name, status, reader.calls)
		}
	}
}
