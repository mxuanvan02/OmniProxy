package proxy

import "fmt"

// Drift thresholds. These are the numbers that decide whether an operator gets
// paged, so they live here as named constants rather than inline literals at the
// comparison site.
//
// The bands are asymmetric on purpose. A creative probe like the SVG compiler
// has real sampling variance even at temperature 0 — a model can draw a
// perfectly good pelican with fewer <animate> tags on one run. Treating a 5%
// score wobble as drift would fire on every audit and train the operator to
// ignore the signal, which is worse than having no signal at all.
const (
	// identityDriftMatchMax is the largest normalised capability loss still
	// treated as noise. Below it the suspect is reported as a match.
	identityDriftMatchMax = 0.10
	// identityDriftInconclusiveMax is the ceiling of the "something moved but
	// not enough to call it a downgrade" band. Above it the verdict is drift.
	identityDriftInconclusiveMax = 0.25
)

const (
	identityVerdictMatch        = "match"
	identityVerdictDrift        = "drift"
	identityVerdictInconclusive = "inconclusive"
)

// driftVerdict is the outcome of comparing a suspect account's probe run against
// a frozen baseline.
//
// ScoreDelta is the mean normalised capability LOSS, in 0..1: how much of the
// baseline's score the suspect failed to reproduce. A suspect that scores higher
// contributes zero loss, because the question this feature answers is "is this
// weaker than the model it claims to be", not "is this different".
type driftVerdict struct {
	Model           string   `json:"model"`
	BaselineAccount string   `json:"baselineAccount"`
	SuspectAccount  string   `json:"suspectAccount"`
	ScoreDelta      float64  `json:"scoreDelta"`
	Verdict         string   `json:"verdict"`
	Reasons         []string `json:"reasons,omitempty"`
}

// compareIdentity scores a suspect probe run against a baseline.
//
// Every path that cannot produce real evidence returns inconclusive rather than
// match. That direction matters: a missing probe, a nil baseline, or a corrupt
// zero scale means the audit did not measure the thing it claims to measure, and
// reporting "match" there is exactly how a silent downgrade survives an audit
// that appears to have run.
func compareIdentity(baseline *identityBaseline, suspectAccount string, suspect []identityProbeOut) driftVerdict {
	verdict := driftVerdict{
		SuspectAccount: suspectAccount,
		Verdict:        identityVerdictInconclusive,
	}
	if baseline == nil {
		verdict.Reasons = append(verdict.Reasons, "no baseline captured for this model")
		return verdict
	}
	verdict.Model = baseline.Model
	verdict.BaselineAccount = baseline.SourceAccount

	if len(baseline.Probes) == 0 {
		verdict.Reasons = append(verdict.Reasons, "baseline has no probe results")
		return verdict
	}
	if len(suspect) == 0 {
		verdict.Reasons = append(verdict.Reasons, "suspect produced no probe results")
		return verdict
	}

	byID := make(map[string]identityProbeOut, len(suspect))
	for _, p := range suspect {
		byID[p.ProbeID] = p
	}

	var totalLoss float64
	compared := 0
	var missing []string
	var degraded []string

	for _, base := range baseline.Probes {
		if base.MaxScore <= 0 {
			// Corrupt baseline: dividing by this scale would panic or report an
			// infinite loss. Neither is evidence about the model.
			verdict.Reasons = append(verdict.Reasons,
				fmt.Sprintf("baseline probe %q has no scale (maxScore=%d)", base.ProbeID, base.MaxScore))
			return verdict
		}
		got, ok := byID[base.ProbeID]
		if !ok {
			missing = append(missing, base.ProbeID)
			continue
		}

		baseNorm := float64(base.Score) / float64(base.MaxScore)
		gotNorm := float64(got.Score) / float64(base.MaxScore)
		if gotNorm > 1 {
			gotNorm = 1
		}
		if gotNorm < 0 {
			gotNorm = 0
		}

		loss := baseNorm - gotNorm
		if loss > 0 {
			totalLoss += loss
			if loss >= identityDriftMatchMax {
				degraded = append(degraded, fmt.Sprintf("%s: %d -> %d of %d",
					base.ProbeID, base.Score, got.Score, base.MaxScore))
			}
		}
		compared++
	}

	if len(missing) > 0 {
		verdict.Reasons = append(verdict.Reasons,
			fmt.Sprintf("suspect is missing probe results: %v", missing))
		return verdict
	}
	if compared == 0 {
		verdict.Reasons = append(verdict.Reasons, "no comparable probes")
		return verdict
	}

	verdict.ScoreDelta = totalLoss / float64(compared)

	switch {
	case verdict.ScoreDelta < identityDriftMatchMax:
		verdict.Verdict = identityVerdictMatch
		verdict.Reasons = nil
	case verdict.ScoreDelta < identityDriftInconclusiveMax:
		verdict.Verdict = identityVerdictInconclusive
		verdict.Reasons = append(verdict.Reasons,
			fmt.Sprintf("capability loss %.2f is inside the inconclusive band", verdict.ScoreDelta))
		verdict.Reasons = append(verdict.Reasons, degraded...)
	default:
		verdict.Verdict = identityVerdictDrift
		verdict.Reasons = append(verdict.Reasons,
			fmt.Sprintf("capability loss %.2f exceeds the drift threshold %.2f",
				verdict.ScoreDelta, identityDriftInconclusiveMax))
		verdict.Reasons = append(verdict.Reasons, degraded...)
	}
	return verdict
}
