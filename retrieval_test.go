package pgengram_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/philmcc/pgengram"
)

// The "two clocks" rule: select the latest revision recorded
// by the knowledge time first, then apply validity and status.
func TestSearchKnownAtReturnsWhatWasBelievedThenAfterLaterCorrection(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	monday := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	sunday := monday.Add(-24 * time.Hour)
	original, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
		Subject: pgengram.SubjectRef{Kind: "incident", Key: "briefing-latency"}, Predicate: "onset", Kind: "fact",
		Summary: "The briefing latency regression began on Monday", ValidFrom: &monday, Identifiers: []string{"briefing-latency"}})
	if err != nil {
		t.Fatal(err)
	}
	history, err := fixture.Client.GetTimeline(ctx, pgengram.TimelineInput{ClaimID: original.ClaimID})
	if err != nil || len(history.Entries) != 1 {
		t.Fatalf("timeline: %v", err)
	}
	time.Sleep(60 * time.Millisecond)
	betweenRevisions := history.Entries[0].Claim.RecordedAt.Add(20 * time.Millisecond)
	if _, err := fixture.Client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: original.ClaimID, RequestID: newRequestID(),
		ExpectedRevision: 1, Reason: "Source correction: logs show the first slow request on Sunday",
		Summary: "The briefing latency regression began on Sunday", ValidFrom: &sunday}); err != nil {
		t.Fatal(err)
	}

	current, err := fixture.Client.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: "briefing latency regression began"})
	if err != nil || len(current.Results) != 1 || !strings.Contains(current.Results[0].Claim.Summary, "Sunday") || current.Results[0].Claim.Revision != 2 {
		t.Fatalf("current view must be the corrected record: %s err=%v", mustJSON(t, current), err)
	}
	historical, err := fixture.Client.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: "briefing latency regression began", KnownAt: &betweenRevisions})
	if err != nil || len(historical.Results) != 1 || !strings.Contains(historical.Results[0].Claim.Summary, "Monday") || historical.Results[0].Claim.Revision != 1 {
		t.Fatalf("historical view must preserve the older answer: %s err=%v", mustJSON(t, historical), err)
	}
	// A question about Monday afternoon uses the corrected record, which is valid from Sunday.
	mondayAfternoon := monday.Add(6 * time.Hour)
	aboutMonday, err := fixture.Client.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: "briefing-latency", ValidAt: &mondayAfternoon})
	if err != nil || len(aboutMonday.Results) != 1 || aboutMonday.Results[0].Claim.Revision != 2 {
		t.Fatalf("validity filter must apply to the selected revision: %s err=%v", mustJSON(t, aboutMonday), err)
	}
	// Sunday morning is outside the old revision's validity: the historical view must not match it.
	sundayNoon := sunday.Add(3 * time.Hour)
	oldAboutSunday, _ := fixture.Client.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: "briefing-latency", ValidAt: &sundayNoon, KnownAt: &betweenRevisions})
	if len(oldAboutSunday.Results) != 0 {
		t.Fatalf("as known then, nothing was believed about Sunday: %s", mustJSON(t, oldAboutSunday))
	}
	believed, err := fixture.Client.GetTimeline(ctx, pgengram.TimelineInput{ClaimID: original.ClaimID, KnownAt: &betweenRevisions})
	if err != nil || believed.BelievedAt == nil || believed.BelievedAt.Revision != 1 || len(believed.Entries) != 1 {
		t.Fatalf("timeline as-of must stop at revision 1: %s err=%v", mustJSON(t, believed), err)
	}

	// Withdraw the claim. The current view drops it; reversing the two clocks
	// would wrongly resurrect revision 2 here.
	if _, err := fixture.Client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: original.ClaimID, RequestID: newRequestID(),
		ExpectedRevision: 2, Reason: "The whole incident was a monitoring artefact", Status: "withdrawn"}); err != nil {
		t.Fatal(err)
	}
	afterWithdrawal, _ := fixture.Client.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: "briefing latency regression began"})
	if len(afterWithdrawal.Results) != 0 {
		t.Fatalf("a withdrawn claim must not be recalled: %s", mustJSON(t, afterWithdrawal))
	}
	withHistory, _ := fixture.Client.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: "briefing latency regression began", IncludeHistory: true})
	if len(withHistory.Results) != 1 || withHistory.Results[0].Claim.Status != "withdrawn" {
		t.Fatalf("explicit history must show the withdrawal: %s", mustJSON(t, withHistory))
	}
	stillHistorical, _ := fixture.Client.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: "briefing latency regression began", KnownAt: &betweenRevisions})
	if len(stillHistorical.Results) != 1 || stillHistorical.Results[0].Claim.Revision != 1 {
		t.Fatalf("the past view is preserved after withdrawal: %s", mustJSON(t, stillHistorical))
	}
}

