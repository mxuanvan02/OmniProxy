package proxy

import (
	"strconv"
	"testing"
)

// Probes are the measurement instrument, so their scoring must be exact and
// deterministic. A probe that scores a correct answer below full marks would
// report a healthy model as drifting, and an operator would learn to ignore the
// signal.

func TestScoreIdentityStateTraceExact(t *testing.T) {
	if score, reasons := scoreIdentityStateTrace("21"); score != 100 {
		t.Errorf("correct answer scored %d (%v), want 100", score, reasons)
	}
	if score, _ := scoreIdentityStateTrace(" 21\n"); score != 100 {
		t.Error("surrounding whitespace must not change the score")
	}
	for _, wrong := range []string{"", "14", "20", "22", "x = 21", "21 because 3*4=12"} {
		if score, _ := scoreIdentityStateTrace(wrong); score != 0 {
			t.Errorf("wrong answer %q scored %d, want 0", wrong, score)
		}
	}
}

// The expected value must match the arithmetic in the probe prompt. This test
// recomputes it from the prompt's own numbers so the two cannot drift apart —
// a mismatch would score every model 0 and make the audit useless.
func TestIdentityStateTracePromptMatchesExpectedAnswer(t *testing.T) {
	x := 3
	x *= 4 // 12
	x -= 5 // 7
	x *= 2 // 14
	x += 7 // 21

	if score, _ := scoreIdentityStateTrace(strconv.Itoa(x)); score != 100 {
		t.Fatalf("probe prompt arithmetic yields %d but the scorer rejects it", x)
	}
}

func TestScoreIdentityConstraintFullMarks(t *testing.T) {
	good := `{"items":[{"id":1,"value":10},{"id":2,"value":14},{"id":3,"value":18}],"total":42}`
	score, reasons := scoreIdentityConstraint(good)
	if score != 100 {
		t.Errorf("correct JSON scored %d (%v), want 100", score, reasons)
	}
}

func TestScoreIdentityConstraintPartialCredit(t *testing.T) {
	// Two items instead of three: structure is broken, so the score must land
	// well below a correct answer rather than rounding up.
	partial := `{"items":[{"id":1,"value":10},{"id":2,"value":14}],"total":24}`
	score, _ := scoreIdentityConstraint(partial)
	if score >= 100 {
		t.Errorf("malformed item count scored %d, want below 100", score)
	}
	if score < 0 || score > 100 {
		t.Errorf("score %d outside 0..100", score)
	}
}

func TestScoreIdentityConstraintInvalidJSON(t *testing.T) {
	for _, bad := range []string{"", "not json", "```json\n{}\n```", `{"items":`} {
		if score, _ := scoreIdentityConstraint(bad); score != 0 {
			t.Errorf("invalid input %q scored %d, want 0", bad, score)
		}
	}
}

// A wrong total must not score full marks even when the item list is right:
// arithmetic is the discriminating signal, and a model that miscounts is exactly
// the weaker sibling this audit is meant to catch.
func TestScoreIdentityConstraintWrongTotal(t *testing.T) {
	wrongTotal := `{"items":[{"id":1,"value":10},{"id":2,"value":14},{"id":3,"value":18}],"total":99}`
	score, _ := scoreIdentityConstraint(wrongTotal)
	if score == 100 {
		t.Error("wrong total scored 100")
	}
}

func TestIdentityProbesAreStableAndDistinct(t *testing.T) {
	probes := identityProbes()
	if len(probes) != 3 {
		t.Fatalf("expected 3 probes, got %d", len(probes))
	}
	seen := map[string]bool{}
	for _, p := range probes {
		if p.ID == "" {
			t.Error("probe with empty id")
		}
		if seen[p.ID] {
			t.Errorf("duplicate probe id %q", p.ID)
		}
		seen[p.ID] = true
		if p.Prompt == "" {
			t.Errorf("probe %q has no prompt", p.ID)
		}
		if p.MaxTokens <= 0 || p.MaxTokens > 4000 {
			t.Errorf("probe %q maxTokens %d outside a sane audit budget", p.ID, p.MaxTokens)
		}
		if p.Score == nil {
			t.Errorf("probe %q has no scorer", p.ID)
		}
	}
}

// Probes must be temperature 0: a capability fingerprint that varies run to run
// cannot be compared against a frozen baseline.
func TestIdentityProbesAreDeterministic(t *testing.T) {
	for _, p := range identityProbes() {
		if p.Temperature != 0 {
			t.Errorf("probe %q temperature %v, want 0", p.ID, p.Temperature)
		}
	}
}

// A probe budget must cover hidden reasoning, not just the visible answer. A
// reasoning model bills its thinking against max_tokens, so a budget sized to
// the answer alone returns empty content with completion_tokens == max_tokens —
// the scorer then reports a healthy model as wrong. This is the regression that
// made four models score 0/100 on state_trace at a 32-token cap.
func TestIdentityProbeBudgetsCoverReasoning(t *testing.T) {
	const minReasoningBudget = 256
	for _, p := range identityProbes() {
		if p.MaxTokens < minReasoningBudget {
			t.Errorf("probe %q maxTokens %d is below %d; a reasoning model would spend the whole budget on hidden thinking and return empty content",
				p.ID, p.MaxTokens, minReasoningBudget)
		}
	}
}

func TestIdentityProbeByID(t *testing.T) {
	if _, ok := identityProbeByID("state_trace"); !ok {
		t.Error("state_trace probe not found")
	}
	if _, ok := identityProbeByID("no-such-probe"); ok {
		t.Error("unknown probe id resolved")
	}
}

// The SVG probe pays for a whole drawing plus whatever the model thinks on the
// way to it, and both are billed against max_tokens. A measured answer alone ran
// to ~3.3k output tokens, so the shared 2000-token ceiling truncated the reply
// before any markup appeared -- and the scorer read that empty reply as 0/100.
func TestSVGProbeBudgetCoversItsOwnAnswer(t *testing.T) {
	probe, ok := identityProbeByID("svg_compiler")
	if !ok {
		t.Fatal("svg_compiler probe not found")
	}
	if probe.MaxTokens != identitySVGProbeMaxTokens {
		t.Errorf("svg_compiler maxTokens = %d, want %d", probe.MaxTokens, identitySVGProbeMaxTokens)
	}
	// A full answer was measured at ~3.3k output tokens, before any thinking.
	const measuredAnswerTokens = 3300
	if identitySVGProbeMaxTokens <= measuredAnswerTokens {
		t.Errorf("svg budget %d leaves no room above a measured answer (%d tokens)",
			identitySVGProbeMaxTokens, measuredAnswerTokens)
	}
}
