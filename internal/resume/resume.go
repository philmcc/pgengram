// Package resume combines a stored brief with the state of the bound
// checkout. It revalidates recorded source revisions against the current
// code, suppresses stale recommendations and keeps them for historical
// display. It never runs a command found in memory.
package resume

import (
	"context"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/gitcheck"
)

// WithCheckout resumes work and annotates the brief with applicability
// verdicts computed from the checkout. The checkout's HEAD always replaces
// any caller-supplied head.
func WithCheckout(ctx context.Context, client *pgengram.Client, checkout gitcheck.Checkout, input pgengram.ResumeWorkInput) (*pgengram.Brief, error) {
	head, _, headErr := checkout.Head(ctx)
	if headErr == nil {
		input.Head = head
	} else {
		input.Head = ""
	}
	brief, err := client.ResumeWork(ctx, input)
	if err != nil {
		return nil, err
	}
	if brief.Status != "resumed" {
		return brief, nil
	}
	Annotate(ctx, brief, checkout)
	return brief, nil
}

// Annotate fills applicability on a resumed brief and applies suppression.
func Annotate(ctx context.Context, brief *pgengram.Brief, checkout gitcheck.Checkout) {
	// The database can only say "the head differs". Replace those generic
	// warnings with verdicts based on ancestry and changed paths.
	preciseWarnings := brief.StalenessWarnings[:0:0]
	for _, warning := range brief.StalenessWarnings {
		if warning.Kind != "head_changed" {
			preciseWarnings = append(preciseWarnings, warning)
		}
	}
	brief.StalenessWarnings = preciseWarnings

	annotateClaims := func(claims []pgengram.Claim) {
		for index := range claims {
			claim := &claims[index]
			recordedCommit, recordedPaths := claimSource(claim)
			if recordedCommit == "" {
				continue
			}
			verdict := checkout.Assess(ctx, recordedCommit, recordedPaths)
			claim.Applicability = &verdict
			if !verdict.StillApplies {
				brief.StalenessWarnings = append(brief.StalenessWarnings, pgengram.StalenessWarning{
					Kind: verdict.Verdict, ClaimID: claim.ClaimID, RecordedCommit: recordedCommit, Message: verdict.Detail})
			}
		}
	}
	annotateClaims(brief.VerifiedFacts)
	annotateClaims(brief.Unresolved)
	annotateClaims(brief.RejectedApproaches)

	if brief.NextAction != nil && brief.NextAction.Text != "" && !brief.NextAction.Suppressed && brief.NextAction.SourceCommit != "" {
		verdict := checkout.Assess(ctx, brief.NextAction.SourceCommit, brief.NextAction.SourcePaths)
		brief.NextAction.Applicability = &verdict
		if !verdict.StillApplies {
			brief.NextAction.Suppressed = true
			brief.NextAction.Reason = verdict.Verdict
			brief.NextAction.Historical = brief.NextAction.Text
			brief.NextAction.Text = "Revalidate before acting. " + verdict.Detail
			brief.StalenessWarnings = append(brief.StalenessWarnings, pgengram.StalenessWarning{
				Kind: verdict.Verdict, RecordedCommit: brief.NextAction.SourceCommit,
				Message: "The recorded next step was written for different code and is shown only as history. " + verdict.Detail})
		}
	}
}

// claimSource picks the commit and paths a claim revision depends on: its own
// provenance first, then its evidence.
func claimSource(claim *pgengram.Claim) (string, []string) {
	recordedCommit := claim.SourceCommit
	recordedPaths := append([]string(nil), claim.SourcePaths...)
	for _, evidence := range claim.Evidence {
		if recordedCommit == "" {
			recordedCommit = evidence.SourceCommit
		}
		recordedPaths = append(recordedPaths, evidence.SourcePaths...)
	}
	if claim.Verification != nil && recordedCommit == "" {
		recordedCommit = claim.Verification.SourceRevision
	}
	return recordedCommit, recordedPaths
}
