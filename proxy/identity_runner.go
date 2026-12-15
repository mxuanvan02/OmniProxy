package proxy

import (
	"context"
	"strings"
	"time"

	"omniproxy/config"
	"omniproxy/logger"
)

// probeDispatcher is the narrow seam between the identity audit and the chat
// path. Injecting it keeps the audit testable without a live upstream, and it
// makes explicit that the audit uses exactly the same dispatch the real request
// path uses — an audit that took a shortcut through a different code path would
// be measuring the shortcut, not the model.
type probeDispatcher func(ctx context.Context, account *config.Account, payload *KiroPayload, cb *KiroStreamCallback) error

// runIdentityProbes executes every probe against one account and returns the
// scored outcomes.
//
// A probe that fails is recorded with score 0 and its error as the reason rather
// than aborting the run: an account that cannot answer the state-trace probe at
// all is itself the finding, and dropping the whole run would hide it.
//
// Cost note: this spends real tokens — one request per probe per model, up to
// identityProbeMaxTokens each. It is operator-initiated only, never scheduled.
func runIdentityProbes(ctx context.Context, account *config.Account, model string, dispatch probeDispatcher) []identityProbeOut {
	thinkingCfg := config.GetThinkingConfig()
	actualModel, _ := ParseModelAndThinking(model, thinkingCfg.Suffix)

	out := make([]identityProbeOut, 0, len(identityProbes()))
	for _, probe := range identityProbes() {
		if ctx.Err() != nil {
			logger.Warnf("[IDENTITY] audit cancelled before probe %s", probe.ID)
			break
		}

		start := time.Now()
		var content strings.Builder
		var inTok, outTok int

		cb := &KiroStreamCallback{
			OnText: func(text string, isThinking bool) {
				// Reasoning narration is not the answer. The SVG probe in
				// particular can echo markup mid-thought, and folding that into
				// the answer would let extractSVG pick the wrong fragment.
				if isThinking {
					return
				}
				content.WriteString(text)
			},
			OnToolUse:      func(_ KiroToolUse) {},
			OnComplete:     func(in, o int) { inTok, outTok = in, o },
			OnStopReason:   func(_ string) {},
			OnError:        func(_ error) {},
			OnCredits:      func(_ float64) {},
			OnContextUsage: func(_ float64) {},
			OnOutput:       func() {},
			HasOutput:      func() bool { return content.Len() > 0 },
			OnReset:        func() { content.Reset() },
		}

		openaiReq := &OpenAIRequest{
			Model:     actualModel,
			Messages:  []OpenAIMessage{{Role: "user", Content: probe.Prompt}},
			MaxTokens: probe.MaxTokens,
			Stream:    false,
		}
		payload := buildSVGTestPayload(openaiReq, actualModel)
		if probe.Temperature == 0 && payload.InferenceConfig != nil {
			payload.InferenceConfig.Temperature = 0
			payload.InferenceConfig.HasTemperature = true
		}

		result := identityProbeOut{
			ProbeID:      probe.ID,
			MaxScore:     identityProbeMaxScore,
			OutputChars:  content.Len(),
			PromptTokens: 0,
			OutputTokens: 0,
		}

		if err := dispatch(ctx, account, payload, cb); err != nil {
			result.Score = 0
			result.LatencyMs = time.Since(start).Milliseconds()
			logger.Warnf("[IDENTITY] probe %s on %s failed: %v", probe.ID, accountLabel(account), err)
			out = append(out, result)
			continue
		}

		output := content.String()
		// No visible text plus the whole budget billed means the reply was cut
		// off inside hidden reasoning, so nothing was measured. Recording 0
		// would turn "did not fit in the budget" into "worse model", and an
		// audit against a healthy baseline would then report a downgrade that
		// never happened. Leaving the probe out sends compareIdentity down its
		// inconclusive path instead.
		if strings.TrimSpace(output) == "" && probe.MaxTokens > 0 && outTok >= probe.MaxTokens {
			logger.Warnf("[IDENTITY] probe %s on %s spent its whole %d-token budget without visible output; no measurement recorded",
				probe.ID, accountLabel(account), probe.MaxTokens)
			continue
		}
		score, _ := probe.Score(output)
		result.Score = score
		result.OutputChars = len(output)
		result.PromptTokens = inTok
		result.OutputTokens = outTok
		result.LatencyMs = time.Since(start).Milliseconds()
		out = append(out, result)
	}
	return out
}

// identityBaselineFrom turns a fresh probe run into a storable baseline.
func identityBaselineFrom(model, sourceAccount string, probes []identityProbeOut) *identityBaseline {
	return &identityBaseline{
		Model:         model,
		Family:        detectModelFamily(model),
		SourceAccount: sourceAccount,
		CapturedAt:    time.Now().Unix(),
		Probes:        probes,
	}
}
