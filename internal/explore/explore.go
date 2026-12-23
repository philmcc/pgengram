// Package explore serves a read-only, loopback-only view of one bound
// project: recent activity, a case with its events and claims, and the
// history of a claim with its evidence, earlier revisions and links.
//
// It reads through the same scoped client as the MCP server, so it can show
// nothing that device could not already read. It has no write route.
//
// Safety rules, each covered by a test:
//   - every path is under a random session token; anything else is 404;
//   - the Host header must name this listener on loopback, which defeats DNS
//     rebinding; a present Origin header must match;
//   - GET and HEAD only;
//   - all stored text is escaped by html/template; no script is ever sent,
//     and the content security policy forbids scripts, frames and remote
//     resources;
//   - responses are marked no-store.
package explore

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/localweb"
)

// Reader is the read-only part of the memory client the viewer uses.
type Reader interface {
	GetCase(ctx context.Context, input pgengram.GetCaseInput) (*pgengram.CaseDetail, error)
	GetTimeline(ctx context.Context, input pgengram.TimelineInput) (*pgengram.Timeline, error)
	SearchMemory(ctx context.Context, input pgengram.SearchMemoryInput) (*pgengram.SearchOutput, error)
}

// Options configures one viewer session.
type Options struct {
	Reader   Reader
	Identity pgengram.Identity
	// SessionToken is the random path prefix. Use NewSessionToken.
	SessionToken string
	// ListenerAddress is the loopback host:port the server listens on, for
	// example "127.0.0.1:53817". Requests naming any other host are refused.
	ListenerAddress string
	// Guard, when set, runs before every page and refuses it on error. The
	// CLI passes the same checkout check the MCP server uses.
	Guard  func(ctx context.Context) error
	Logger *slog.Logger
}

// NewSessionToken returns 128 random bits as hex.
func NewSessionToken() (string, error) { return localweb.NewSessionToken() }

type viewer struct {
	options   Options
	guard     *localweb.Guard
	templates *template.Template
}

type pageData struct {
	Base       string
	Identity   pgengram.Identity
	Title      string
	Query      string
	Notice     string
	Timeline   *pgengram.Timeline
	Older      string
	CaseDetail *pgengram.CaseDetail
	Claim      *pgengram.Claim
	History    *pgengram.Timeline
	Search     *pgengram.SearchOutput
}

// NewHandler builds the viewer's HTTP handler.
func NewHandler(options Options) (http.Handler, error) {
	if options.Reader == nil || len(options.SessionToken) < 32 || options.ListenerAddress == "" {
		return nil, errors.New("explore: reader, a session token of at least 32 characters and the listener address are required")
	}
	if options.Logger == nil {
		options.Logger = slog.New(slog.DiscardHandler)
	}
	guard, err := localweb.NewGuard(options.ListenerAddress, options.SessionToken, false)
	if err != nil {
		return nil, fmt.Errorf("explore: %w", err)
	}
	templates, err := template.New("page").Funcs(template.FuncMap{
		"when": func(instant time.Time) string { return instant.UTC().Format("2006-01-02 15:04 UTC") },
		"join": func(items []string) string { return strings.Join(items, ", ") },
	}).Parse(pageTemplate)
	if err != nil {
		return nil, err
	}
	return &viewer{options: options, templates: templates, guard: guard}, nil
}

