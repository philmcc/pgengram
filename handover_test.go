package pgengram_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/philmcc/pgengram"
)

func TestLeaveHandoverInOneCallOpensCaseWithNextStepAndRuledOutExplanation(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	subject := &pgengram.SubjectRef{Kind: "test", Key: "tests/test_totals.py::last_day"}
	receipt, err := fixture.Client.LeaveHandover(ctx, pgengram.HandoverInput{
		Title: "monthly totals test fails", Subject: subject,
		Observed:   "test returns 1000 instead of 1250; end bound is the last day at midnight",
		NextStep:   "make range_end_utc the first instant of the next month",
		RuledOut:   []pgengram.RuledOutInput{{Explanation: "timezone parsing causes the failure", Reason: "23:30+01:00 parses to 22:30 UTC on the 31st"}},
		Provenance: &pgengram.Provenance{Paths: []string{"report/totals.py"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.CaseID == "" || receipt.Revision != 2 || len(receipt.RuledOutClaimIDs) != 1 || receipt.Replayed {
		t.Fatalf("receipt: %s", mustJSON(t, receipt))
	}
	brief, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{Subject: subject})
	if err != nil || brief.Status != "resumed" || brief.Case.CaseID != receipt.CaseID {
		t.Fatalf("resume: %s err=%v", mustJSON(t, brief), err)
	}
	if brief.NextAction == nil || brief.NextAction.Text != "make range_end_utc the first instant of the next month" ||
		strings.Join(brief.NextAction.SourcePaths, ",") != "report/totals.py" {
		t.Fatalf("next action: %s", mustJSON(t, brief.NextAction))
	}
	if len(brief.RejectedApproaches) != 1 || brief.RejectedApproaches[0].Status != "ruled_out" ||
		brief.RejectedApproaches[0].Summary != "timezone parsing causes the failure" || !strings.Contains(brief.RejectedApproaches[0].Reason, "22:30 UTC") {
		t.Fatalf("rejected approaches: %s", mustJSON(t, brief.RejectedApproaches))
	}
}

func TestLeaveHandoverRetriedWithSameRequestIDWritesNothingTwice(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	input := pgengram.HandoverInput{RequestID: newRequestID(), Title: "flaky export", Observed: "export times out at 30s", NextStep: "raise the client timeout and rerun",
		RuledOut: []pgengram.RuledOutInput{{Explanation: "network is slow", Reason: "same result on loopback"}}}
	first, err := fixture.Client.LeaveHandover(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	second, err := fixture.Client.LeaveHandover(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if second.CaseID != first.CaseID || second.Revision != first.Revision || !second.Replayed ||
		strings.Join(second.RuledOutClaimIDs, ",") != strings.Join(first.RuledOutClaimIDs, ",") {
		t.Fatalf("retry must replay: first %s second %s", mustJSON(t, first), mustJSON(t, second))
	}
	detail, err := fixture.Client.GetCase(ctx, pgengram.GetCaseInput{CaseID: first.CaseID})
	if err != nil || len(detail.Events) != 2 || len(detail.Claims) != 1 {
		t.Fatalf("want exactly two events and one claim after a retry: %s err=%v", mustJSON(t, detail), err)
	}
}

func TestLeaveHandoverOnExistingCaseReplacesNextStepWithoutCallerSupplyingRevision(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	opened, err := fixture.Client.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "flaky export", NextStep: "old step",
		Subject: &pgengram.SubjectRef{Kind: "module", Key: "export"}})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := fixture.Client.LeaveHandover(ctx, pgengram.HandoverInput{CaseID: opened.CaseID, Observed: "timeout raised, still fails at 60s", NextStep: "profile the query",
		RuledOut: []pgengram.RuledOutInput{{Explanation: "client timeout too low", Reason: "fails at 60s as well"}}})
	if err != nil || receipt.CaseID != opened.CaseID || receipt.Revision != 3 {
		t.Fatalf("receipt: %s err=%v", mustJSON(t, receipt), err)
	}
	brief, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{CaseID: opened.CaseID})
	if err != nil || brief.NextAction.Text != "profile the query" || len(brief.RejectedApproaches) != 1 {
		t.Fatalf("resume: %s err=%v", mustJSON(t, brief), err)
	}
	if _, err := fixture.Client.LeaveHandover(ctx, pgengram.HandoverInput{CaseID: newRequestID(), Observed: "x", NextStep: "y"}); !errors.Is(err, pgengram.ErrUnavailable) {
		t.Fatalf("unknown case must be unavailable, got %v", err)
	}
}

func TestLeaveHandoverRefusesIncompleteInputBeforeWritingAnything(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	for name, input := range map[string]pgengram.HandoverInput{
		"no title or case":    {Observed: "o", NextStep: "n"},
		"no next step":        {Title: "t", Observed: "o"},
		"no observation":      {Title: "t", NextStep: "n"},
		"ruled out no reason": {Title: "t", Observed: "o", NextStep: "n", RuledOut: []pgengram.RuledOutInput{{Explanation: "e"}}},
		"too many ruled out":  {Title: "t", Observed: "o", NextStep: "n", RuledOut: make([]pgengram.RuledOutInput, 6)},
	} {
		if _, err := fixture.Client.LeaveHandover(ctx, input); !errors.Is(err, pgengram.ErrValidation) {
			t.Fatalf("%s: want validation error, got %v", name, err)
		}
	}
	if brief, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{}); err != nil || brief.Status != "none" {
		t.Fatalf("a refused handover must write nothing: %s err=%v", mustJSON(t, brief), err)
	}
}

func TestLeaveHandoverOnExistingCaseRetriedWithSameRequestIDReplaysAndWritesNothingTwice(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	opened := mustOpenCase(t, ctx, fixture.Client, "existing work")
	input := pgengram.HandoverInput{RequestID: newRequestID(), CaseID: opened.CaseID, Observed: "second look: still failing", NextStep: "bisect the last ten commits",
		RuledOut: []pgengram.RuledOutInput{{Explanation: "cache is stale", Reason: "fails with the cache disabled"}}}
	first, err := fixture.Client.LeaveHandover(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	// Another session writes to the case between the attempt and the retry.
	if _, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: newRequestID(), ExpectedRevision: first.Revision,
		Event: pgengram.CheckpointEvent{Kind: "observation", Summary: "someone else looked"}}); err != nil {
		t.Fatal(err)
	}
	second, err := fixture.Client.LeaveHandover(ctx, input)
	if err != nil {
		t.Fatalf("a retry with the same request id must replay, got %v", err)
	}
	if !second.Replayed || strings.Join(second.RuledOutClaimIDs, ",") != strings.Join(first.RuledOutClaimIDs, ",") || second.RequestID != input.RequestID {
		t.Fatalf("retry: first %s second %s", mustJSON(t, first), mustJSON(t, second))
	}
	detail, err := fixture.Client.GetCase(ctx, pgengram.GetCaseInput{CaseID: opened.CaseID})
	if err != nil || len(detail.Claims) != 1 {
		t.Fatalf("the retry must not add a claim: %s err=%v", mustJSON(t, detail), err)
	}
	observations := 0
	for _, event := range detail.Events {
		if event.Summary == "second look: still failing" {
			observations++
		}
	}
	if observations != 1 {
		t.Fatalf("the observation must be stored once, found %d", observations)
	}
}

