package pgengram_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/admin"
	"github.com/philmcc/pgengram/internal/testpg"
)

// rowsHoldingMarker counts rows in every pgengram table, derived search
// columns and the deletion ledger included, whose content holds the marker.
// The test administrator is a superuser, so row security does not hide rows.
func rowsHoldingMarker(t testing.TB, ctx context.Context, connection interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, marker string) int {
	t.Helper()
	var statements []string
	for _, table := range []string{"subject", "work_case", "case_event", "evidence", "receipt", "claim", "claim_revision", "support", "link", "erasure"} {
		statements = append(statements, "SELECT pg_catalog.count(*) AS n FROM engram."+table+" AS t WHERE pg_catalog.to_jsonb(t)::text ILIKE '%' || $1 || '%'")
	}
	var total int
	if err := connection.QueryRow(ctx, "SELECT coalesce(pg_catalog.sum(n), 0)::int FROM ("+strings.Join(statements, " UNION ALL ")+") AS counts", marker).Scan(&total); err != nil {
		t.Fatalf("scan tables for marker: %v", err)
	}
	return total
}

// seedErasableCase writes a case whose every text field carries the marker:
// title, subject, observation, next step, a ruled-out claim and its evidence.
func seedErasableCase(t testing.TB, ctx context.Context, client *pgengram.Client, marker string) *pgengram.HandoverReceipt {
	t.Helper()
	receipt, err := client.LeaveHandover(ctx, pgengram.HandoverInput{
		Title: "Erasable " + marker, Subject: &pgengram.SubjectRef{Kind: "file", Key: "src/" + marker + ".go"},
		Observed: "observed " + marker, NextStep: "next " + marker,
		RuledOut: []pgengram.RuledOutInput{{Explanation: "explanation " + marker, Reason: "reason " + marker}}})
	if err != nil {
		t.Fatalf("seed case: %v", err)
	}
	return receipt
}

