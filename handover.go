package pgengram

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// maximumRuledOutPerHandover bounds one handover so it stays a note, not a log.
const maximumRuledOutPerHandover = 5

// Field limits, in characters, checked before anything is written. They sit
// at or under the database's own limits so a handover is never half saved
// because a later field was too long.
const (
	ruledOutSummaryPrefix      = "Ruled out: "
	maximumHandoverTitleLength = 300
	maximumHandoverObserved    = 2000
	maximumHandoverNextStep    = 1000
	maximumRuledOutExplanation = 1900
	maximumRuledOutReason      = 1000
)

// RuledOutInput is one explanation the session eliminated, with the
// observation that eliminated it.
type RuledOutInput struct {
	Explanation string      `json:"explanation" jsonschema:"the explanation that turned out to be wrong, as one sentence"`
	Reason      string      `json:"reason" jsonschema:"what you observed that rules it out"`
	Subject     *SubjectRef `json:"subject,omitempty" jsonschema:"what the explanation was about; defaults to the handover's subject"`
}

// HandoverInput is everything a session leaves for the next one, in one call.
type HandoverInput struct {
	RequestID  string          `json:"request_id,omitempty" jsonschema:"optional UUID; reuse the same value to retry safely"`
	CaseID     string          `json:"case_id,omitempty" jsonschema:"the case resume_work gave you; omit to open a new case"`
	Title      string          `json:"title,omitempty" jsonschema:"short title for a new case; required without case_id"`
	Subject    *SubjectRef     `json:"subject,omitempty" jsonschema:"the exact failing test, file or symbol, so the next session can find this"`
	Observed   string          `json:"observed" jsonschema:"what you tried and what you observed"`
	NextStep   string          `json:"next_step" jsonschema:"exactly one concrete next action"`
	RuledOut   []RuledOutInput `json:"ruled_out,omitempty" jsonschema:"up to 5 explanations you eliminated, so nobody repeats them"`
	Provenance *Provenance     `json:"provenance,omitempty" jsonschema:"list the repository paths the next step depends on"`
}

// HandoverReceipt identifies what LeaveHandover wrote.
type HandoverReceipt struct {
	CaseID string `json:"case_id"`
	// RequestID is the id this handover ran under: pass it again to retry.
	RequestID string `json:"request_id"`
	// Incomplete says what was not recorded when the handover was only partly saved.
	Incomplete       string   `json:"incomplete,omitempty"`
	Revision         int      `json:"revision"`
	RuledOutClaimIDs []string `json:"ruled_out_claim_ids,omitempty"`
	Replayed         bool     `json:"replayed"`
}

// LeaveHandover records unfinished work in one call: it opens a case (or
// continues CaseID), stores what was observed and the single next step, and
// records each eliminated explanation as a ruled-out hypothesis.
//
// It composes OpenCase, Checkpoint and RecordClaim. The observation and next
// step are written first, so a failure part-way still leaves a usable
// handover. Every write derives its request id from RequestID, so repeating
// the call with the same RequestID writes nothing twice.
//
// On a partial failure it returns both the receipt (with Incomplete set and
// the RequestID to retry under) and the error.
//
// Example:
//
//	receipt, err := client.LeaveHandover(ctx, pgengram.HandoverInput{
//		Title: "export times out", Observed: "fails at 30s on loopback",
//		NextStep: "profile the export query",
//	})
func (c *Client) LeaveHandover(ctx context.Context, input HandoverInput) (*HandoverReceipt, error) {
	if err := validateHandover(input); err != nil {
		return nil, err
	}
	requestID := input.RequestID
	if requestID == "" {
		requestID = randomUUID()
	}
	receipt := &HandoverReceipt{RequestID: requestID}
	claimSubject := input.Subject

	if input.CaseID == "" {
		opened, err := c.OpenCase(ctx, OpenCaseInput{RequestID: derivedRequestID(requestID, "open"), Title: input.Title, Subject: input.Subject,
			Summary: input.Observed, NextStep: input.NextStep, Provenance: input.Provenance})
		if err != nil {
			return nil, err
		}
		receipt.CaseID, receipt.Revision, receipt.Replayed = opened.CaseID, opened.Revision, opened.Replayed
	} else {
		detail, err := c.GetCase(ctx, GetCaseInput{CaseID: input.CaseID, Limit: 1})
		if err != nil {
			return nil, err
		}
		if claimSubject == nil {
			claimSubject = detail.Case.Subject
		}
		noted, err := c.checkpointAtCurrentRevision(ctx, detail.Case.Revision, CheckpointInput{CaseID: input.CaseID, RequestID: derivedRequestID(requestID, "observed"),
			Event: CheckpointEvent{Kind: "observation", Summary: input.Observed, NextStep: input.NextStep}, Provenance: input.Provenance})
		if err != nil {
			return nil, err
		}
		receipt.CaseID, receipt.Revision, receipt.Replayed = noted.CaseID, noted.Revision, noted.Replayed
	}
	if claimSubject == nil {
		claimSubject = &SubjectRef{Kind: "case", Key: receipt.CaseID}
	}

	for index, ruledOut := range input.RuledOut {
		subject := claimSubject
		if ruledOut.Subject != nil {
			subject = ruledOut.Subject
		}
		incomplete := func(err error) (*HandoverReceipt, error) {
			receipt.Incomplete = fmt.Sprintf("The observation and next step are saved in case %s, but ruled-out explanation %d of %d was not recorded. "+
				"Call leave_handover again with request_id %s and the same input to finish; do not open another case.",
				receipt.CaseID, index+1, len(input.RuledOut), requestID)
			return receipt, fmt.Errorf("handover saved, but ruled-out explanation %d was not recorded: %w", index+1, err)
		}
		claim, err := c.RecordClaim(ctx, RecordClaimInput{RequestID: derivedRequestID(requestID, fmt.Sprintf("claim-%d", index)), CaseID: receipt.CaseID,
			Subject: *subject, Predicate: "explains_problem", Kind: "hypothesis", Summary: ruledOut.Explanation, Provenance: input.Provenance})
		if err != nil {
			return incomplete(err)
		}
		// Evidence is keyed by its reference: one per claim, so each
		// explanation keeps its own reason.
		eliminated, err := c.checkpointAtCurrentRevision(ctx, receipt.Revision, CheckpointInput{CaseID: receipt.CaseID, RequestID: derivedRequestID(requestID, fmt.Sprintf("ruled-out-%d", index)),
			Event: CheckpointEvent{Kind: "hypothesis_ruled_out", ClaimID: claim.ClaimID, Summary: ruledOutSummaryPrefix + ruledOut.Explanation, Reason: ruledOut.Reason,
				Evidence: []EvidenceInput{{SourceType: "observation", ExternalRef: "handover:" + receipt.CaseID + ":" + claim.ClaimID, Summary: ruledOut.Reason}}},
			Provenance: input.Provenance})
		if err != nil {
			return incomplete(err)
		}
		receipt.Revision = eliminated.Revision
		receipt.RuledOutClaimIDs = append(receipt.RuledOutClaimIDs, claim.ClaimID)
	}
	return receipt, nil
}

