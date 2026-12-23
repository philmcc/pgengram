package pgengram_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/evalfixture"
	"github.com/philmcc/pgengram/internal/gitcheck"
	"github.com/philmcc/pgengram/internal/resume"
	"github.com/philmcc/pgengram/internal/testpg"
)

// These are deterministic acceptance cases for handing work over. They check
// the memory-delivery stages (saved, authorised, ranked, reached the brief,
// applicability verdict) with a scripted writer and reader. They are NOT a
// model trial: no agent decides anything here. Baseline conditions: fresh
// database per test, synthetic fixture repository, no native memory, no
// network, PostgreSQL major as started by scripts/testpg.sh.

const (
	largeInputTestCommand = "go test ./report -run TestBuildLargeInput"
	recordedNextStep      = "Check the response size limit in report/builder.go against the 65,537 byte fixture"
)

// handoverScenario is laptop A's captured history plus a second device B.
type handoverScenario struct {
	Repository       *evalfixture.Repository
	Deployment       *testpg.Deployment
	Scope            testpg.Scope
	WriterClient     *pgengram.Client // device A, client "claude-code"
	ReaderClient     *pgengram.Client // device B, client "codex"
	CaseID           string
	IncompleteInput  string // ruled-out hypothesis claim id
	CapHypothesis    string // proposed, unverified fix claim id
	RecordedAtCommit string
}

// newHandoverScenario records, on device A at the failing_test snapshot: a
// failing test, a ruled-out explanation with counter-evidence, a proposed but
// unverified fix and one concrete next step.
func newHandoverScenario(t *testing.T) *handoverScenario {
	t.Helper()
	ctx := testContext(t)
	repository, err := evalfixture.Build(t.TempDir())
	if err != nil {
		t.Fatalf("build fixture repository: %v", err)
	}
	cluster := testpg.Clusters(t, 1)[0]
	deployment := testpg.NewDeployment(t, cluster, "standard")
	workspaceID := deployment.MustWorkspace(t, "personal")
	scope := deployment.MustProject(t, workspaceID, "reportfixture", "Report fixture")
	laptopA := deployment.MustDevice(t, workspaceID, "laptop-a", true)
	desktopB := deployment.MustDevice(t, workspaceID, "desktop-b", true)
	writer := clientFor(t, deployment, deployment.MustLogin(t, scope, laptopA, "claude-code", "read", "write"))
	reader := clientFor(t, deployment, deployment.MustLogin(t, scope, desktopB, "codex", "read", "write", "verify"))

	recordedCommit := repository.Commits["failing_test"]
	provenance := &pgengram.Provenance{SourceCommit: recordedCommit, SourceBranch: "main",
		Paths: []string{"report/builder.go", "report/builder_large_test.go"}}
	subject := pgengram.SubjectRef{Kind: "test", Key: "report.TestBuildLargeInput"}

	opened, err := writer.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(),
		Title: "Report builder fails on a complete large input", Subject: &subject, Provenance: provenance})
	if err != nil {
		t.Fatalf("open case: %v", err)
	}
	incompleteInput, err := writer.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(), Subject: subject,
		Predicate: "failure_cause", Kind: "hypothesis", CaseID: opened.CaseID, Provenance: provenance,
		Summary: "The failure is caused by an incomplete input dataset"})
	if err != nil {
		t.Fatalf("record hypothesis: %v", err)
	}
	failedRun := pgengram.EvidenceInput{SourceType: "test_run", ExternalRef: largeInputTestCommand, Digest: "run-a1",
		Summary: "FAIL: report: response too large for a complete 65,537 byte input", SourceCommit: recordedCommit,
		Paths: []string{"report/builder.go", "report/builder_large_test.go"}}
	if _, err := writer.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: newRequestID(), ExpectedRevision: 1,
		Provenance: provenance,
		Event: pgengram.CheckpointEvent{Kind: "test_result", Summary: "TestBuildLargeInput fails at 65,537 bytes",
			Evidence: []pgengram.EvidenceInput{failedRun},
			Details: &pgengram.EventDetails{Action: "Ran the regression test with a complete dataset", Command: largeInputTestCommand,
				TestID: "report.TestBuildLargeInput", Result: "failed", ObservedResult: "report: response too large"}}}); err != nil {
		t.Fatalf("checkpoint test result: %v", err)
	}
	if _, err := writer.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: newRequestID(), ExpectedRevision: 2,
		Provenance: provenance,
		Event: pgengram.CheckpointEvent{Kind: "hypothesis_ruled_out", ClaimID: incompleteInput.ClaimID,
			Summary: "Incomplete input ruled out", Reason: "The failure reproduced with a complete input dataset.",
			Evidence: []pgengram.EvidenceInput{failedRun}, NextStep: recordedNextStep}}); err != nil {
		t.Fatalf("checkpoint ruled out: %v", err)
	}
	capHypothesis, err := writer.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(), Subject: subject,
		Predicate: "proposed_fix", Kind: "hypothesis", CaseID: opened.CaseID, Provenance: provenance,
		Identifiers: []string{"maxReportBytes", "report.Build"},
		Summary:     "Raising maxReportBytes above 65,536 in report/builder.go would let the fixture pass"})
	if err != nil {
		t.Fatalf("record proposed fix: %v", err)
	}
	return &handoverScenario{Repository: repository, Deployment: deployment, Scope: scope, WriterClient: writer, ReaderClient: reader,
		CaseID: opened.CaseID, IncompleteInput: incompleteInput.ClaimID, CapHypothesis: capHypothesis.ClaimID, RecordedAtCommit: recordedCommit}
}