// Two cases named "timeout" in different modules.
func TestResumeWithAmbiguousQueryReturnsCandidateTitlesOnly(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	secretNextStep := canary("nextstep")
	for _, module := range []string{"api/client", "worker/queue"} {
		if _, err := fixture.Client.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "timeout in " + module,
			Subject: &pgengram.SubjectRef{Kind: "module", Key: module}, NextStep: secretNextStep}); err != nil {
			t.Fatal(err)
		}
	}
	brief, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{Query: "resume the timeout work"})
	if err != nil {
		t.Fatal(err)
	}
	if brief.Status != "candidates" || len(brief.Candidates) != 2 || brief.Case != nil || brief.NextAction != nil {
		t.Fatalf("want two candidates and no content: %s", mustJSON(t, brief))
	}
	if strings.Contains(mustJSON(t, brief), secretNextStep) {
		t.Fatal("candidates must not disclose case content")
	}
	// The exact subject disambiguates and resumes directly.
	exact, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{Subject: &pgengram.SubjectRef{Kind: "module", Key: "worker/queue"}})
	if err != nil || exact.Status != "resumed" || exact.Case.Title != "timeout in worker/queue" || exact.NextAction.Text != secretNextStep {
		t.Fatalf("exact subject must resume its case: %s err=%v", mustJSON(t, exact), err)
	}
	// No selector lists recent open work by title only.
	unselected, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{})
	if err != nil || unselected.Status != "candidates" || strings.Contains(mustJSON(t, unselected), secretNextStep) {
		t.Fatalf("no selector must list titles only: %s err=%v", mustJSON(t, unselected), err)
	}
}

func TestResumeEmptyProjectReturnsNoneAndUnknownCaseIsUnavailable(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	brief, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{})
	if err != nil || brief.Status != "none" {
		t.Fatalf("empty project: %s err=%v", mustJSON(t, brief), err)
	}
	if _, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{CaseID: newRequestID()}); !errors.Is(err, pgengram.ErrUnavailable) {
		t.Fatalf("unknown case id must be unavailable, got %v", err)
	}
	found, err := fixture.Client.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: "anything at all"})
	if err != nil || found.Results == nil || len(found.Results) != 0 {
		t.Fatalf("empty search must return an empty list: %s err=%v", mustJSON(t, found), err)
	}
}

func TestBriefStaysWithinByteBudgetAndPointsToOverflow(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	opened := mustOpenCase(t, ctx, fixture.Client, "Large history")
	longText := strings.Repeat("detail ", 250)
	revision := 1
	for i := 0; i < 14; i++ {
		if _, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(), CaseID: opened.CaseID,
			Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"}, Predicate: fmt.Sprintf("p%d", i), Kind: "hypothesis",
			Summary: fmt.Sprintf("Hypothesis %d %s", i, longText)}); err != nil {
			t.Fatal(err)
		}
		receipt, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: newRequestID(), ExpectedRevision: revision,
			Event: pgengram.CheckpointEvent{Kind: "attempt", Summary: fmt.Sprintf("Attempt %d %s", i, longText), NextStep: "Next " + longText[:200]}})
		if err != nil {
			t.Fatal(err)
		}
		revision = receipt.Revision
	}
	for _, budget := range []int{0, 1024, 8192, 100000} {
		var raw []byte
		input := map[string]any{"case_id": opened.CaseID}
		if budget > 0 {
			input["max_bytes"] = budget
		}
		encoded, _ := json.Marshal(input)
		if err := fixture.Login.Pool.QueryRow(ctx, `SELECT engram.resume_work($1::uuid, $2::uuid, $3::jsonb)::text`,
			fixture.Deployment.DeploymentID, fixture.Scope.ProjectID, string(encoded)).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		effective := budget
		if budget == 0 {
			effective = 3200
		}
		if effective > 8192 {
			effective = 8192
		}
		brief := pgengram.Brief{}
		if err := json.Unmarshal(raw, &brief); err != nil {
			t.Fatal(err)
		}
		if len(raw) > 8192 {
			t.Fatalf("budget %d: hard cap exceeded with %d bytes", budget, len(raw))
		}
		if !brief.Truncated || brief.ExpandWith == "" || brief.Case == nil {
			t.Fatalf("budget %d: overflow must be flagged with a pointer: %d bytes truncated=%v", budget, len(raw), brief.Truncated)
		}
		if len(raw) > effective && len(brief.Unresolved) > 1 {
			t.Fatalf("budget %d: %d bytes returned without reducing detail", budget, len(raw))
		}
	}
}