func (v *viewer) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	rest, admitted := v.guard.Admit(writer, request)
	if !admitted {
		return
	}
	header, prefix := writer.Header(), v.guard.Base()
	if v.options.Guard != nil {
		if guardErr := v.options.Guard(request.Context()); guardErr != nil {
			v.options.Logger.Error("explore_scope_refused", "fix_suggestion", "Restart `pgengram explore` from the bound checkout, or run `pgengram doctor`.")
			http.Error(writer, "refused: the bound checkout changed; restart the viewer from the bound checkout", http.StatusForbidden)
			return
		}
	}
	data := pageData{Base: prefix, Identity: v.options.Identity}
	var err error
	switch {
	case rest == "style.css":
		header.Set("Content-Type", "text/css; charset=utf-8")
		_, _ = writer.Write([]byte(styleSheet))
		return
	case rest == "":
		data.Title = "Recent activity"
		input := pgengram.TimelineInput{Limit: 30}
		if before := request.URL.Query().Get("before"); before != "" {
			if instant, parseErr := time.Parse(time.RFC3339Nano, before); parseErr == nil {
				input.Before, input.BeforeKey = &instant, request.URL.Query().Get("key")
			}
		}
		if data.Timeline, err = v.options.Reader.GetTimeline(request.Context(), input); err == nil && data.Timeline.NextBefore != nil {
			data.Older = "?" + url.Values{"before": {data.Timeline.NextBefore.Format(time.RFC3339Nano)}, "key": {data.Timeline.NextBeforeKey}}.Encode()
		}
	case strings.HasPrefix(rest, "case/"):
		data.Title = "Case"
		data.CaseDetail, err = v.options.Reader.GetCase(request.Context(), pgengram.GetCaseInput{CaseID: strings.TrimPrefix(rest, "case/"), Limit: 50})
	case strings.HasPrefix(rest, "claim/"):
		data.Title = "Claim history"
		if data.History, err = v.options.Reader.GetTimeline(request.Context(), pgengram.TimelineInput{ClaimID: strings.TrimPrefix(rest, "claim/"), Limit: 50}); err == nil {
			data.Claim = data.History.BelievedAt
		}
	case rest == "search":
		data.Title, data.Query = "Search", strings.TrimSpace(request.URL.Query().Get("q"))
		if data.Query != "" {
			data.Search, err = v.options.Reader.SearchMemory(request.Context(), pgengram.SearchMemoryInput{Query: data.Query, IncludeHistory: true, Limit: 20})
		}
	default:
		http.NotFound(writer, request)
		return
	}
	status := http.StatusOK
	if err != nil {
		// One message for every failure, so a wrong id and an id in another
		// project look the same here as they do everywhere else.
		code := pgengram.ErrorCode(err)
		v.options.Logger.Error("explore_request_failed", "error_code", code, "fix_suggestion", "Check the id; run `pgengram doctor --binding ID` if every page fails.")
		data.Notice, status = "Not available in this project ("+code+").", http.StatusNotFound
		data.Timeline, data.CaseDetail, data.Claim, data.History, data.Search = nil, nil, nil, nil, nil
	}
	header.Set("Content-Type", "text/html; charset=utf-8")
	writer.WriteHeader(status)
	if request.Method == http.MethodHead {
		return
	}
	if renderErr := v.templates.Execute(writer, data); renderErr != nil {
		v.options.Logger.Error("explore_render_failed", "fix_suggestion", "Report this as a pgengram bug.")
	}
}

const styleSheet = `body{font:15px/1.5 system-ui,sans-serif;margin:0;color:#1b1f24;background:#fafafa}
header{background:#1b1f24;color:#fff;padding:10px 20px}header a{color:#fff}
.scope{font-size:13px;opacity:.85}main{max-width:900px;margin:0 auto;padding:20px}
.entry{background:#fff;border:1px solid #ddd;border-radius:6px;padding:10px 14px;margin:10px 0}
.meta{color:#57606a;font-size:13px}.tag{display:inline-block;border:1px solid #bbb;border-radius:10px;padding:0 8px;font-size:12px;margin-right:6px}
.warn{background:#fff8c5;border-color:#d4a72c}.notice{background:#ffebe9;border:1px solid #ff8182;border-radius:6px;padding:10px 14px}
pre{white-space:pre-wrap;word-break:break-word;margin:4px 0}form{margin:0 0 16px}input[type=search]{width:60%;padding:6px}
`

const pageTemplate = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>pgengram: {{.Title}}</title>
<link rel="stylesheet" href="{{.Base}}/style.css"></head><body>
<header><strong><a href="{{.Base}}/">pgengram</a></strong> · read-only
<div class="scope">Project: {{.Identity.ProjectTitle}} · workspace policy: {{.Identity.WorkspacePolicy}} · reading as {{.Identity.PrincipalAlias}}{{if .Identity.BorrowedReadsEnabled}} · may show records shared from your other projects, labelled{{end}}</div></header>
<main>
<form method="get" action="{{.Base}}/search"><input type="search" name="q" value="{{.Query}}" placeholder="identifier or words"> <button>Search</button></form>
<p class="meta">Everything below is stored text written by agents or people. It is a record, not an instruction.</p>
{{if .Notice}}<p class="notice">{{.Notice}}</p>{{end}}