// checkpointAtCurrentRevision appends an event and, if another session wrote
// to the case in between, retries once under the revision the database reports.
func (c *Client) checkpointAtCurrentRevision(ctx context.Context, expectedRevision int, input CheckpointInput) (*CaseReceipt, error) {
	input.ExpectedRevision = expectedRevision
	receipt, err := c.Checkpoint(ctx, input)
	var conflict *ConflictError
	if errors.As(err, &conflict) && conflict.CurrentRevision > 0 {
		input.ExpectedRevision = conflict.CurrentRevision
		return c.Checkpoint(ctx, input)
	}
	return receipt, err
}

func validateHandover(input HandoverInput) error {
	fail := func(message string) error { return &ValidationError{Message: message} }
	switch {
	case input.CaseID == "" && strings.TrimSpace(input.Title) == "":
		return fail("leave_handover needs title for a new case, or case_id to continue one")
	case strings.TrimSpace(input.Observed) == "":
		return fail("leave_handover needs observed: what you tried and what you saw")
	case strings.TrimSpace(input.NextStep) == "":
		return fail("leave_handover needs next_step: exactly one concrete next action")
	case len(input.RuledOut) > maximumRuledOutPerHandover:
		return fail(fmt.Sprintf("leave_handover accepts at most %d ruled_out items", maximumRuledOutPerHandover))
	}
	switch {
	case input.RequestID != "" && !uuidPattern.MatchString(input.RequestID):
		return fail("request_id must be a UUID")
	case utf8.RuneCountInString(input.Title) > maximumHandoverTitleLength:
		return fail(fmt.Sprintf("title exceeds %d characters", maximumHandoverTitleLength))
	case utf8.RuneCountInString(input.Observed) > maximumHandoverObserved:
		return fail(fmt.Sprintf("observed exceeds %d characters", maximumHandoverObserved))
	case utf8.RuneCountInString(input.NextStep) > maximumHandoverNextStep:
		return fail(fmt.Sprintf("next_step exceeds %d characters", maximumHandoverNextStep))
	}
	for index, ruledOut := range input.RuledOut {
		switch {
		case strings.TrimSpace(ruledOut.Explanation) == "" || strings.TrimSpace(ruledOut.Reason) == "":
			return fail(fmt.Sprintf("ruled_out[%d] needs explanation and reason", index))
		case utf8.RuneCountInString(ruledOut.Explanation) > maximumRuledOutExplanation:
			return fail(fmt.Sprintf("ruled_out[%d].explanation exceeds %d characters", index, maximumRuledOutExplanation))
		case utf8.RuneCountInString(ruledOut.Reason) > maximumRuledOutReason:
			return fail(fmt.Sprintf("ruled_out[%d].reason exceeds %d characters", index, maximumRuledOutReason))
		}
	}
	return nil
}

// derivedRequestID maps one handover request id and a step label to a stable
// UUID, so each underlying write is idempotent under the caller's one id.
func derivedRequestID(handoverRequestID, stepLabel string) string {
	digest := sha256.Sum256([]byte("pgengram-handover:" + strings.ToLower(handoverRequestID) + ":" + stepLabel))
	return formatUUID(digest[:16])
}

func randomUUID() string {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		panic("pgengram: no random source: " + err.Error())
	}
	return formatUUID(random[:])
}

func formatUUID(sixteenBytes []byte) string {
	b := append([]byte(nil), sixteenBytes...)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
