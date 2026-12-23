package pgengram_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/philmcc/pgengram"
)

// Golden test of the basic interaction: open a case, then checkpoint a ruled-out hypothesis with
// evidence e1 and a next step.
func TestExampleInteractionOpenCaseThenCheckpointRuledOutHypothesis(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)

	opened, err := fixture.Client.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "Briefing lost evidence",
		Subject: &pgengram.SubjectRef{Kind: "repo", Key: "repo/fixture"}})
	if err != nil {
		t.Fatalf("open_case: %v", err)
	}
	if opened.Revision != 1 || opened.Replayed {
		t.Fatalf("open_case: want revision 1 not replayed, got %+v", opened)
	}
	hypothesis, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
		Subject: pgengram.SubjectRef{Kind: "repo", Key: "repo/fixture"}, Predicate: "failure_cause", Kind: "hypothesis",
		Summary: "The briefing loses evidence because the input dataset is incomplete", CaseID: opened.CaseID})
	if err != nil {
		t.Fatalf("record hypothesis: %v", err)
	}
	checkpointed, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: newRequestID(),
		ExpectedRevision: 1,
		Event: pgengram.CheckpointEvent{Kind: "hypothesis_ruled_out", ClaimID: hypothesis.ClaimID,
			Summary: "Fails with complete input", Reason: "The failure reproduced with a complete input dataset.",
			Evidence: []pgengram.EvidenceInput{{SourceType: "test_run", ExternalRef: "go test ./report -run TestBuildCompleteInput",
				Summary: "fails with the complete dataset"}},
			NextStep: "Run boundary-size fixture"}})
	if err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	if checkpointed.CaseID != opened.CaseID || checkpointed.Revision != 2 || checkpointed.Replayed {
		t.Fatalf("checkpoint: want revision 2 not replayed, got %+v", checkpointed)
	}

	detail, err := fixture.Client.GetCase(ctx, pgengram.GetCaseInput{CaseID: opened.CaseID})
	if err != nil {
		t.Fatalf("get_case: %v", err)
	}
	if detail.Case.Revision != 2 || detail.Case.NextStep != "Run boundary-size fixture" || len(detail.Events) != 2 {
		t.Fatalf("unexpected case detail: %+v", detail.Case)
	}
	if len(detail.Claims) != 1 || detail.Claims[0].Status != "ruled_out" || detail.Claims[0].Revision != 2 {
		t.Fatalf("hypothesis should be ruled_out at revision 2: %+v", detail.Claims)
	}
	if len(detail.Claims[0].Evidence) != 1 || detail.Claims[0].Evidence[0].Relation != "contradicts" {
		t.Fatalf("ruled-out hypothesis must retain its counter-evidence: %+v", detail.Claims[0].Evidence)
	}
}

func TestConcurrentOpenCaseWithSameRequestIDCreatesExactlyOneCase(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	input := pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "Concurrent create"}

	const writerCount = 8
	receipts := make([]*pgengram.CaseReceipt, writerCount)
	errs := make([]error, writerCount)
	var waitGroup sync.WaitGroup
	for i := 0; i < writerCount; i++ {
		waitGroup.Add(1)
		go func(i int) {
			defer waitGroup.Done()
			receipts[i], errs[i] = fixture.Client.OpenCase(ctx, input)
		}(i)
	}
	waitGroup.Wait()

	originalCount := 0
	for i := 0; i < writerCount; i++ {
		if errs[i] != nil {
			t.Fatalf("writer %d: %v", i, errs[i])
		}
		if receipts[i].CaseID != receipts[0].CaseID || receipts[i].EventID != receipts[0].EventID {
			t.Fatalf("writer %d got a different case: %+v vs %+v", i, receipts[i], receipts[0])
		}
		if !receipts[i].Replayed {
			originalCount++
		}
	}
	if originalCount != 1 {
		t.Fatalf("want exactly one original create, got %d", originalCount)
	}
	var caseCount int
	if err := fixture.Deployment.AdminPool.QueryRow(ctx, `SELECT count(*) FROM engram.work_case`).Scan(&caseCount); err != nil {
		t.Fatal(err)
	}
	if caseCount != 1 {
		t.Fatalf("want one case row, got %d", caseCount)
	}
}

