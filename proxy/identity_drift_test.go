package proxy

import "testing"

// Drift thresholds decide whether an operator gets paged. They are constants
// with names rather than magic numbers at the comparison site, because the
// wrong threshold turns a useful diagnostic into noise nobody reads.

func TestIdentityDriftThresholdsOrdered(t *testing.T) {
	if identityDriftMatchMax <= 0 {
		t.Error("match threshold must be positive: small scoring noise is normal")
	}
	if identityDriftInconclusiveMax <= identityDriftMatchMax {
		t.Error("inconclusive ceiling must exceed the match ceiling")
	}
	if identityDriftInconclusiveMax >= 1 {
		t.Error("inconclusive ceiling must be below 1, or nothing is ever drift")
	}
}

// A baseline compared against itself must report zero drift. Anything else
// means the comparison is measuring something other than the model.
func TestCompareIdentityBaselineAgainstItselfIsMatch(t *testing.T) {
	b := sampleBaseline("claude-sonnet-5")
	verdict := compareIdentity(b, "acct-suspect", b.Probes)

	if verdict.Verdict != identityVerdictMatch {
		t.Errorf("self comparison = %q, want %q", verdict.Verdict, identityVerdictMatch)
	}
	if verdict.ScoreDelta != 0 {
		t.Errorf("self comparison delta = %v, want 0", verdict.ScoreDelta)
	}
}

// A suspect that loses most of its capability score is the case this feature
// exists for: a flagship model silently replaced by a weaker sibling.
func TestCompareIdentityDetectsWeakSibling(t *testing.T) {
	b := sampleBaseline("claude-opus-4-6")
	suspect := []identityProbeOut{
		{ProbeID: "svg_compiler", Score: 20, MaxScore: 100},
		{ProbeID: "constraint_sat", Score: 25, MaxScore: 100},
		{ProbeID: "state_trace", Score: 0, MaxScore: 100},
	}

	verdict := compareIdentity(b, "acct-suspect", suspect)
	if verdict.Verdict != identityVerdictDrift {
		t.Errorf("weak sibling = %q, want %q (delta %v)", verdict.Verdict, identityVerdictDrift, verdict.ScoreDelta)
	}
	if len(verdict.Reasons) == 0 {
		t.Error("drift verdict must carry reasons")
	}
}

// A suspect scoring a little lower must NOT be called drift: ordinary sampling
// variance on a creative probe like SVG is larger than zero.
func TestCompareIdentitySmallDropIsMatch(t *testing.T) {
	b := sampleBaseline("gpt-5.6-sol")
	suspect := make([]identityProbeOut, 0, len(b.Probes))
	for _, p := range b.Probes {
		q := p
		q.Score = p.Score - 5 // well inside the noise band
		suspect = append(suspect, q)
	}

	verdict := compareIdentity(b, "acct-suspect", suspect)
	if verdict.Verdict != identityVerdictMatch {
		t.Errorf("small drop = %q, want %q (delta %v)", verdict.Verdict, identityVerdictMatch, verdict.ScoreDelta)
	}
}

// Missing probes mean the comparison has no evidence for that dimension. The
// honest answer is "inconclusive", never "match" — silently treating an absent
// measurement as agreement is how a downgrade slips through.
func TestCompareIdentityMissingProbeIsInconclusive(t *testing.T) {
	b := sampleBaseline("glm-5.3")
	suspect := []identityProbeOut{
		{ProbeID: "state_trace", Score: 100, MaxScore: 100},
	}

	verdict := compareIdentity(b, "acct-suspect", suspect)
	if verdict.Verdict != identityVerdictInconclusive {
		t.Errorf("missing probes = %q, want %q", verdict.Verdict, identityVerdictInconclusive)
	}
}

func TestCompareIdentityNoBaselineIsInconclusive(t *testing.T) {
	verdict := compareIdentity(nil, "acct-suspect", sampleBaseline("gpt-5.6-sol").Probes)
	if verdict.Verdict != identityVerdictInconclusive {
		t.Errorf("nil baseline = %q, want %q", verdict.Verdict, identityVerdictInconclusive)
	}
}

func TestCompareIdentityNoSuspectProbesIsInconclusive(t *testing.T) {
	b := sampleBaseline("kimi-k3")
	verdict := compareIdentity(b, "acct-suspect", nil)
	if verdict.Verdict != identityVerdictInconclusive {
		t.Errorf("no suspect probes = %q, want %q", verdict.Verdict, identityVerdictInconclusive)
	}
}

// A suspect that scores HIGHER must not be reported as drift. The audit asks
// "is this weaker than the baseline", not "is this different".
func TestCompareIdentityBetterThanBaselineIsMatch(t *testing.T) {
	b := sampleBaseline("deepseek-v4-pro")
	suspect := make([]identityProbeOut, 0, len(b.Probes))
	for _, p := range b.Probes {
		q := p
		q.Score = p.MaxScore
		suspect = append(suspect, q)
	}

	verdict := compareIdentity(b, "acct-suspect", suspect)
	if verdict.Verdict == identityVerdictDrift {
		t.Errorf("scoring above baseline reported as drift (delta %v)", verdict.ScoreDelta)
	}
}

func TestCompareIdentityCarriesModelAndAccounts(t *testing.T) {
	b := sampleBaseline("qwen3.8-max")
	verdict := compareIdentity(b, "acct-suspect", b.Probes)

	if verdict.Model != "qwen3.8-max" {
		t.Errorf("Model = %q", verdict.Model)
	}
	if verdict.BaselineAccount != "acct-trusted" {
		t.Errorf("BaselineAccount = %q", verdict.BaselineAccount)
	}
	if verdict.SuspectAccount != "acct-suspect" {
		t.Errorf("SuspectAccount = %q", verdict.SuspectAccount)
	}
}

// A baseline recorded with zero maxScore is corrupt data, not evidence of a
// perfect match: dividing by it would panic or silently produce infinity.
func TestCompareIdentityZeroMaxScoreDoesNotPanic(t *testing.T) {
	b := &identityBaseline{
		Model:         "corrupt",
		SourceAccount: "acct-a",
		Probes:        []identityProbeOut{{ProbeID: "state_trace", Score: 0, MaxScore: 0}},
	}
	suspect := []identityProbeOut{{ProbeID: "state_trace", Score: 0, MaxScore: 0}}

	verdict := compareIdentity(b, "acct-b", suspect)
	if verdict.Verdict != identityVerdictInconclusive {
		t.Errorf("zero maxScore = %q, want %q", verdict.Verdict, identityVerdictInconclusive)
	}
}