func TestExportProjectHoldsEveryRecordOfThatProjectAndNothingOfAnother(t *testing.T) {
	cluster := testpg.Clusters(t, 1)[0]
	deployment := testpg.NewDeployment(t, cluster, "standard")
	ctx := testContext(t)
	workspaceID := deployment.MustWorkspace(t, "personal")
	scopeP, scopeQ := deployment.MustProject(t, workspaceID, "p", "Same title"), deployment.MustProject(t, workspaceID, "q", "Same title")
	deviceID := deployment.MustDevice(t, workspaceID, "laptop", true)
	loginP, loginQ := deployment.MustLogin(t, scopeP, deviceID, "claude-code"), deployment.MustLogin(t, scopeQ, deviceID, "codex")
	markerP, markerQ := canary("exportp"), canary("exportq")
	seedErasableCase(t, ctx, clientFor(t, deployment, loginP), markerP)
	seedErasableCase(t, ctx, clientFor(t, deployment, loginQ), markerQ)

	tables := map[string]int{}
	var exported strings.Builder
	count, err := deployment.Administrator.ExportProject(ctx, workspaceID, scopeP.ProjectID, func(record json.RawMessage) error {
		var parsed struct {
			Table string         `json:"table"`
			Row   map[string]any `json:"row"`
		}
		if err := json.Unmarshal(record, &parsed); err != nil {
			return err
		}
		if _, hasSearchColumn := parsed.Row["search_tsv"]; hasSearchColumn {
			t.Errorf("derived search column exported from %s", parsed.Table)
		}
		tables[parsed.Table]++
		exported.Write(record)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"project": 1, "principal": 1, "subject": 1, "work_case": 1, "case_event": 2, "evidence": 1, "claim": 1, "claim_revision": 2, "support": 1}
	for table, wantCount := range want {
		if tables[table] != wantCount {
			t.Errorf("table %s: exported %d records, want %d (all: %v)", table, tables[table], wantCount, tables)
		}
	}
	if count == 0 || !strings.Contains(exported.String(), markerP) || strings.Contains(exported.String(), markerQ) {
		t.Fatalf("export must hold project P's content and none of Q's (records=%d)", count)
	}
	if _, err := deployment.Administrator.ExportProject(ctx, workspaceID, newRequestID(), func(json.RawMessage) error { return nil }); err == nil {
		t.Fatal("exporting an unknown project must fail")
	}
	// No device login can export or erase, with any capability.
	var permissionError *pgconn.PgError
	for _, statement := range []string{
		`SELECT engram_admin.export_project($1::uuid, $2::uuid)`,
		`SELECT engram_admin.erase($1::uuid, $2::uuid, 'project', $2::uuid)`,
	} {
		_, err := loginP.Pool.Exec(ctx, statement, workspaceID, scopeP.ProjectID)
		if !errors.As(err, &permissionError) || permissionError.Code != "42501" {
			t.Fatalf("a device login must be denied %q, got %v", statement, err)
		}
	}
	if _, err := loginP.Pool.Exec(ctx, `SELECT engram_admin.erasure_ledger()`); !errors.As(err, &permissionError) || permissionError.Code != "42501" {
		t.Fatalf("a device login must not read the deletion ledger, got %v", err)
	}
}

func TestEraseCaseRemovesItsContentFromEveryTableAndKeepsOnlyANonContentLedgerEntry(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	erasedMarker, keptMarker := canary("erased"), canary("kept")
	erasable := seedErasableCase(t, ctx, fixture.Client, erasedMarker)
	kept := seedErasableCase(t, ctx, fixture.Client, keptMarker)
	// A claim in the kept case is flagged by an event in the case to be erased,
	// so its review reason quotes that event.
	flagged, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(), CaseID: kept.CaseID,
		Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"}, Predicate: "works", Kind: "fact", Summary: "kept fact " + keptMarker,
		Provenance: &pgengram.Provenance{SourceCommit: "abcdef1234"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: erasable.CaseID, RequestID: newRequestID(), ExpectedRevision: erasable.Revision,
		Event: pgengram.CheckpointEvent{Kind: "source_reverted", Summary: "reverted because " + erasedMarker, RevertedCommit: "abcdef1"}}); err != nil {
		t.Fatal(err)
	}
	if before := rowsHoldingMarker(t, ctx, fixture.Deployment.AdminPool, erasedMarker); before < 8 {
		t.Fatalf("control: the marker must be spread over the tables before erasure, found %d rows", before)
	}

	result, err := fixture.Deployment.Administrator.Erase(ctx, admin.ErasureTarget{WorkspaceID: fixture.Scope.WorkspaceID, ProjectID: fixture.Scope.ProjectID, Kind: "case", TargetID: erasable.CaseID})
	if err != nil {
		t.Fatal(err)
	}
	if result.ErasureID == "" || result.Removed["work_case"] != 1 || result.Removed["case_event"] != 3 || result.Removed["claim"] != 1 ||
		result.Removed["evidence"] != 1 || result.Removed["subject"] != 1 {
		t.Fatalf("erasure result: %s", mustJSON(t, result))
	}
	if after := rowsHoldingMarker(t, ctx, fixture.Deployment.AdminPool, erasedMarker); after != 0 {
		t.Fatalf("erased content must be gone from every table, search columns, receipts and the ledger: %d rows still hold it", after)
	}
	// Through the runtime API too: by id, by subject and by search.
	if _, err := fixture.Client.GetCase(ctx, pgengram.GetCaseInput{CaseID: erasable.CaseID}); !errors.Is(err, pgengram.ErrUnavailable) {
		t.Fatalf("erased case by id: %v", err)
	}
	if found, err := fixture.Client.SearchMemory(ctx, pgengram.SearchMemoryInput{Query: erasedMarker, IncludeHistory: true}); err != nil || len(found.Results) != 0 {
		t.Fatalf("erased content in search: %s err=%v", mustJSON(t, found), err)
	}
	// The other case is untouched, and its flagged claim stays flagged without the quote.
	if detail, err := fixture.Client.GetCase(ctx, pgengram.GetCaseInput{CaseID: kept.CaseID}); err != nil || len(detail.Events) != 2 || len(detail.Claims) != 2 {
		t.Fatalf("the kept case must be intact: %v", err)
	}
	history, err := fixture.Client.GetTimeline(ctx, pgengram.TimelineInput{ClaimID: flagged.ClaimID})
	if err != nil || history.BelievedAt == nil || history.BelievedAt.NeedsReview == nil || strings.Contains(history.BelievedAt.NeedsReview.Reason, erasedMarker) {
		t.Fatalf("the flag must remain, without the erased text: %s err=%v", mustJSON(t, history), err)
	}
	ledger, err := fixture.Deployment.Administrator.ErasureLedger(ctx)
	if err != nil || !strings.Contains(string(ledger), erasable.CaseID) || strings.Contains(string(ledger), erasedMarker) {
		t.Fatalf("ledger must name the erased id and hold no content: %s err=%v", ledger, err)
	}
	// Erasing something that is not there is an error, not a silent success.
	if _, err := fixture.Deployment.Administrator.Erase(ctx, admin.ErasureTarget{WorkspaceID: fixture.Scope.WorkspaceID, ProjectID: fixture.Scope.ProjectID, Kind: "case", TargetID: erasable.CaseID}); err == nil {
		t.Fatal("erasing an absent case must fail")
	}
}