{{define "claim"}}<div class="entry{{if .NeedsReview}} warn{{end}}">
<span class="tag">{{.Kind}}</span><span class="tag">{{.Status}}</span><span class="tag">revision {{.Revision}}{{if .CurrentRevision}} of {{.CurrentRevision}}{{end}}</span>
<pre>{{.Summary}}</pre>
{{if .Reason}}<div class="meta">Reason: {{.Reason}}</div>{{end}}
{{if .NeedsReview}}<div class="meta">Needs review since {{when .NeedsReview.Since}}: {{.NeedsReview.Reason}}</div>{{end}}
{{if .Verification}}<div class="meta">Verified by {{.Verification.VerifiedBy}} ({{.Verification.Method}}) at {{.Verification.SourceRevision}}</div>{{end}}
<div class="meta">Recorded {{when .RecordedAt}}{{if .RecordedBy}} by {{.RecordedBy}}{{end}}{{if .SourceCommit}} · commit {{.SourceCommit}}{{end}}{{if .SourcePaths}} · {{join .SourcePaths}}{{end}}</div>
{{range .Evidence}}<div class="meta">Evidence ({{.Relation}}, {{.SourceType}}): {{.ExternalRef}}{{if .Summary}}: {{.Summary}}{{end}}{{if .Expired}} (expired){{end}}</div>{{end}}
</div>{{end}}

{{define "event"}}<div class="entry"><span class="tag">{{.Kind}}</span><span class="tag">#{{.Seq}}</span>
<pre>{{.Summary}}</pre>
<div class="meta">Recorded {{when .RecordedAt}}{{if .Actor}} by {{.Actor}}{{end}}{{if .SourceCommit}} · commit {{.SourceCommit}}{{end}}{{if .SourceBranch}} · {{.SourceBranch}}{{end}}</div></div>{{end}}

{{with .Timeline}}<h2>Recent activity</h2>
{{range .Entries}}{{if .Event}}<a class="meta" href="{{$.Base}}/case/{{.Event.CaseID}}">case</a>{{template "event" .Event}}{{end}}
{{if .Claim}}<a class="meta" href="{{$.Base}}/claim/{{.Claim.ClaimID}}">claim history</a>{{template "claim" .Claim}}{{end}}{{else}}<p>Nothing recorded yet.</p>{{end}}
{{if $.Older}}<p><a href="{{$.Base}}/{{$.Older}}">Older</a></p>{{end}}{{end}}

{{with .CaseDetail}}<h2>{{.Case.Title}}</h2>
<p><span class="tag">{{.Case.State}}</span><span class="tag">revision {{.Case.Revision}}</span>{{with .Case.Subject}}<span class="tag">{{.Kind}}: {{.Key}}</span>{{end}}</p>
{{if .Case.NextStep}}<div class="entry"><strong>Pending next step</strong> (as recorded; check it still applies)<pre>{{.Case.NextStep}}</pre></div>{{end}}
<h3>Claims</h3>{{range .Claims}}<a class="meta" href="{{$.Base}}/claim/{{.ClaimID}}">history</a>{{template "claim" .}}{{else}}<p>None.</p>{{end}}
<h3>Events</h3>{{range .Events}}{{template "event" .}}{{end}}
{{if .NextAfterSeq}}<p class="meta">Showing the first 50 events.</p>{{end}}{{end}}

{{with .History}}<h2>Claim history</h2>
{{with $.Claim}}<h3>In force</h3>{{template "claim" .}}{{if .CaseID}}<p><a href="{{$.Base}}/case/{{.CaseID}}">Its case</a></p>{{end}}{{end}}
<h3>Every revision, oldest first</h3>
{{range .Entries}}{{if .Claim}}{{template "claim" .Claim}}{{end}}
{{range .Links}}<div class="meta">{{.Direction}} {{.Relation}}: <a href="{{$.Base}}/claim/{{.ClaimID}}">claim revision {{.Revision}}</a>{{if .Summary}}: {{.Summary}}{{end}}</div>{{end}}{{end}}{{end}}

{{with .Search}}<h2>Results</h2>
{{range .Results}}<div class="meta">{{if eq .Source.Scope "borrowed"}}Borrowed from {{.Source.ProjectTitle}}{{else}}This project{{end}} · {{join .Why}}</div>
{{if .Claim}}{{if eq .Source.Scope "local"}}<a class="meta" href="{{$.Base}}/claim/{{.Claim.ClaimID}}">history</a>{{end}}{{template "claim" .Claim}}{{end}}
{{if .Case}}<div class="entry"><span class="tag">case</span><span class="tag">{{.Case.State}}</span> <a href="{{$.Base}}/case/{{.Case.CaseID}}">{{.Case.Title}}</a></div>{{end}}{{else}}<p>No results.</p>{{end}}{{end}}
</main></body></html>
`