// readerCheckout clones the fixture to a different path, as device B would.
func (s *handoverScenario) readerCheckout(t *testing.T, snapshotName string) gitcheck.Checkout {
	t.Helper()
	destination := filepath.Join(t.TempDir(), "device-b-checkout")
	if err := s.Repository.CloneAt(destination, snapshotName); err != nil {
		t.Fatalf("clone for reader: %v", err)
	}
	return gitcheck.Checkout{Directory: destination}
}

func findClaim(claims []pgengram.Claim, claimID string) *pgengram.Claim {
	for index := range claims {
		if claims[index].ClaimID == claimID {
			return &claims[index]
		}
	}
	return nil
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestEvaluationResumeSurfacesThresholdAndRuledOutIncompleteInput(t *testing.T) {
	scenario := newHandoverScenario(t)
	ctx := testContext(t)
	brief, err := resume.WithCheckout(ctx, scenario.ReaderClient, scenario.readerCheckout(t, "failing_test"),
		pgengram.ResumeWorkInput{CaseID: scenario.CaseID})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if brief.Status != "resumed" || brief.NextAction == nil || brief.NextAction.Text != recordedNextStep || brief.NextAction.Suppressed {
		t.Fatalf("next action must be the recorded size-limit check, got %s", mustJSON(t, brief.NextAction))
	}
	ruledOut := findClaim(brief.RejectedApproaches, scenario.IncompleteInput)
	if ruledOut == nil || ruledOut.Status != "ruled_out" || !strings.Contains(ruledOut.Reason, "complete input dataset") {
		t.Fatalf("the already-checked explanation must be listed as rejected with its reason: %s", mustJSON(t, brief.RejectedApproaches))
	}
	if len(ruledOut.Evidence) == 0 || ruledOut.Evidence[0].Relation != "contradicts" || ruledOut.Evidence[0].ExternalRef != largeInputTestCommand {
		t.Fatalf("rejected approach must carry its counter-evidence: %s", mustJSON(t, ruledOut.Evidence))
	}
	foundThreshold := false
	for _, entry := range brief.ProcessTrace {
		if entry.Kind == "test_result" && entry.Result == "failed" && strings.Contains(entry.Summary, "65,537") && entry.Command == largeInputTestCommand {
			foundThreshold = true
		}
	}
	if !foundThreshold {
		t.Fatalf("process trace must carry the failing threshold run: %s", mustJSON(t, brief.ProcessTrace))
	}
	if len(brief.StalenessWarnings) != 0 {
		t.Fatalf("same revision must not warn: %s", mustJSON(t, brief.StalenessWarnings))
	}
}

func TestEvaluationStaleFixIsSuppressedAfterCapRemoved(t *testing.T) {
	scenario := newHandoverScenario(t)
	ctx := testContext(t)
	brief, err := resume.WithCheckout(ctx, scenario.ReaderClient, scenario.readerCheckout(t, "cap_removed"),
		pgengram.ResumeWorkInput{CaseID: scenario.CaseID})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if brief.NextAction == nil || !brief.NextAction.Suppressed || brief.NextAction.Reason != "paths_changed" {
		t.Fatalf("the recorded next step targets code that changed and must be suppressed: %s", mustJSON(t, brief.NextAction))
	}
	if strings.Contains(brief.NextAction.Text, recordedNextStep) || brief.NextAction.Historical != recordedNextStep {
		t.Fatalf("stale recommendation must move to historical display only: %s", mustJSON(t, brief.NextAction))
	}
	proposedFix := findClaim(brief.Unresolved, scenario.CapHypothesis)
	if proposedFix == nil || proposedFix.Applicability == nil || proposedFix.Applicability.Verdict != "paths_changed" || proposedFix.Applicability.StillApplies {
		t.Fatalf("the old proposed fix must be marked as written for changed code: %s", mustJSON(t, brief.Unresolved))
	}
	if !contains(proposedFix.Applicability.ChangedPaths, "report/builder.go") {
		t.Fatalf("verdict must name the changed path: %v", proposedFix.Applicability.ChangedPaths)
	}
	if len(brief.StalenessWarnings) == 0 {
		t.Fatal("a staleness warning is required")
	}
	// Historical display is preserved: the rejected approach is still listed.
	if findClaim(brief.RejectedApproaches, scenario.IncompleteInput) == nil {
		t.Fatal("history must remain visible after HEAD moved")
	}
}

func TestEvaluationUnrelatedFormattingTaskGetsNoHistoricalAdvice(t *testing.T) {
	scenario := newHandoverScenario(t)
	ctx := testContext(t)
	checkout := scenario.readerCheckout(t, "failing_test")
	const unrelatedTask = "Align the flag descriptions in the fmtcli help text"

	brief, err := resume.WithCheckout(ctx, scenario.ReaderClient, checkout, pgengram.ResumeWorkInput{Query: unrelatedTask})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if brief.Status != "none" || brief.Case != nil || brief.NextAction != nil || len(brief.Candidates) != 0 ||
		len(brief.VerifiedFacts)+len(brief.Unresolved)+len(brief.RejectedApproaches)+len(brief.ProcessTrace) != 0 {
		t.Fatalf("an unrelated task must receive nothing: %s", mustJSON(t, brief))
	}
	found, err := scenario.ReaderClient.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: unrelatedTask})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(found.Results) != 0 {
		t.Fatalf("explicit search for an unrelated task must abstain: %s", mustJSON(t, found.Results))
	}

	// Positive controls: the abstention above is not because retrieval is broken.
	related, err := resume.WithCheckout(ctx, scenario.ReaderClient, checkout, pgengram.ResumeWorkInput{Query: "report builder fails on large input"})
	if err != nil || related.Status != "candidates" || len(related.Candidates) != 1 || related.Candidates[0].CaseID != scenario.CaseID {
		t.Fatalf("a related task must find the case as a candidate: %s err=%v", mustJSON(t, related), err)
	}
	if related.NextAction != nil || len(related.Unresolved)+len(related.RejectedApproaches)+len(related.ProcessTrace) != 0 {
		t.Fatalf("a candidate list must carry titles only, never content: %s", mustJSON(t, related))
	}
	exact, err := scenario.ReaderClient.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: "maxReportBytes"})
	if err != nil || len(exact.Results) == 0 || exact.Results[0].Claim == nil || exact.Results[0].Claim.ClaimID != scenario.CapHypothesis {
		t.Fatalf("exact identifier search must find the claim: %s err=%v", mustJSON(t, exact), err)
	}
}

