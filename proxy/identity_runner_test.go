package proxy

import (
	"context"
	"errors"
	"strings"
	"testing"

	"omniproxy/config"
)

// fakeDispatcher answers each probe with a canned reply keyed by a substring of
// the probe prompt, so the runner's scoring and bookkeeping can be tested
// without a live upstream.
func fakeDispatcher(replies map[string]string, failOn string) probeDispatcher {
	return func(_ context.Context, _ *config.Account, payload *KiroPayload, cb *KiroStreamCallback) error {
		prompt := ""
		if payload != nil {
			prompt = payload.ConversationState.CurrentMessage.UserInputMessage.Content
		}
		lowerPrompt := strings.ToLower(prompt)
		for key, reply := range replies {
			if !strings.Contains(lowerPrompt, strings.ToLower(key)) {
				continue
			}
			if failOn == key {
				return errors.New("upstream refused")
			}
			if cb.OnText != nil {
				cb.OnText(reply, false)
			}
			if cb.OnComplete != nil {
				cb.OnComplete(10, 20)
			}
			return nil
		}
		return errors.New("no canned reply for prompt")
	}
}

func TestRunIdentityProbesScoresAllThree(t *testing.T) {
	dispatch := fakeDispatcher(map[string]string{
		"bồ nông":          `<svg viewBox="0 0 10 10"><animate attributeName="x" dur="1s"/><animate attributeName="y" dur="1s"/></svg>`,
		"return only json": `{"items":[{"id":1,"value":10},{"id":2,"value":14},{"id":3,"value":18}],"total":42}`,
		"start with x=3":   "21",
	}, "")

	got := runIdentityProbes(context.Background(), &config.Account{ID: "acct-1"}, "gpt-5.6-sol", dispatch)
	if len(got) != 3 {
		t.Fatalf("ran %d probes, want 3", len(got))
	}

	byID := map[string]identityProbeOut{}
	for _, r := range got {
		byID[r.ProbeID] = r
		if r.MaxScore != identityProbeMaxScore {
			t.Errorf("%s maxScore = %d, want %d", r.ProbeID, r.MaxScore, identityProbeMaxScore)
		}
		if r.OutputChars == 0 {
			t.Errorf("%s produced no output — the canned reply key did not match the prompt", r.ProbeID)
		}
	}
	if byID["state_trace"].Score != 100 {
		t.Errorf("state_trace score = %d, want 100", byID["state_trace"].Score)
	}
	if byID["constraint_sat"].Score != 100 {
		t.Errorf("constraint_sat score = %d, want 100", byID["constraint_sat"].Score)
	}
	// The SVG rubric is stricter than the other two, so it is checked for a
	// non-zero score rather than full marks: the point is that the runner
	// actually routed a reply through the SVG scorer.
	if byID["svg_compiler"].Score == 0 {
		t.Error("svg_compiler scored 0 with a valid SVG reply")
	}
}

// A failing probe must be recorded as score 0 and must not abort the run: an
// account that cannot answer at all is the finding, and dropping the other
// probes would hide the rest of the picture.
func TestRunIdentityProbesRecordsFailureAndContinues(t *testing.T) {
	dispatch := fakeDispatcher(map[string]string{
		"bồ nông":          `<svg viewBox="0 0 10 10"><animate attributeName="x" dur="1s"/></svg>`,
		"return only json": `{"items":[{"id":1,"value":10},{"id":2,"value":14},{"id":3,"value":18}],"total":42}`,
		"start with x=3":   "21",
	}, "start with x=3")

	got := runIdentityProbes(context.Background(), &config.Account{ID: "acct-1"}, "claude-sonnet-5", dispatch)
	if len(got) != 3 {
		t.Fatalf("ran %d probes, want 3 (failure must not abort)", len(got))
	}
	for _, r := range got {
		if r.ProbeID == "state_trace" && r.Score != 0 {
			t.Errorf("failed probe scored %d, want 0", r.Score)
		}
	}
}

// A cancelled context must stop the run instead of spending the remaining
// tokens: the audit is operator-initiated and must be interruptible.
func TestRunIdentityProbesStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	got := runIdentityProbes(ctx, &config.Account{ID: "acct-1"}, "gpt-5.6-sol",
		func(_ context.Context, _ *config.Account, _ *KiroPayload, _ *KiroStreamCallback) error {
			t.Error("dispatch must not be called after cancel")
			return nil
		})
	if len(got) != 0 {
		t.Errorf("ran %d probes after cancel, want 0", len(got))
	}
}