func TestEraseClaimBlanksEventsThatQuoteItAndLeavesTheCaseUsable(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	marker := canary("claimonly")
	receipt, err := fixture.Client.LeaveHandover(ctx, pgengram.HandoverInput{Title: "Case stays", Observed: "plain observation", NextStep: "plain next step",
		RuledOut: []pgengram.RuledOutInput{{Explanation: "explanation " + marker, Reason: "reason " + marker}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Deployment.Administrator.Erase(ctx, admin.ErasureTarget{WorkspaceID: fixture.Scope.WorkspaceID, ProjectID: fixture.Scope.ProjectID, Kind: "claim", TargetID: receipt.RuledOutClaimIDs[0]}); err != nil {
		t.Fatal(err)
	}
	if remaining := rowsHoldingMarker(t, ctx, fixture.Deployment.AdminPool, marker); remaining != 0 {
		t.Fatalf("the claim's text must be gone, including from the event that quoted it: %d rows", remaining)
	}
	brief, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{CaseID: receipt.CaseID})
	if err != nil || brief.Status != "resumed" || brief.NextAction == nil || brief.NextAction.Text != "plain next step" || len(brief.RejectedApproaches) != 0 {
		t.Fatalf("the case must still resume, without the erased claim: %s err=%v", mustJSON(t, brief), err)
	}
	// The case keeps accepting writes at its revision.
	if _, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: receipt.CaseID, RequestID: newRequestID(), ExpectedRevision: receipt.Revision,
		Event: pgengram.CheckpointEvent{Kind: "observation", Summary: "after erasure"}}); err != nil {
		t.Fatalf("checkpoint after a claim erasure: %v", err)
	}
}

func TestEraseProjectRemovesAllItsContentAndLeavesOtherProjectsAlone(t *testing.T) {
	cluster := testpg.Clusters(t, 1)[0]
	deployment := testpg.NewDeployment(t, cluster, "standard")
	ctx := testContext(t)
	workspaceID := deployment.MustWorkspace(t, "personal")
	scopeP, scopeQ := deployment.MustProject(t, workspaceID, "p", "P"), deployment.MustProject(t, workspaceID, "q", "Q")
	deviceID := deployment.MustDevice(t, workspaceID, "laptop", true)
	clientP := clientFor(t, deployment, deployment.MustLogin(t, scopeP, deviceID, "claude-code"))
	clientQ := clientFor(t, deployment, deployment.MustLogin(t, scopeQ, deviceID, "codex"))
	markerP, markerQ := canary("wholep"), canary("wholeq")
	seedErasableCase(t, ctx, clientP, markerP)
	seedErasableCase(t, ctx, clientP, markerP+"second")
	seedErasableCase(t, ctx, clientQ, markerQ)
	if _, err := deployment.Administrator.Erase(ctx, admin.ErasureTarget{WorkspaceID: workspaceID, ProjectID: scopeP.ProjectID, Kind: "project", TargetID: scopeQ.ProjectID}); err == nil {
		t.Fatal("a project erasure whose target id is another project must be refused")
	}
	if _, err := deployment.Administrator.Erase(ctx, admin.ErasureTarget{WorkspaceID: workspaceID, ProjectID: scopeP.ProjectID, Kind: "project", TargetID: scopeP.ProjectID}); err != nil {
		t.Fatal(err)
	}
	if rowsHoldingMarker(t, ctx, deployment.AdminPool, markerP) != 0 || rowsHoldingMarker(t, ctx, deployment.AdminPool, markerQ) == 0 {
		t.Fatal("project P must be empty and project Q untouched")
	}
	// The emptied project still works.
	if _, err := clientP.LeaveHandover(ctx, pgengram.HandoverInput{Title: "fresh start", Observed: "o", NextStep: "n"}); err != nil {
		t.Fatalf("an erased project must accept new work: %v", err)
	}
}