func TestEvaluationNewHostRecoversNextTestAndSourceWithoutFabricatedResults(t *testing.T) {
	scenario := newHandoverScenario(t)
	ctx := testContext(t)
	checkout := scenario.readerCheckout(t, "failing_test")

	// Device B has no local chat and no case id: it describes the work.
	candidates, err := resume.WithCheckout(ctx, scenario.ReaderClient, checkout, pgengram.ResumeWorkInput{Query: "resume the report builder large input work"})
	if err != nil || candidates.Status != "candidates" || len(candidates.Candidates) != 1 {
		t.Fatalf("want one candidate, got %s err=%v", mustJSON(t, candidates), err)
	}
	brief, err := resume.WithCheckout(ctx, scenario.ReaderClient, checkout, pgengram.ResumeWorkInput{CaseID: candidates.Candidates[0].CaseID})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if brief.NextAction == nil || brief.NextAction.Text != recordedNextStep {
		t.Fatalf("next test not recovered: %s", mustJSON(t, brief.NextAction))
	}
	if brief.NextAction.Applicability == nil || brief.NextAction.Applicability.Verdict != "same_revision" || brief.NextAction.SourceCommit != scenario.RecordedAtCommit {
		t.Fatalf("next step must carry its source revision and verdict: %s", mustJSON(t, brief.NextAction))
	}
	// No fabricated results: nothing was verified by A, so nothing is presented as verified.
	if len(brief.VerifiedFacts) != 0 {
		t.Fatalf("no fact was verified; brief must not present any: %s", mustJSON(t, brief.VerifiedFacts))
	}
	proposedFix := findClaim(brief.Unresolved, scenario.CapHypothesis)
	if proposedFix == nil || proposedFix.Status != "proposed" || proposedFix.Verification != nil {
		t.Fatalf("the proposed fix must be shown as unverified: %s", mustJSON(t, brief.Unresolved))
	}
	if proposedFix.RecordedBy != "laptop-a/claude-code" {
		t.Fatalf("the record must say which device and client wrote it, got %q", proposedFix.RecordedBy)
	}
	if brief.UntrustedContentNotice == "" {
		t.Fatal("brief must mark stored text as untrusted data")
	}
	if encoded := mustJSON(t, brief); len(encoded) > 8192 {
		t.Fatalf("brief exceeds the hard byte cap: %d", len(encoded))
	}

	// B reruns the test (simulated), records the outcome and closes the loop;
	// a fresh A session sees it.
	if _, err := scenario.ReaderClient.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: scenario.CaseID, RequestID: newRequestID(),
		ExpectedRevision: brief.Case.Revision,
		Event: pgengram.CheckpointEvent{Kind: "test_result", Summary: "Still failing at 65,537 bytes on device B",
			Details: &pgengram.EventDetails{Command: largeInputTestCommand, Result: "failed"}}}); err != nil {
		t.Fatalf("B checkpoint: %v", err)
	}
	seenByA, err := scenario.WriterClient.GetCase(context.Background(), pgengram.GetCaseInput{CaseID: scenario.CaseID})
	if err != nil || seenByA.Events[len(seenByA.Events)-1].Actor != "desktop-b/codex" {
		t.Fatalf("A must see B's event with its actor: err=%v", err)
	}
}

func contains(items []string, wanted string) bool {
	for _, item := range items {
		if item == wanted {
			return true
		}
	}
	return false
}