func TestTimelineOfCaseProjectAndClaimLinks(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	opened := mustOpenCase(t, ctx, fixture.Client, "Timeline")
	revision := 1
	for i := 0; i < 5; i++ {
		receipt, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: newRequestID(), ExpectedRevision: revision,
			Event: pgengram.CheckpointEvent{Kind: "note", Summary: fmt.Sprintf("note %d", i)}})
		if err != nil {
			t.Fatal(err)
		}
		revision = receipt.Revision
	}
	firstPage, err := fixture.Client.GetTimeline(ctx, pgengram.TimelineInput{CaseID: opened.CaseID, Limit: 4})
	if err != nil || len(firstPage.Entries) != 4 || firstPage.NextAfterSeq != 4 || firstPage.Entries[0].Event.Seq != 1 {
		t.Fatalf("first page: %s err=%v", mustJSON(t, firstPage), err)
	}
	secondPage, err := fixture.Client.GetTimeline(ctx, pgengram.TimelineInput{CaseID: opened.CaseID, Limit: 4, AfterSeq: firstPage.NextAfterSeq})
	if err != nil || len(secondPage.Entries) != 2 || secondPage.NextAfterSeq != 0 || secondPage.Entries[1].Event.Seq != 6 {
		t.Fatalf("second page: %s err=%v", mustJSON(t, secondPage), err)
	}

	evidence, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
		Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"}, Predicate: "measurement", Kind: "fact", Summary: "Responses above 64 KiB are rejected"})
	if err != nil {
		t.Fatal(err)
	}
	decision, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
		Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"}, Predicate: "chosen_fix", Kind: "decision", Summary: "Stream the response instead of raising the cap",
		Links: []pgengram.LinkInput{{ToClaim: evidence.ClaimID, Relation: "motivated_by"}}})
	if err != nil {
		t.Fatal(err)
	}
	decisionHistory, err := fixture.Client.GetTimeline(ctx, pgengram.TimelineInput{ClaimID: decision.ClaimID})
	if err != nil || len(decisionHistory.Entries) != 1 || len(decisionHistory.Entries[0].Links) != 1 {
		t.Fatalf("decision timeline: %s err=%v", mustJSON(t, decisionHistory), err)
	}
	if link := decisionHistory.Entries[0].Links[0]; link.Direction != "out" || link.Relation != "motivated_by" || link.ClaimID != evidence.ClaimID || link.Revision != 1 {
		t.Fatalf("link must point at the exact source revision: %+v", link)
	}
	evidenceHistory, _ := fixture.Client.GetTimeline(ctx, pgengram.TimelineInput{ClaimID: evidence.ClaimID})
	if len(evidenceHistory.Entries[0].Links) != 1 || evidenceHistory.Entries[0].Links[0].Direction != "in" {
		t.Fatalf("reverse link missing: %s", mustJSON(t, evidenceHistory))
	}
	// A link to a claim that does not exist in this project is unavailable.
	if _, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
		Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"}, Predicate: "x", Kind: "fact", Summary: "x",
		Links: []pgengram.LinkInput{{ToClaim: newRequestID(), Relation: "depends_on"}}}); !errors.Is(err, pgengram.ErrUnavailable) {
		t.Fatalf("link to unknown claim must be unavailable, got %v", err)
	}

	project, err := fixture.Client.GetTimeline(ctx, pgengram.TimelineInput{Limit: 3})
	if err != nil || project.Scope != "project" || len(project.Entries) != 3 || project.NextBefore == nil {
		t.Fatalf("project timeline: %s err=%v", mustJSON(t, project), err)
	}
	if _, err := fixture.Client.GetTimeline(ctx, pgengram.TimelineInput{CaseID: opened.CaseID, ClaimID: decision.ClaimID}); !errors.Is(err, pgengram.ErrValidation) {
		t.Fatalf("both selectors must fail validation, got %v", err)
	}
}