func TestReapplyErasuresRejectsMalformedLedgerAndIgnoresTargetsThatAreAbsent(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	for name, ledger := range map[string]string{"not an array": `{}`, "entry missing a field": `[{"erasure_id":"00000000-0000-4000-8000-000000000001"}]`} {
		if _, err := fixture.Deployment.Administrator.ReapplyErasures(ctx, json.RawMessage(ledger)); err == nil {
			t.Fatalf("%s must be refused", name)
		}
	}
	absent := `[{"erasure_id":"00000000-0000-4000-8000-000000000001","workspace_id":"` + fixture.Scope.WorkspaceID + `","project_id":"` + fixture.Scope.ProjectID +
		`","target_kind":"case","target_id":"00000000-0000-4000-8000-000000000002","erased_at":"2026-01-01T00:00:00Z"}]`
	result, err := fixture.Deployment.Administrator.ReapplyErasures(ctx, json.RawMessage(absent))
	if err != nil || result.Entries != 1 || result.ErasedAgain != 0 {
		t.Fatalf("an entry whose target is absent is recorded and erases nothing: %s err=%v", mustJSON(t, result), err)
	}
	if ledger, err := fixture.Deployment.Administrator.ErasureLedger(ctx); err != nil || !strings.Contains(string(ledger), "00000000-0000-4000-8000-000000000002") {
		t.Fatalf("the entry must be carried into this database's ledger: %s", ledger)
	}
}

// inContainer runs a PostgreSQL client tool inside the disposable test
// container. The password travels in the environment, never as an argument.
func inContainer(t testing.TB, cluster testpg.ClusterInfo, arguments ...string) {
	t.Helper()
	command := exec.Command("docker", append([]string{"exec", "-e", "PGPASSWORD", cluster.Name}, arguments...)...)
	command.Env = append(os.Environ(), "PGPASSWORD="+cluster.Password)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%s in the test container failed: %v: %s", arguments[0], err, output)
	}
}