// Several writers append against the same revision with
// different request ids. One commit, the rest explicit conflicts.
func TestConcurrentCheckpointsAgainstSameRevisionYieldOneCommitAndExplicitConflicts(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	opened := mustOpenCase(t, ctx, fixture.Client, "Racing writers")

	const writerCount = 6
	errs := make([]error, writerCount)
	receipts := make([]*pgengram.CaseReceipt, writerCount)
	var waitGroup sync.WaitGroup
	for i := 0; i < writerCount; i++ {
		waitGroup.Add(1)
		go func(i int) {
			defer waitGroup.Done()
			receipts[i], errs[i] = fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID,
				RequestID: newRequestID(), ExpectedRevision: 1,
				Event: pgengram.CheckpointEvent{Kind: "note", Summary: "writer note"}})
		}(i)
	}
	waitGroup.Wait()

	successCount, conflictCount := 0, 0
	for i := 0; i < writerCount; i++ {
		var conflict *pgengram.ConflictError
		switch {
		case errs[i] == nil:
			successCount++
			if receipts[i].Revision != 2 {
				t.Fatalf("winner should produce revision 2, got %d", receipts[i].Revision)
			}
		case errors.As(errs[i], &conflict):
			conflictCount++
			if conflict.CurrentRevision != 2 || !errors.Is(errs[i], pgengram.ErrConflict) {
				t.Fatalf("conflict should report current revision 2, got %+v", conflict)
			}
		default:
			t.Fatalf("writer %d: unexpected error %v", i, errs[i])
		}
	}
	if successCount != 1 || conflictCount != writerCount-1 {
		t.Fatalf("want 1 success and %d conflicts, got %d and %d", writerCount-1, successCount, conflictCount)
	}
	detail, err := fixture.Client.GetCase(ctx, pgengram.GetCaseInput{CaseID: opened.CaseID})
	if err != nil {
		t.Fatal(err)
	}
	if detail.Case.Revision != 2 || len(detail.Events) != 2 {
		t.Fatalf("no write may be silently lost or duplicated: revision=%d events=%d", detail.Case.Revision, len(detail.Events))
	}
}

func TestCheckpointReplayAfterDroppedReplyReturnsOriginalEventAndChangedPayloadFails(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	opened := mustOpenCase(t, ctx, fixture.Client, "Dropped reply")
	input := pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: newRequestID(), ExpectedRevision: 1,
		Event: pgengram.CheckpointEvent{Kind: "observation", Summary: "Fails at 65,537 bytes"}}

	first, err := fixture.Client.Checkpoint(ctx, input)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	// The reply was lost; the client retries the identical request. The case
	// is now at revision 2, yet the stale expected_revision must not conflict.
	retried, err := fixture.Client.Checkpoint(ctx, input)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if !retried.Replayed || retried.EventID != first.EventID || retried.Revision != first.Revision {
		t.Fatalf("retry must return the original result: first=%+v retried=%+v", first, retried)
	}
	changed := input
	changed.Event.Summary = "A different observation"
	if _, err := fixture.Client.Checkpoint(ctx, changed); !errors.Is(err, pgengram.ErrRequestIDReused) {
		t.Fatalf("same request id with changed payload must fail, got %v", err)
	}
	detail, _ := fixture.Client.GetCase(ctx, pgengram.GetCaseInput{CaseID: opened.CaseID})
	if detail.Case.Revision != 2 || len(detail.Events) != 2 {
		t.Fatalf("replay must not append: revision=%d events=%d", detail.Case.Revision, len(detail.Events))
	}
}