// Punctuation-sensitive identifiers must match exactly and not through tokenisation accidents.
func TestSearchExactIdentifierPreservesPunctuation(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	if _, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
		Subject: pgengram.SubjectRef{Kind: "symbol", Key: "pkg/report.(*Builder).Build_v2"}, Predicate: "behaviour", Kind: "fact",
		Summary: "Returns ErrTooLarge above the cap", Identifiers: []string{"pkg/report.(*Builder).Build_v2", "ERR_TOO_LARGE"}}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"pkg/report.(*Builder).Build_v2", "what does ERR_TOO_LARGE mean?", "err_too_large"} {
		found, err := fixture.Client.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: query})
		if err != nil || len(found.Results) != 1 || found.Results[0].Why[0] != "exact_identifier" {
			t.Fatalf("query %q: %s err=%v", query, mustJSON(t, found), err)
		}
	}
	// A different identifier is never reported as an exact match.
	for _, query := range []string{"pkg/report.(*Builder).Build_v3", "ERR_TOO"} {
		found, _ := fixture.Client.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: query})
		for _, result := range found.Results {
			if contains(result.Why, "exact_identifier") {
				t.Fatalf("query %q must not be an exact match: %s", query, mustJSON(t, found))
			}
		}
	}
}

func TestNextStepWithoutPathsInheritsPathsFromEarlierCaseEvent(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	casePaths := []string{"report/totals.py", "tests/test_totals.py"}
	opened, err := fixture.Client.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "monthly total misses last day",
		Subject: &pgengram.SubjectRef{Kind: "test", Key: "tests/test_totals.py::last_day"}, Provenance: &pgengram.Provenance{Paths: casePaths}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{RequestID: newRequestID(), CaseID: opened.CaseID, ExpectedRevision: opened.Revision,
		Event: pgengram.CheckpointEvent{Kind: "observation", Summary: "end bound is the last day", NextStep: "fix month_range_utc"}}); err != nil {
		t.Fatal(err)
	}
	brief, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{CaseID: opened.CaseID})
	if err != nil || brief.NextAction == nil {
		t.Fatalf("resume: %s err=%v", mustJSON(t, brief), err)
	}
	if strings.Join(brief.NextAction.SourcePaths, ",") != strings.Join(casePaths, ",") || !brief.NextAction.SourcePathsInherited {
		t.Fatalf("a next step recorded without paths must inherit the case's paths and say so: %s", mustJSON(t, brief.NextAction))
	}
	// A next step that lists its own paths keeps them and is not marked inherited.
	ownPaths := []string{"report/timestamps.py"}
	if _, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{RequestID: newRequestID(), CaseID: opened.CaseID, ExpectedRevision: opened.Revision + 1,
		Event: pgengram.CheckpointEvent{Kind: "observation", Summary: "parser also suspicious", NextStep: "check the parser"}, Provenance: &pgengram.Provenance{Paths: ownPaths}}); err != nil {
		t.Fatal(err)
	}
	brief, err = fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{CaseID: opened.CaseID})
	if err != nil || strings.Join(brief.NextAction.SourcePaths, ",") != "report/timestamps.py" || brief.NextAction.SourcePathsInherited {
		t.Fatalf("own paths must win: %s err=%v", mustJSON(t, brief), err)
	}
}

func TestRuledOutWithoutEvidenceIsRefusedWithMessageNamingTheEvidenceField(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	opened, err := fixture.Client.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "monthly total misses last day"})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(), CaseID: opened.CaseID, Kind: "hypothesis",
		Subject: pgengram.SubjectRef{Kind: "path", Key: "report/timestamps.py"}, Predicate: "causes_failure", Summary: "timezone parsing is the cause"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{RequestID: newRequestID(), CaseID: opened.CaseID, ExpectedRevision: opened.Revision,
		Event: pgengram.CheckpointEvent{Kind: "hypothesis_ruled_out", ClaimID: claim.ClaimID, Reason: "parser converts correctly"}})
	if !errors.Is(err, pgengram.ErrValidation) || !strings.Contains(err.Error(), "event.evidence") {
		t.Fatalf("refusal must name the missing field event.evidence, got %v", err)
	}
}