func TestErasedContentRestoredFromAnOlderBackupIsErasedAgainByReapplyingTheLedger(t *testing.T) {
	cluster := testpg.Clusters(t, 1)[0]
	deployment := testpg.NewDeployment(t, cluster, "standard")
	ctx := testContext(t)
	workspaceID := deployment.MustWorkspace(t, "personal")
	scope := deployment.MustProject(t, workspaceID, "backup", "Backup")
	deviceID := deployment.MustDevice(t, workspaceID, "laptop", true)
	client := clientFor(t, deployment, deployment.MustLogin(t, scope, deviceID, "claude-code"))
	erasedMarker, keptMarker := canary("restorederased"), canary("restoredkept")
	erasable := seedErasableCase(t, ctx, client, erasedMarker)
	seedErasableCase(t, ctx, client, keptMarker)

	// Back up, THEN erase: the backup still holds the erased content.
	dumpPath := "/tmp/" + deployment.DatabaseName + ".dump"
	inContainer(t, cluster, "pg_dump", "-h", "127.0.0.1", "-U", cluster.User, "-d", deployment.DatabaseName, "-Fc", "-f", dumpPath)
	if _, err := deployment.Administrator.Erase(ctx, admin.ErasureTarget{WorkspaceID: workspaceID, ProjectID: scope.ProjectID, Kind: "case", TargetID: erasable.CaseID}); err != nil {
		t.Fatal(err)
	}
	ledger, err := deployment.Administrator.ErasureLedger(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Restore under a different database name, which no device descriptor points at.
	restoredName := deployment.DatabaseName + "_restored"
	inContainer(t, cluster, "createdb", "-h", "127.0.0.1", "-U", cluster.User, restoredName)
	t.Cleanup(func() {
		inContainer(t, cluster, "dropdb", "-h", "127.0.0.1", "-U", cluster.User, "--if-exists", "--force", restoredName)
		inContainer(t, cluster, "rm", "-f", dumpPath)
	})
	inContainer(t, cluster, "pg_restore", "-h", "127.0.0.1", "-U", cluster.User, "-d", restoredName, "--exit-on-error", dumpPath)
	restored, err := pgx.Connect(ctx, cluster.DSN(cluster.User, cluster.Password, restoredName, "disable"))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close(ctx)
	if rowsHoldingMarker(t, ctx, restored, erasedMarker) == 0 {
		t.Fatal("control: the restored backup must contain the content that was erased after it was taken")
	}
	result, err := admin.New(restored).ReapplyErasures(ctx, ledger)
	if err != nil || result.Entries != 1 || result.ErasedAgain != 1 {
		t.Fatalf("reapply: %s err=%v", mustJSON(t, result), err)
	}
	if rowsHoldingMarker(t, ctx, restored, erasedMarker) != 0 || rowsHoldingMarker(t, ctx, restored, keptMarker) == 0 {
		t.Fatal("after reapplying the ledger the erased content must be gone and the rest kept")
	}
	if restoredLedger, err := admin.New(restored).ErasureLedger(ctx); err != nil || !strings.Contains(string(restoredLedger), erasable.CaseID) {
		t.Fatalf("the restored database must carry the ledger entry: %s", restoredLedger)
	}
	// Reapplying twice changes nothing.
	if again, err := admin.New(restored).ReapplyErasures(ctx, ledger); err != nil || again.ErasedAgain != 0 {
		t.Fatalf("second reapply: %s err=%v", mustJSON(t, again), err)
	}
}

func TestEraseCaseAlsoRemovesEventEvidenceLongRevertQuotesAndWhatItWroteIntoOtherCases(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	erasedMarker, keptMarker := canary("erasedwide"), canary("keptwide")
	erasable := seedErasableCase(t, ctx, fixture.Client, erasedMarker)
	kept := seedErasableCase(t, ctx, fixture.Client, keptMarker)
	flagged, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(), CaseID: kept.CaseID,
		Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"}, Predicate: "works", Kind: "fact", Summary: "kept fact " + keptMarker,
		Provenance: &pgengram.Provenance{SourceCommit: "abcdef1234"}})
	if err != nil {
		t.Fatal(err)
	}
	foreignHypothesis, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(), CaseID: kept.CaseID,
		Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"}, Predicate: "cause", Kind: "hypothesis", Summary: "kept hypothesis " + keptMarker})
	if err != nil {
		t.Fatal(err)
	}
	revision := erasable.Revision
	checkpoint := func(event pgengram.CheckpointEvent) {
		t.Helper()
		receipt, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: erasable.CaseID, RequestID: newRequestID(), ExpectedRevision: revision, Event: event})
		if err != nil {
			t.Fatal(err)
		}
		revision = receipt.Revision
	}
	// An observation whose evidence is attached to no claim.
	checkpoint(pgengram.CheckpointEvent{Kind: "observation", Summary: "saw it",
		Evidence: []pgengram.EvidenceInput{{SourceType: "report", ExternalRef: "ref-" + erasedMarker, Summary: "evidence " + erasedMarker}}})
	// A revert note too long to fit whole into the review reason it is copied to.
	checkpoint(pgengram.CheckpointEvent{Kind: "source_reverted", Summary: erasedMarker + " " + strings.Repeat("long revert note ", 85), RevertedCommit: "abcdef1"})
	// A hypothesis filed under the other case, ruled out from this one.
	checkpoint(pgengram.CheckpointEvent{Kind: "hypothesis_ruled_out", Summary: "ruled out", ClaimID: foreignHypothesis.ClaimID, Reason: "reason " + erasedMarker,
		Evidence: []pgengram.EvidenceInput{{SourceType: "report", ExternalRef: "ruled-" + erasedMarker, Summary: "contradiction " + erasedMarker}}})

	if _, err := fixture.Deployment.Administrator.Erase(ctx, admin.ErasureTarget{WorkspaceID: fixture.Scope.WorkspaceID, ProjectID: fixture.Scope.ProjectID, Kind: "case", TargetID: erasable.CaseID}); err != nil {
		t.Fatal(err)
	}
	if after := rowsHoldingMarker(t, ctx, fixture.Deployment.AdminPool, erasedMarker); after != 0 {
		t.Fatalf("erased text survives in %d rows", after)
	}
	// What belongs to the kept case stays: both claims, the flag, and the ruled-out status.
	history, err := fixture.Client.GetTimeline(ctx, pgengram.TimelineInput{ClaimID: flagged.ClaimID})
	if err != nil || history.BelievedAt == nil || history.BelievedAt.NeedsReview == nil {
		t.Fatalf("the flag on the kept claim must remain: %v", err)
	}
	ruledOut, err := fixture.Client.GetTimeline(ctx, pgengram.TimelineInput{ClaimID: foreignHypothesis.ClaimID})
	if err != nil || ruledOut.BelievedAt == nil || ruledOut.BelievedAt.Status != "ruled_out" || !strings.Contains(ruledOut.BelievedAt.Summary, keptMarker) {
		t.Fatalf("the kept hypothesis keeps its status and its own text: %s err=%v", mustJSON(t, ruledOut), err)
	}
}

