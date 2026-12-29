// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"encoding/hex"

	"github.com/is7qin/c3api/internal/api"
)

func pipelineID(raw string) [32]byte {
	var id [32]byte
	decoded, err := hex.DecodeString(raw)
	if err == nil && len(decoded) == len(id) {
		copy(id[:], decoded)
	}
	return id
}

// Only the caller can specialize category and operation. All other identity
// fields, including the immutable predecessor owned by this attempt, come from the plan.
func projectDispatchIdentity(dst *AttemptOutcome, src api.Attempt) {
	dst.ID = AttemptID(src.AttemptID)
	dst.RouteClassID = RouteClassID(src.RouteClassID)
	dst.QualityClassID = QualityClassID(src.QualityClassID)
	dst.Fingerprint = CandidateFingerprint(src.CandidateFingerprint)
	dst.TemplateID, dst.AccountID = src.TemplateID, src.AccountID
	dst.RequestedModel, dst.MappedModel = src.RequestedModel, src.MappedModel
	dst.Ordinal, dst.Lane = src.Ordinal, LaneID(src.Lane)
	dst.IdentityRevision = IdentityRevision(src.IdentityRevision)
	dst.Generation = Generation(src.RoutingGeneration)
	dst.PreviousAttemptID = (*AttemptID)(src.PreviousAttemptID)
}

func pipelineBase(attempt api.Attempt) AttemptOutcome {
	base := AttemptOutcome{CallerCategory: CallerCategory(attempt.CallerCategory), OperationTag: OperationTag(attempt.OperationTag)}
	projectDispatchIdentity(&base, attempt)
	return base
}

// dispatchFailureOutcome overlays a handled=false classification onto the
// dispatch base.
func dispatchFailureOutcome(base AttemptOutcome, code int, clientCancel, terminal bool) AttemptOutcome {
	outcome := base
	outcome.HTTPStatus = AttemptStatus(code)
	outcome.Terminal = terminal
	if clientCancel {
		outcome.Result = ResultClientCancel
		outcome.Commit = CommitNotSent
		return outcome
	}
	outcome.Result = ResultFailed
	outcome.Commit = CommitUpstreamResponded
	if code == 0 {
		outcome.Commit = CommitNotSent
	}
	return outcome
}

// flowOutcomeToken classifies a completed dispatch into the canonical flow
// outcome token. Only dispatched results reach the flow lane; the token is a
// classification of the real terminal facts (Result + HTTP status), never a
// new identity.
func flowOutcomeToken(o AttemptOutcome) string {
	switch o.Result {
	case ResultSuccess:
		return "success"
	case ResultClientCancel:
		return "client_cancel"
	case ResultFailed:
		switch {
		case o.HTTPStatus == 429:
			return "429"
		case o.HTTPStatus >= 500 && o.HTTPStatus <= 599:
			return "5xx"
		case o.HTTPStatus == 0:
			return "network"
		default:
			return "4xx"
		}
	default:
		return ""
	}
}

// flowDispatchFromAttempt is superseded by the fold-at-source stash
// (foldOwner.append): dispatch attempt data flows into stack fact values at
// settle instead of heap Dispatch rows. The outcome token mapping above is
// the single token source.