func TestResumeAfterCaseClosedPointsToRecentlyClosedCaseByTitleOnly(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	subject := &pgengram.SubjectRef{Kind: "test", Key: "tests/test_totals.py::last_day"}
	closingSummary := canary("closingsummary")
	opened, err := fixture.Client.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "monthly totals test fails", Subject: subject, NextStep: "fix month_range_utc"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{RequestID: newRequestID(), CaseID: opened.CaseID, ExpectedRevision: opened.Revision,
		Event: pgengram.CheckpointEvent{Kind: "case_closed", NewState: "resolved", Summary: closingSummary}}); err != nil {
		t.Fatal(err)
	}
	for name, input := range map[string]pgengram.ResumeWorkInput{
		"query":   {Query: "monthly totals test failure"},
		"subject": {Subject: subject},
	} {
		brief, err := fixture.Client.ResumeWork(ctx, input)
		if err != nil || brief.Status != "none" || brief.NextAction != nil || brief.Case != nil {
			t.Fatalf("%s: closed work must not resume automatically: %s err=%v", name, mustJSON(t, brief), err)
		}
		if len(brief.RecentlyClosed) != 1 || brief.RecentlyClosed[0].CaseID != opened.CaseID || brief.RecentlyClosed[0].State != "resolved" {
			t.Fatalf("%s: want one recently closed pointer: %s", name, mustJSON(t, brief))
		}
		if strings.Contains(mustJSON(t, brief), closingSummary) {
			t.Fatalf("%s: the pointer must be title only", name)
		}
	}
	unrelated, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{Query: "add currency formatting helper"})
	if err != nil || unrelated.Status != "none" || len(unrelated.RecentlyClosed) != 0 {
		t.Fatalf("an unrelated task must get nothing: %s err=%v", mustJSON(t, unrelated), err)
	}
	noSelector, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{})
	if err != nil || noSelector.Status != "none" || len(noSelector.RecentlyClosed) != 0 {
		t.Fatalf("no selector must not list closed work: %s err=%v", mustJSON(t, noSelector), err)
	}
	// The pointer leads to the outcome by exact id.
	exact, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{CaseID: opened.CaseID})
	if err != nil || exact.Status != "resumed" || exact.Case.State != "resolved" {
		t.Fatalf("exact id must read the closed case: %s err=%v", mustJSON(t, exact), err)
	}
}

