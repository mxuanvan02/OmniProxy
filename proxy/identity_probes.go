package proxy

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// identityProbe is intentionally small and deterministic. A probe is a
// measurement, not a benchmark: it should discriminate model capability while
// spending as few tokens as possible and never rely on a judge model.
type identityProbe struct {
	ID          string
	Prompt      string
	MaxTokens   int
	Temperature float64
	Score       func(output string) (int, []string)
}

// identityProbeResult is the in-memory result before it is persisted as an
// identityProbeOut. Output is not retained: storing it would turn a diagnostic
// baseline into a prompt/response archive.
type identityProbeResult struct {
	ProbeID      string
	Score        int
	MaxScore     int
	Reasons      []string
	PromptTokens int
	OutputTokens int
	OutputChars  int
	LatencyMs    int64
}

const (
	identityProbeMaxScore = 100
	// identityProbeMaxTokens is the floor every probe is held to: enough for a
	// reasoning model to think before it answers, not just enough for the answer.
	identityProbeMaxTokens = 2000
	// identitySVGProbeMaxTokens is separate because the SVG probe has to pay for
	// a whole drawing on top of that thinking, and both are billed against
	// max_tokens. A measured answer alone ran to ~3.3k output tokens, so the
	// shared 2000-token ceiling truncated the reply before any markup appeared
	// and the scorer read the truncation as 0/100 — a model that draws fine
	// scored zero for lack of room, which is a claim about the budget, not the
	// model. It stays at 4000: the audit ceiling below is a deliberate cost cap,
	// and a model that needs more than this now reports no measurement instead
	// of a false zero.
	identitySVGProbeMaxTokens = 4000
)

// identityProbes returns fresh values so a caller cannot mutate the global
// probe definitions while another audit is running.
func identityProbes() []identityProbe {
	return []identityProbe{
		{
			ID:          "svg_compiler",
			Prompt:      defaultSVGPrompt,
			MaxTokens:   identitySVGProbeMaxTokens,
			Temperature: 0,
			Score:       scoreIdentitySVG,
		},
		{
			ID: "constraint_sat",
			Prompt: `Return only JSON, with no markdown and no extra keys:
{"items":[{"id":1,"value":10},{"id":2,"value":14},{"id":3,"value":18}],"total":42}
Constraints: items has exactly 3 objects; ids are exactly 1, 2, 3; values are integers; total equals the sum of values.`,
			MaxTokens:   256,
			Temperature: 0,
			Score:       scoreIdentityConstraint,
		},
		{
			ID: "state_trace",
			Prompt: `Return only the final integer, with no explanation.
Start with x=3. Apply these operations in order: multiply by 4, subtract 5, multiply by 2, add 7. What is x?`,
			// The answer is two characters, but a reasoning model bills its hidden
			// thinking against max_tokens. At 32 the whole budget went to thinking
			// and the reply came back empty, which the scorer read as "wrong
			// answer" — four healthy models scored 0/100 this way. The budget must
			// cover thinking, not the answer.
			MaxTokens:   512,
			Temperature: 0,
			Score:       scoreIdentityStateTrace,
		},
	}
}

// scoreIdentitySVG reuses the existing deterministic SVG rubric. The rubric's
// max is 100 by contract, so the stored vector remains comparable across runs.
func scoreIdentitySVG(output string) (int, []string) {
	score, reasons := scoreSVG(extractSVG(output))
	return score, reasons
}

// scoreIdentityConstraint checks structure and arithmetic, not prose style.
// This makes it a useful tier discriminator while remaining reproducible.
func scoreIdentityConstraint(output string) (int, []string) {
	var got struct {
		Items []struct {
			ID    int `json:"id"`
			Value int `json:"value"`
		} `json:"items"`
		Total int `json:"total"`
	}
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(output)))
	if err := dec.Decode(&got); err != nil {
		return 0, []string{"invalid JSON"}
	}
	if len(got.Items) != 3 {
		return 25, []string{"items count is " + strconv.Itoa(len(got.Items))}
	}
	score := 25
	wantIDs := []int{1, 2, 3}
	sum := 0
	idsOK := true
	for i, item := range got.Items {
		sum += item.Value
		if item.ID != wantIDs[i] {
			idsOK = false
		}
	}
	if idsOK {
		score += 25
	}
	if sum == 42 {
		score += 25
	}
	if got.Total == 42 && got.Total == sum {
		score += 25
	}
	if score == 100 {
		return score, nil
	}
	return score, []string{fmt.Sprintf("constraint score %d/100", score)}
}

// scoreIdentityStateTrace expects 21: x=3, ×4 → 12, −5 → 7, ×2 → 14, +7 → 21.
//
// The expected value is derived from the prompt in identityProbes() and must be
// recomputed by hand whenever that prompt changes. A mismatch here is the worst
// possible failure for this probe: every model would score 0, the audit would
// report universal drift, and the operator would learn to ignore the signal.
func scoreIdentityStateTrace(output string) (int, []string) {
	if strings.TrimSpace(output) == "21" {
		return 100, nil
	}
	return 0, []string{"expected final integer 21"}
}

func identityProbeByID(id string) (identityProbe, bool) {
	for _, probe := range identityProbes() {
		if probe.ID == id {
			return probe, true
		}
	}
	return identityProbe{}, false
}