func TestLeaveHandoverGivesEachRuledOutExplanationItsOwnEvidence(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	receipt, err := fixture.Client.LeaveHandover(ctx, pgengram.HandoverInput{Title: "two dead ends", Observed: "o", NextStep: "n",
		RuledOut: []pgengram.RuledOutInput{{Explanation: "first idea", Reason: "reason for the first"}, {Explanation: "second idea", Reason: "reason for the second"}}})
	if err != nil {
		t.Fatal(err)
	}
	detail, err := fixture.Client.GetCase(ctx, pgengram.GetCaseInput{CaseID: receipt.CaseID})
	if err != nil || len(detail.Claims) != 2 {
		t.Fatalf("case: %v", err)
	}
	for _, claim := range detail.Claims {
		want := map[string]string{"first idea": "reason for the first", "second idea": "reason for the second"}[claim.Summary]
		if len(claim.Evidence) != 1 || claim.Evidence[0].Summary != want {
			t.Fatalf("claim %q must carry its own evidence %q: %s", claim.Summary, want, mustJSON(t, claim.Evidence))
		}
	}
}

func TestLeaveHandoverRefusesOverlongOrMalformedInputBeforeWritingAnything(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	subject := &pgengram.SubjectRef{Kind: "test", Key: "TestNothingWritten"}
	base := func() pgengram.HandoverInput {
		return pgengram.HandoverInput{Title: "t", Subject: subject, Observed: "o", NextStep: "n",
			RuledOut: []pgengram.RuledOutInput{{Explanation: "e", Reason: "r"}}}
	}
	cases := map[string]func(*pgengram.HandoverInput){
		"reason over 1000":      func(i *pgengram.HandoverInput) { i.RuledOut[0].Reason = strings.Repeat("r", 1001) },
		"explanation over 1900": func(i *pgengram.HandoverInput) { i.RuledOut[0].Explanation = strings.Repeat("e", 1901) },
		"next step over 1000":   func(i *pgengram.HandoverInput) { i.NextStep = strings.Repeat("n", 1001) },
		"observed over 2000":    func(i *pgengram.HandoverInput) { i.Observed = strings.Repeat("o", 2001) },
		"title over 300":        func(i *pgengram.HandoverInput) { i.Title = strings.Repeat("t", 301) },
		"request id not a uuid": func(i *pgengram.HandoverInput) { i.RequestID = "not-a-uuid" },
	}
	for name, mutate := range cases {
		input := base()
		mutate(&input)
		if _, err := fixture.Client.LeaveHandover(ctx, input); !errors.Is(err, pgengram.ErrValidation) {
			t.Fatalf("%s: want a validation error, got %v", name, err)
		}
	}
	if brief, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{Subject: subject}); err != nil || brief.Status != "none" || len(brief.OtherOpenWork) != 0 {
		t.Fatalf("a refused handover must write nothing: %s err=%v", mustJSON(t, brief), err)
	}
	// Multi-byte text at the limits is accepted: limits count characters.
	input := base()
	input.RuledOut[0].Reason = strings.Repeat("界", 1000)
	input.RuledOut[0].Explanation = strings.Repeat("界", 1900)
	if receipt, err := fixture.Client.LeaveHandover(ctx, input); err != nil || len(receipt.RuledOutClaimIDs) != 1 || receipt.RequestID == "" {
		t.Fatalf("input at the limits must be accepted and the receipt must name its request id: %v", err)
	}
}