func TestIdentityBaselineFromCarriesMetadata(t *testing.T) {
	probes := []identityProbeOut{{ProbeID: "state_trace", Score: 100, MaxScore: 100}}
	b := identityBaselineFrom("claude-opus-4-6", "acct-trusted", probes)

	if b.Model != "claude-opus-4-6" {
		t.Errorf("Model = %q", b.Model)
	}
	if b.Family != familyAnthropic {
		t.Errorf("Family = %q, want %q", b.Family, familyAnthropic)
	}
	if b.SourceAccount != "acct-trusted" {
		t.Errorf("SourceAccount = %q", b.SourceAccount)
	}
	if b.CapturedAt == 0 {
		t.Error("CapturedAt not set")
	}
	if len(b.Probes) != 1 {
		t.Errorf("probes not carried: %+v", b.Probes)
	}
}

// A probe whose entire budget went to hidden reasoning produced no visible text
// at all. Recording that as 0/100 would turn "not measured" into "worse model":
// an audit against a baseline captured from a healthy account would report a
// downgrade that never happened. The probe must be left out so the comparison
// falls to its inconclusive path.
func TestRunIdentityProbesOmitsTruncatedProbe(t *testing.T) {
	dispatch := func(_ context.Context, _ *config.Account, payload *KiroPayload, cb *KiroStreamCallback) error {
		prompt := ""
		if payload != nil {
			prompt = strings.ToLower(payload.ConversationState.CurrentMessage.UserInputMessage.Content)
		}
		switch {
		case strings.Contains(prompt, "bồ nông"):
			// No OnText at all: the whole ceiling was spent on thinking.
			if cb.OnComplete != nil {
				cb.OnComplete(114, identitySVGProbeMaxTokens)
			}
		case strings.Contains(prompt, "return only json"):
			if cb.OnText != nil {
				cb.OnText(`{"items":[{"id":1,"value":10},{"id":2,"value":14},{"id":3,"value":18}],"total":42}`, false)
			}
			if cb.OnComplete != nil {
				cb.OnComplete(104, 83)
			}
		default:
			if cb.OnText != nil {
				cb.OnText("21", false)
			}
			if cb.OnComplete != nil {
				cb.OnComplete(67, 28)
			}
		}
		return nil
	}

	got := runIdentityProbes(context.Background(), &config.Account{ID: "acct-1"}, "qwen4-max", dispatch)
	for _, r := range got {
		if r.ProbeID == "svg_compiler" {
			t.Fatalf("truncated svg probe recorded as %d/%d — it must not be scored", r.Score, r.MaxScore)
		}
	}
	if len(got) != 2 {
		t.Fatalf("recorded %d probes, want 2 (svg omitted)", len(got))
	}
}

// Control: an empty answer that did not exhaust the budget is a real zero --
// the model simply answered nothing, and hiding that would be its own error.
func TestRunIdentityProbesScoresEmptyAnswerBelowBudget(t *testing.T) {
	dispatch := func(_ context.Context, _ *config.Account, payload *KiroPayload, cb *KiroStreamCallback) error {
		prompt := ""
		if payload != nil {
			prompt = strings.ToLower(payload.ConversationState.CurrentMessage.UserInputMessage.Content)
		}
		if strings.Contains(prompt, "bồ nông") {
			if cb.OnComplete != nil {
				cb.OnComplete(114, 5) // finished early, still produced nothing
			}
			return nil
		}
		if cb.OnText != nil {
			cb.OnText("21", false)
		}
		if cb.OnComplete != nil {
			cb.OnComplete(10, 2)
		}
		return nil
	}

	got := runIdentityProbes(context.Background(), &config.Account{ID: "acct-1"}, "qwen4-max", dispatch)
	found := false
	for _, r := range got {
		if r.ProbeID == "svg_compiler" {
			found = true
			if r.Score != 0 {
				t.Errorf("empty answer scored %d, want 0", r.Score)
			}
		}
	}
	if !found {
		t.Error("svg probe dropped although it never exhausted its budget")
	}
}