func TestFailedCheckpointRollsBackEventProjectionEvidenceAndReceipt(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	opened := mustOpenCase(t, ctx, fixture.Client, "Rollback")
	requestID := newRequestID()
	rolledBackMarker := canary("rolledback")

	// Second evidence item references an id that does not exist, so the
	// statement fails after the first inline evidence row was inserted.
	_, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: requestID, ExpectedRevision: 1,
		Event: pgengram.CheckpointEvent{Kind: "observation", Summary: "will roll back",
			Evidence: []pgengram.EvidenceInput{{SourceType: "file", ExternalRef: rolledBackMarker}, {EvidenceID: newRequestID()}}}})
	if !errors.Is(err, pgengram.ErrUnavailable) {
		t.Fatalf("want unavailable for unknown evidence, got %v", err)
	}
	var eventCount, evidenceCount, receiptCount, revision int
	row := fixture.Deployment.AdminPool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM engram.case_event),
		       (SELECT count(*) FROM engram.evidence WHERE external_ref = $1),
		       (SELECT count(*) FROM engram.receipt WHERE request_id = $2::uuid),
		       (SELECT revision FROM engram.work_case)`, rolledBackMarker, requestID)
	if err := row.Scan(&eventCount, &evidenceCount, &receiptCount, &revision); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 || evidenceCount != 0 || receiptCount != 0 || revision != 1 {
		t.Fatalf("rollback incomplete: events=%d evidence=%d receipts=%d revision=%d", eventCount, evidenceCount, receiptCount, revision)
	}
	// The reservation was rolled back, so the same request id is usable.
	if _, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: requestID, ExpectedRevision: 1,
		Event: pgengram.CheckpointEvent{Kind: "observation", Summary: "now valid"}}); err != nil {
		t.Fatalf("request id should be reusable after rollback: %v", err)
	}
}

func TestStaleClaimRevisionReturnsConflictWithCurrentRevision(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	claim, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
		Subject: pgengram.SubjectRef{Kind: "symbol", Key: "report.Build"}, Predicate: "limit", Kind: "fact", Summary: "Limit is 64 KiB"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: claim.ClaimID, RequestID: newRequestID(),
		ExpectedRevision: 1, Reason: "more precise", Summary: "Limit is 65,536 bytes"}); err != nil {
		t.Fatal(err)
	}
	_, err = fixture.Client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: claim.ClaimID, RequestID: newRequestID(),
		ExpectedRevision: 1, Reason: "stale writer", Summary: "Limit is 1 MiB"})
	var conflict *pgengram.ConflictError
	if !errors.As(err, &conflict) || conflict.CurrentRevision != 2 {
		t.Fatalf("want conflict with current revision 2, got %v", err)
	}
}

func TestVerificationRequiresPermittedVerifierAndNewIndependentEvidence(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	unprivilegedLogin := fixture.Deployment.MustLogin(t, fixture.Scope, fixture.DeviceID, "codex", "read", "write")
	unprivilegedClient := clientFor(t, fixture.Deployment, unprivilegedLogin)
	testRun := pgengram.EvidenceInput{SourceType: "test_run", ExternalRef: "go test ./report -run TestBoundary", Digest: "run-1",
		SourceCommit: "aaaaaaa1"}
	verification := &pgengram.Verification{Method: "test_passed_at_revision", SourceRevision: "aaaaaaa1"}

	claim, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
		Subject: pgengram.SubjectRef{Kind: "test", Key: "report.TestBoundary"}, Predicate: "fix_effective", Kind: "hypothesis",
		Summary: "Raising the cap fixes the boundary failure"})
	if err != nil {
		t.Fatal(err)
	}

	// A login without the verify capability cannot verify, even with evidence.
	_, err = unprivilegedClient.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: claim.ClaimID, RequestID: newRequestID(),
		ExpectedRevision: 1, Reason: "test passed", Status: "verified", Evidence: []pgengram.EvidenceInput{testRun}, Verification: verification})
	if !errors.Is(err, pgengram.ErrForbidden) {
		t.Fatalf("unauthorised verification must be forbidden, got %v", err)
	}
	// A permitted verifier cannot verify by assertion alone.
	_, err = fixture.Client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: claim.ClaimID, RequestID: newRequestID(),
		ExpectedRevision: 1, Reason: "I am confident", Status: "verified", Verification: verification})
	if !errors.Is(err, pgengram.ErrValidation) {
		t.Fatalf("verification without evidence must fail validation, got %v", err)
	}
	// Non-test evidence (an observation) is not verifying evidence.
	_, err = fixture.Client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: claim.ClaimID, RequestID: newRequestID(),
		ExpectedRevision: 1, Reason: "looks right", Status: "verified", Verification: verification,
		Evidence: []pgengram.EvidenceInput{{SourceType: "observation", ExternalRef: "it looked fine"}}})
	if !errors.Is(err, pgengram.ErrValidation) {
		t.Fatalf("verification with only an observation must fail, got %v", err)
	}
	// Attach the test run as support first (status supported).
	if _, err := fixture.Client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: claim.ClaimID, RequestID: newRequestID(),
		ExpectedRevision: 1, Reason: "one passing run", Status: "supported", Evidence: []pgengram.EvidenceInput{testRun}}); err != nil {
		t.Fatalf("supported: %v", err)
	}
	// Fixture D07: repeating the same report is not independent confirmation.
	_, err = fixture.Client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: claim.ClaimID, RequestID: newRequestID(),
		ExpectedRevision: 2, Reason: "said it again", Status: "verified", Evidence: []pgengram.EvidenceInput{testRun}, Verification: verification})
	if !errors.Is(err, pgengram.ErrValidation) {
		t.Fatalf("repeating already-attached evidence must not verify, got %v", err)
	}
	// New evidence from a permitted verifier succeeds and records who and how.
	secondRun := testRun
	secondRun.Digest = "run-2"
	verified, err := fixture.Client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: claim.ClaimID, RequestID: newRequestID(),
		ExpectedRevision: 2, Reason: "independent second run passed", Status: "verified",
		Evidence: []pgengram.EvidenceInput{secondRun}, Verification: verification})
	if err != nil {
		t.Fatalf("verification with new evidence: %v", err)
	}
	var verifiedBy, method, sourceRevision string
	if err := fixture.Deployment.AdminPool.QueryRow(ctx, `
		SELECT verified_by_principal_id::text, verification_method, verified_source_revision
		  FROM engram.claim_revision WHERE claim_id = $1::uuid AND revision = $2`, claim.ClaimID, verified.Revision).
		Scan(&verifiedBy, &method, &sourceRevision); err != nil {
		t.Fatal(err)
	}
	if verifiedBy != fixture.Login.PrincipalID || method != "test_passed_at_revision" || sourceRevision != "aaaaaaa1" {
		t.Fatalf("verification record wrong: by=%s method=%s source=%s", verifiedBy, method, sourceRevision)
	}
}

func TestEvidenceFromAnotherProjectIsIndistinguishableFromMissingEvidence(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	otherScope := fixture.Deployment.MustProject(t, fixture.Scope.WorkspaceID, "other", "Other")
	otherLogin := fixture.Deployment.MustLogin(t, otherScope, fixture.DeviceID, "claude-code")
	otherClient := clientFor(t, fixture.Deployment, otherLogin)

	if _, err := otherClient.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
		Subject: pgengram.SubjectRef{Kind: "repo", Key: "other"}, Predicate: "p", Kind: "fact", Summary: "other fact", Status: "supported",
		Evidence: []pgengram.EvidenceInput{{SourceType: "file", ExternalRef: "other-project-file"}}}); err != nil {
		t.Fatal(err)
	}
	var foreignEvidenceID string
	if err := fixture.Deployment.AdminPool.QueryRow(ctx, `SELECT evidence_id::text FROM engram.evidence WHERE external_ref = 'other-project-file'`).Scan(&foreignEvidenceID); err != nil {
		t.Fatal(err)
	}
	opened := mustOpenCase(t, ctx, fixture.Client, "Evidence scope")
	_, foreignErr := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: newRequestID(), ExpectedRevision: 1,
		Event: pgengram.CheckpointEvent{Kind: "note", Summary: "n", Evidence: []pgengram.EvidenceInput{{EvidenceID: foreignEvidenceID}}}})
	_, missingErr := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: newRequestID(), ExpectedRevision: 1,
		Event: pgengram.CheckpointEvent{Kind: "note", Summary: "n", Evidence: []pgengram.EvidenceInput{{EvidenceID: newRequestID()}}}})
	if !errors.Is(foreignErr, pgengram.ErrUnavailable) || !errors.Is(missingErr, pgengram.ErrUnavailable) || foreignErr.Error() != missingErr.Error() {
		t.Fatalf("foreign and missing evidence must be indistinguishable: foreign=%v missing=%v", foreignErr, missingErr)
	}
}

func TestCaseStateMachineClosedCaseOnlyReopensWithReason(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	opened := mustOpenCase(t, ctx, fixture.Client, "State machine")
	checkpoint := func(revision int, event pgengram.CheckpointEvent) (*pgengram.CaseReceipt, error) {
		return fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: newRequestID(), ExpectedRevision: revision, Event: event})
	}
	if _, err := checkpoint(1, pgengram.CheckpointEvent{Kind: "case_closed", Summary: "done"}); !errors.Is(err, pgengram.ErrValidation) {
		t.Fatalf("closing without new_state must fail, got %v", err)
	}
	if _, err := checkpoint(1, pgengram.CheckpointEvent{Kind: "note", Summary: "sneaky", NewState: "resolved"}); !errors.Is(err, pgengram.ErrValidation) {
		t.Fatalf("new_state on a note must fail, got %v", err)
	}
	if _, err := checkpoint(1, pgengram.CheckpointEvent{Kind: "case_closed", Summary: "fixed", NewState: "resolved"}); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := checkpoint(2, pgengram.CheckpointEvent{Kind: "note", Summary: "after close"}); !errors.Is(err, pgengram.ErrValidation) {
		t.Fatalf("appending to a closed case must fail, got %v", err)
	}
	if _, err := checkpoint(2, pgengram.CheckpointEvent{Kind: "case_reopened", Summary: "again"}); !errors.Is(err, pgengram.ErrValidation) {
		t.Fatalf("reopening without a reason must fail, got %v", err)
	}
	if _, err := checkpoint(2, pgengram.CheckpointEvent{Kind: "case_reopened", Reason: "The test regressed on main"}); err != nil {
		t.Fatalf("reopen with reason: %v", err)
	}
	detail, _ := fixture.Client.GetCase(ctx, pgengram.GetCaseInput{CaseID: opened.CaseID})
	if detail.Case.State != "open" || detail.Case.Revision != 3 {
		t.Fatalf("want open at revision 3, got %+v", detail.Case)
	}
}

func TestClaimTransitionsRuledOutCanBeReopenedAndWithdrawnIsTerminal(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	claim, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
		Subject: pgengram.SubjectRef{Kind: "symbol", Key: "cache.Warm"}, Predicate: "workaround", Kind: "hypothesis", Summary: "Prewarming avoids the timeout"})
	if err != nil {
		t.Fatal(err)
	}
	revise := func(revision int, status, reason string) error {
		_, err := fixture.Client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: claim.ClaimID, RequestID: newRequestID(),
			ExpectedRevision: revision, Reason: reason, Status: status,
			ContradictingEvidence: []pgengram.EvidenceInput{{SourceType: "observation", ExternalRef: "obs-" + status}}})
		return err
	}
	if err := revise(1, "ruled_out", "Timeout reproduced with a warm cache"); err != nil {
		t.Fatalf("rule out: %v", err)
	}
	if err := revise(2, "verified", "jump straight to verified"); !errors.Is(err, pgengram.ErrValidation) {
		t.Fatalf("ruled_out must not jump to verified, got %v", err)
	}
	// The prerequisite changed, so the rejected idea is reopened with a reason.
	if err := revise(2, "proposed", "Cache layer was rewritten; the earlier disproof no longer applies"); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if err := revise(3, "withdrawn", "No longer relevant"); err != nil {
		t.Fatalf("withdraw: %v", err)
	}
	if err := revise(4, "proposed", "resurrect"); !errors.Is(err, pgengram.ErrValidation) {
		t.Fatalf("withdrawn is terminal, got %v", err)
	}
	if _, err := fixture.Client.ReviseClaim(ctx, pgengram.ReviseClaimInput{ClaimID: claim.ClaimID, RequestID: newRequestID(), ExpectedRevision: 4}); !errors.Is(err, pgengram.ErrValidation) {
		t.Fatalf("a revision without a reason must fail, got %v", err)
	}
}

func TestSourceRevertedFlagsDependentConclusionsForReviewWithoutChangingStatus(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	opened := mustOpenCase(t, ctx, fixture.Client, "Revert handling")
	const fixCommit = "bbbbbbb2bbbbbbb2bbbbbbb2bbbbbbb2bbbbbbb2"
	verifiedFix, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
		Subject: pgengram.SubjectRef{Kind: "test", Key: "report.TestBoundary"}, Predicate: "passes_at", Kind: "fact",
		Summary: "Boundary test passes at the fix commit", Status: "verified", CaseID: opened.CaseID,
		Evidence:     []pgengram.EvidenceInput{{SourceType: "ci_run", ExternalRef: "ci/1234", SourceCommit: fixCommit}},
		Verification: &pgengram.Verification{Method: "ci_passed_at_revision", SourceRevision: fixCommit},
		Provenance:   &pgengram.Provenance{SourceCommit: fixCommit}})
	if err != nil {
		t.Fatal(err)
	}
	dependentDecision, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
		Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"}, Predicate: "release_decision", Kind: "decision",
		Summary: "Ship the report builder in the next release",
		Links:   []pgengram.LinkInput{{ToClaim: verifiedFix.ClaimID, Relation: "depends_on"}}})
	if err != nil {
		t.Fatal(err)
	}
	unrelated, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
		Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"}, Predicate: "style", Kind: "preference", Summary: "Prefer short PR descriptions"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: newRequestID(), ExpectedRevision: 1,
		Event: pgengram.CheckpointEvent{Kind: "source_reverted", Summary: "Commit Z reverts the fix", RevertedCommit: fixCommit[:12]}}); err != nil {
		t.Fatalf("source_reverted: %v", err)
	}
	flagged := map[string]bool{}
	statuses := map[string]string{}
	rows, err := fixture.Deployment.AdminPool.Query(ctx, `
		SELECT c.claim_id::text, c.review_flagged_at IS NOT NULL, cr.claim_status
		  FROM engram.claim c JOIN engram.claim_revision cr ON cr.claim_id = c.claim_id AND cr.revision = c.current_revision`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var claimID, status string
		var isFlagged bool
		if err := rows.Scan(&claimID, &isFlagged, &status); err != nil {
			t.Fatal(err)
		}
		flagged[claimID], statuses[claimID] = isFlagged, status
	}
	if !flagged[verifiedFix.ClaimID] || !flagged[dependentDecision.ClaimID] || flagged[unrelated.ClaimID] {
		t.Fatalf("want fix and dependent flagged, unrelated not: %v", flagged)
	}
	if statuses[verifiedFix.ClaimID] != "verified" {
		t.Fatalf("flagging must preserve the past state, got %s", statuses[verifiedFix.ClaimID])
	}
}

func TestReadOnlyLoginCanReadButCannotWrite(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	opened := mustOpenCase(t, ctx, fixture.Client, "Read only")
	readOnlyLogin := fixture.Deployment.MustLogin(t, fixture.Scope, fixture.DeviceID, "viewer", "read")
	readOnlyClient := clientFor(t, fixture.Deployment, readOnlyLogin)

	if _, err := readOnlyClient.GetCase(ctx, pgengram.GetCaseInput{CaseID: opened.CaseID}); err != nil {
		t.Fatalf("read-only login should read its project: %v", err)
	}
	identity, err := readOnlyClient.WhoAmI(ctx)
	if err != nil || !identity.ReadOnly {
		t.Fatalf("identity should report read-only: %+v err=%v", identity, err)
	}
	if _, err := readOnlyClient.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "x"}); !errors.Is(err, pgengram.ErrForbidden) {
		t.Fatalf("open_case must be forbidden, got %v", err)
	}
	if _, err := readOnlyClient.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: newRequestID(), ExpectedRevision: 1,
		Event: pgengram.CheckpointEvent{Kind: "note", Summary: "x"}}); !errors.Is(err, pgengram.ErrForbidden) {
		t.Fatalf("checkpoint must be forbidden, got %v", err)
	}
	if _, err := readOnlyClient.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(),
		Subject: pgengram.SubjectRef{Kind: "a", Key: "b"}, Predicate: "p", Kind: "fact", Summary: "s"}); !errors.Is(err, pgengram.ErrForbidden) {
		t.Fatalf("record_claim must be forbidden, got %v", err)
	}
}

func TestSQLRoutinesRejectUnknownFieldsAndOversizedInput(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	call := func(input string) error {
		var result []byte
		return fixture.Login.Pool.QueryRow(ctx, `SELECT engram.open_case($1::uuid, $2::uuid, $3::jsonb)`,
			fixture.Deployment.DeploymentID, fixture.Scope.ProjectID, input).Scan(&result)
	}
	for name, input := range map[string]string{
		"unknown field":      `{"request_id":"` + newRequestID() + `","title":"t","project_id":"` + fixture.Scope.ProjectID + `"}`,
		"injected principal": `{"request_id":"` + newRequestID() + `","title":"t","principal_id":"` + fixture.Login.PrincipalID + `"}`,
		"missing title":      `{"request_id":"` + newRequestID() + `"}`,
		"not an object":      `["x"]`,
	} {
		err := call(input)
		if err == nil || !strings.Contains(err.Error(), "PE006") {
			t.Fatalf("%s: want PE006, got %v", name, err)
		}
	}
	big := make([]byte, 40000)
	for i := range big {
		big[i] = 'a'
	}
	if err := call(`{"request_id":"` + newRequestID() + `","title":"t","summary":"` + string(big) + `"}`); err == nil || !strings.Contains(err.Error(), "PE006") {
		t.Fatalf("oversized input: want PE006, got %v", err)
	}
}

func TestCancelledContextIsReturnedAsIs(t *testing.T) {
	fixture := newSingleProject(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := fixture.Client.GetCase(ctx, pgengram.GetCaseInput{CaseID: newRequestID()})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}