func TestEraseClaimAlsoClearsTheNextStepAndFlagsWrittenByTheEventsItBlanks(t *testing.T) {
	fixture := newSingleProject(t)
	ctx := testContext(t)
	marker := canary("claimwide")
	opened, err := fixture.Client.OpenCase(ctx, pgengram.OpenCaseInput{RequestID: newRequestID(), Title: "Case stays", Summary: "plain"})
	if err != nil {
		t.Fatal(err)
	}
	hypothesis, err := fixture.Client.RecordClaim(ctx, pgengram.RecordClaimInput{RequestID: newRequestID(), CaseID: opened.CaseID,
		Subject: pgengram.SubjectRef{Kind: "repo", Key: "fixture"}, Predicate: "cause", Kind: "hypothesis", Summary: "hypothesis " + marker})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Client.Checkpoint(ctx, pgengram.CheckpointInput{CaseID: opened.CaseID, RequestID: newRequestID(), ExpectedRevision: opened.Revision,
		Event: pgengram.CheckpointEvent{Kind: "hypothesis_ruled_out", Summary: "ruled out " + marker, ClaimID: hypothesis.ClaimID, Reason: "reason " + marker,
			NextStep: "next " + marker, Evidence: []pgengram.EvidenceInput{{SourceType: "report", ExternalRef: "ref-" + marker, Summary: "saw " + marker}}},
		Provenance: &pgengram.Provenance{Session: "session " + marker}}); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Deployment.Administrator.Erase(ctx, admin.ErasureTarget{WorkspaceID: fixture.Scope.WorkspaceID, ProjectID: fixture.Scope.ProjectID, Kind: "claim", TargetID: hypothesis.ClaimID}); err != nil {
		t.Fatal(err)
	}
	if remaining := rowsHoldingMarker(t, ctx, fixture.Deployment.AdminPool, marker); remaining != 0 {
		t.Fatalf("erased text survives in %d rows", remaining)
	}
	if brief, err := fixture.Client.ResumeWork(ctx, pgengram.ResumeWorkInput{CaseID: opened.CaseID}); err != nil || brief.Status != "resumed" {
		t.Fatalf("the case must still resume: %v", err)
	}
}
