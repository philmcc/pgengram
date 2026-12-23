package pgengram_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/philmcc/pgengram"
)

func TestReviseClaimToRuledOutWithoutContradictingEvidenceIsRefused(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	claim, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(), Kind: "hypothesis",
		Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"}, Predicate: "explains_problem", Summary: "the cache is stale"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = fixture.Client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: claim.ClaimID, RequestID: newRequestID(), ExpectedRevision: 1,
		Status: "ruled_out", Reason: "cache was cleared and it still fails"})
	if !errors.Is(err, pgengram.ErrValidation) || !strings.Contains(err.Error(), "contradicting_evidence") {
		t.Fatalf("ruled_out without contradicting evidence must be refused naming the field, got %v", err)
	}
	if _, err := fixture.Client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: claim.ClaimID, RequestID: newRequestID(), ExpectedRevision: 1,
		Status: "ruled_out", Reason: "cache was cleared and it still fails",
		ContradictingEvidence: []pgengram.EvidenceInput{{SourceType: "observation", ExternalRef: "manual-run-1", Summary: "fails with an empty cache"}}}); err != nil {
		t.Fatalf("ruled_out with contradicting evidence must be accepted: %v", err)
	}
}

func TestBriefNeverExceedsTheRequestedByteBudgetEvenWhenSmall(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	opened := mustOpenCase(t, ctx, fixture.Client, "Large history")
	longText := strings.Repeat("detail ", 120)
	revision := 1
	for i := 0; i < 6; i++ {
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
	for _, budget := range []int{512, 700, 1024, 2000} {
		var raw []byte
		encoded, _ := json.Marshal(map[string]any{"case_id": opened.CaseID, "max_bytes": budget})
		if err := fixture.Login.Pool.QueryRow(ctx, `SELECT engram.resume_work($1::uuid, $2::uuid, $3::jsonb)::text`,
			fixture.Deployment.DeploymentID, fixture.Scope.ProjectID, string(encoded)).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		brief := pgengram.Brief{}
		if err := json.Unmarshal(raw, &brief); err != nil {
			t.Fatal(err)
		}
		if len(raw) > budget {
			t.Fatalf("budget %d: got %d bytes", budget, len(raw))
		}
		if brief.Case == nil || brief.Case.CaseID != opened.CaseID || !brief.Truncated || brief.ExpandWith == "" {
			t.Fatalf("budget %d: a cut brief must keep the case head and a pointer: %s", budget, raw)
		}
	}
}

func TestProjectTimelinePagingReturnsEveryEntryOnceWhenTimestampsTie(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	// One handover with ruled-out items writes an event and a claim revision in
	// the same transaction, so they share a recorded time.
	if _, err := fixture.Client.LeaveHandover(ctx, pgengram.HandoverInput{Title: "ties", Observed: "o", NextStep: "n",
		RuledOut: []pgengram.RuledOutInput{{Explanation: "first", Reason: "r1"}, {Explanation: "second", Reason: "r2"}, {Explanation: "third", Reason: "r3"}}}); err != nil {
		t.Fatal(err)
	}
	whole, err := fixture.Client.GetTimeline(ctx, pgengram.TimelineInput{Limit: 50})
	if err != nil || len(whole.Entries) < 8 {
		t.Fatalf("whole timeline: %d entries err=%v", len(whole.Entries), err)
	}
	identity := func(entry pgengram.TimelineEntry) string {
		if entry.Event != nil {
			return "event:" + entry.Event.EventID
		}
		return fmt.Sprintf("revision:%s:%d", entry.Claim.ClaimID, entry.Claim.Revision)
	}
	for _, pageSize := range []int{1, 2, 3} {
		seen := map[string]int{}
		input := pgengram.TimelineInput{Limit: pageSize}
		for page := 0; page < 40; page++ {
			result, err := fixture.Client.GetTimeline(ctx, input)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range result.Entries {
				seen[identity(entry)]++
			}
			if result.NextBefore == nil {
				break
			}
			input.Before, input.BeforeKey = result.NextBefore, result.NextBeforeKey
		}
		for _, entry := range whole.Entries {
			if seen[identity(entry)] != 1 {
				t.Fatalf("page size %d: entry %s seen %d times (want once); %d of %d entries seen", pageSize, identity(entry), seen[identity(entry)], len(seen), len(whole.Entries))
			}
		}
	}
}

func TestSourceRevertedDoesNotFlagClaimsWhoseSourceRevisionIsFreeText(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	opened := mustOpenCase(t, ctx, fixture.Client, "revert handling")
	record := func(sourceRevision string) string {
		claim, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(), Kind: "fact", Status: "verified",
			Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"}, Predicate: "p-" + newRequestID()[:8], Summary: "verified at " + sourceRevision,
			Verification: &pgengram.Verification{Method: "human_review", SourceRevision: sourceRevision},
			Evidence:     []pgengram.EvidenceInput{{SourceType: "human_review", ExternalRef: "review-" + newRequestID()[:8], Summary: "reviewed"}}})
		if err != nil {
			t.Fatalf("record claim verified at %q: %v", sourceRevision, err)
		}
		return claim.ClaimID
	}
	wildcardClaim, shortClaim, tagClaim := record("%"), record("a"), record("abc")
	matchingClaim := record("abcdef1234")
	if _, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: newRequestID(), ExpectedRevision: opened.Revision,
		Event: pgengram.CheckpointEvent{Kind: "source_reverted", Summary: "reverted the change", RevertedCommit: "abcdef1"}}); err != nil {
		t.Fatal(err)
	}
	flagged := func(claimID string) bool {
		history, err := fixture.Client.GetTimeline(ctx, pgengram.TimelineInput{ClaimID: claimID})
		if err != nil || history.BelievedAt == nil {
			t.Fatalf("claim history: %v", err)
		}
		return history.BelievedAt.NeedsReview != nil
	}
	if !flagged(matchingClaim) {
		t.Fatal("a claim verified at the reverted commit must be flagged")
	}
	for name, claimID := range map[string]string{"wildcard": wildcardClaim, "one character": shortClaim, "short free text": tagClaim} {
		if flagged(claimID) {
			t.Fatalf("a claim whose source revision is %s free text must not be flagged by an unrelated revert", name)
		}
	}
}