func TestResumeQueryNamingTheTestFileOrARecordedPathFindsTheCaseAsCandidate(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	receipt, err := fixture.Client.LeaveHandover(ctx, pgengram.HandoverInput{Title: "Naive feed timestamps must be Europe/Berlin, not UTC",
		Subject:  &pgengram.SubjectRef{Kind: "test", Key: "tests/test_totals.py::MonthlyTotalsTest.test_january_total_matches_provider_reconciliation"},
		Observed: "offset-less timestamps are parsed as UTC", NextStep: "read them as Europe/Berlin",
		Provenance: &pgengram.Provenance{Paths: []string{"report/timestamps.py"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"monthly totals tests failing tests/test_totals.py",
		"Fix the failures in `tests/test_totals.py`.",
		"something is wrong in report/timestamps.py",
	} {
		brief, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{Query: query})
		if err != nil || brief.Status != "candidates" || len(brief.Candidates) != 1 || brief.Candidates[0].CaseID != receipt.CaseID || brief.NextAction != nil {
			t.Fatalf("%q must offer the case by title only: %s err=%v", query, mustJSON(t, brief), err)
		}
	}
	for _, query := range []string{"add currency formatting to report/formatting.py", "update the tests", "report"} {
		brief, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{Query: query})
		if err != nil || brief.Status != "none" {
			t.Fatalf("%q names no file of this case and must get nothing: %s err=%v", query, mustJSON(t, brief), err)
		}
	}
}

func TestResumeQueryMatchingNothingListsOtherOpenWorkByTitleOnlyAndStillReportsNone(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	secretNextStep := canary("otheropennext")
	receipt, err := fixture.Client.LeaveHandover(ctx, pgengram.HandoverInput{Title: "Naive feed timestamps must be Europe/Berlin, not UTC",
		Subject:  &pgengram.SubjectRef{Kind: "test", Key: "tests/test_totals.py::MonthlyTotalsTest.test_january"},
		Observed: "offset-less timestamps are parsed as UTC " + secretNextStep, NextStep: "read them as Europe/Berlin " + secretNextStep})
	if err != nil {
		t.Fatal(err)
	}
	brief, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{Query: "monthly totals timestamp problem"})
	if err != nil || brief.Status != "none" || brief.Case != nil || brief.NextAction != nil || len(brief.Candidates) != 0 {
		t.Fatalf("a query that matches nothing must still report none with no content: %s err=%v", mustJSON(t, brief), err)
	}
	if len(brief.OtherOpenWork) != 1 || brief.OtherOpenWork[0].CaseID != receipt.CaseID || brief.OtherOpenWork[0].Title == "" {
		t.Fatalf("other open work must be listed by title: %s", mustJSON(t, brief))
	}
	if strings.Contains(mustJSON(t, brief), secretNextStep) {
		t.Fatal("the list must be titles only")
	}
	// At most five, newest first; closed work is not listed here.
	for i := 0; i < 6; i++ {
		if _, err := fixture.Client.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: fmt.Sprintf("unrelated chore %d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	brief, err = fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{Query: "zebra crossing"})
	if err != nil || brief.Status != "none" || len(brief.OtherOpenWork) != 5 || brief.OtherOpenWork[0].Title != "unrelated chore 5" {
		t.Fatalf("want the five most recent open titles: %s err=%v", mustJSON(t, brief), err)
	}
	// An empty project has nothing to list.
	empty := newSingleProject(t)
	if brief, err := empty.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{Query: "anything at all"}); err != nil || brief.Status != "none" || len(brief.OtherOpenWork) != 0 {
		t.Fatalf("empty project: %s err=%v", mustJSON(t, brief), err)
	}
}

func TestSearchFindsAnOldFullMatchBehindThousandsOfNewerPartialMatchesAndSaysWhenItCutTheList(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	target, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
		Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"}, Predicate: "target", Kind: "decision",
		Summary: "quokka advisory lock timeout is raised to thirty seconds"})
	if err != nil {
		t.Fatal(err)
	}
	// More newer records than the candidate cap, each sharing one word with the query.
	const fillerCount = 2050
	failures := make(chan error, 4)
	var group sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		group.Add(1)
		go func(worker int) {
			defer group.Done()
			for index := worker; index < fillerCount; index += 4 {
				if _, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
					Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"}, Predicate: fmt.Sprintf("filler_%d", index), Kind: "fact",
					Summary: fmt.Sprintf("quokka wombat note number %d", index)}); err != nil {
					failures <- err
					return
				}
			}
		}(worker)
	}
	group.Wait()
	select {
	case err := <-failures:
		t.Fatal(err)
	default:
	}
	found, err := fixture.Client.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: "quokka advisory lock timeout"})
	if err != nil || len(found.Results) == 0 || found.Results[0].Claim == nil || found.Results[0].Claim.ClaimID != target.ClaimID {
		t.Fatalf("the full match must come first however many newer partial matches exist: %d results, err=%v", len(found.Results), err)
	}
	if found.Degraded {
		t.Fatal("records sharing one word of four are not matches and must not count towards the cap")
	}
	// A kind filter is applied before the cap, not after it.
	byKind, err := fixture.Client.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: "quokka", Kind: "decision"})
	if err != nil || len(byKind.Results) != 1 || byKind.Results[0].Claim.ClaimID != target.ClaimID || byKind.Degraded {
		t.Fatalf("one decision matches; newer facts must not crowd it out: %d results, degraded=%v, err=%v", len(byKind.Results), byKind.Degraded, err)
	}
	// More real matches than the cap: results still come back, marked as cut.
	many, err := fixture.Client.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: "quokka wombat"})
	if err != nil || len(many.Results) == 0 || !many.Degraded {
		t.Fatalf("a query with more matches than the cap must say so: %d results, degraded=%v, err=%v", len(many.Results), many.Degraded, err)
	}
}