func TestResumedBriefClaimsDoNotRenderEmptySubjectPredicateOrRevisionZero(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	receipt, err := fixture.Client.LeaveHandover(ctx, pgengram.HandoverInput{Title: "t", Observed: "o", NextStep: "n",
		RuledOut: []pgengram.RuledOutInput{{Explanation: "timezone parsing", Reason: "parses correctly"}}})
	if err != nil {
		t.Fatal(err)
	}
	brief, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{CaseID: receipt.CaseID})
	if err != nil || len(brief.RejectedApproaches) != 1 {
		t.Fatalf("resume: %s err=%v", mustJSON(t, brief), err)
	}
	rendered := mustJSON(t, brief.RejectedApproaches[0])
	for _, emptyField := range []string{`"predicate":""`, `"current_revision":0`, `"kind":""`, `"key":""`} {
		if strings.Contains(strings.ReplaceAll(rendered, " ", ""), emptyField) {
			t.Fatalf("a compact brief claim must omit fields it does not carry, found %s in %s", emptyField, rendered)
		}
	}
	// The full record still carries them.
	history, err := fixture.Client.GetTimeline(ctx, pgengram.TimelineInput{ClaimID: receipt.RuledOutClaimIDs[0]})
	if err != nil || history.BelievedAt == nil || history.BelievedAt.Predicate == "" || history.BelievedAt.Subject.Key == "" || history.BelievedAt.CurrentRevision == 0 {
		t.Fatalf("full claim must keep subject, predicate and current revision: %s err=%v", mustJSON(t, history), err)
	}
}

func TestSmallestBriefStaysWithinByteBudgetForMultiByteTitle(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	opened := mustOpenCase(t, ctx, fixture.Client, strings.Repeat("界", 300))
	if _, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: newRequestID(), ExpectedRevision: opened.Revision,
		Event: pgengram.CheckpointEvent{Kind: "attempt", Summary: strings.Repeat("界", 600), NextStep: strings.Repeat("界", 600)}}); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	encoded, _ := json.Marshal(map[string]any{"case_id": opened.CaseID, "max_bytes": 512})
	if err := fixture.Login.Pool.QueryRow(ctx, `SELECT engram.resume_work($1::uuid, $2::uuid, $3::jsonb)::text`,
		fixture.Deployment.DeploymentID, fixture.Scope.ProjectID, string(encoded)).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	brief := pgengram.Brief{}
	if err := json.Unmarshal(raw, &brief); err != nil || len(raw) > 512 || brief.Case == nil || brief.Case.CaseID != opened.CaseID {
		t.Fatalf("want the case within 512 bytes, got %d bytes err=%v", len(raw), err)
	}
}

func TestProjectTimelineRefusesBeforeKeyWithoutBefore(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	mustOpenCase(t, ctx, fixture.Client, "anything")
	if _, err := fixture.Client.GetTimeline(ctx, pgengram.TimelineInput{BeforeKey: "abc"}); !errors.Is(err, pgengram.ErrValidation) {
		t.Fatalf("a tie cursor without its timestamp must be refused, got %v", err)
	}
}
