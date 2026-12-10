package proxy

// applyExternalCacheForCallSite is what the external OpenAI call site actually
// calls. It owns the legacy/family-aware branch so the decision lives in one
// place instead of being duplicated at each call site.
//
// Two paths exist because the family-aware behaviour is a behaviour change, not
// a bug fix. Installs that already enable cacheControlPassthrough get the old
// fixed Anthropic-style breakpoints on every family until an operator turns
// promptCacheFamilyAware on; only then does the model's family decide the
// protocol. Keeping the old path byte-identical means an upgrade cannot alter
// traffic to an upstream nobody re-tested.
//
// Both switches arrive as parameters rather than being read from config here.
// That keeps the function pure: a test can exercise every branch without
// initialising the global config, which config.SetBoolSetting silently ignores
// when cfg is nil.
//
// enabled is the resolved per-account/global passthrough switch. Returns the
// prompt_cache_key to place on the request body, or "" when the family takes
// none or caching is off.
func applyExternalCacheForCallSite(msgs []map[string]interface{}, model string, enabled, familyAware bool) string {
	if !enabled || len(msgs) == 0 {
		return ""
	}
	if !familyAware {
		// Legacy: family-blind Anthropic-style breakpoints, as before.
		applyExternalCacheControl(msgs)
		return ""
	}
	return applyExternalCacheForMessages(msgs, model, true, estimateMessagesTokens(msgs))
}

// applyExternalCacheForMessages is the entry point for callers that already
// hold a []map[string]interface{} — which is every internal call site
// (external_openai.go:407 builds msgs as exactly that type).
//
// It exists separately from applyExternalCacheForBody because the two shapes are
// not interchangeable: body["messages"] is []interface{} after json.Unmarshal,
// while the internal builders append map[string]interface{} values directly. A
// helper that only understood one shape would pass its own tests and silently
// do nothing on the other path, which is the worst failure mode for a caching
// feature — no error, no effect.
//
// Returns the prompt_cache_key the caller must place on the request body, or ""
// when the family takes none.
func applyExternalCacheForMessages(msgs []map[string]interface{}, model string, enabled bool, estimatedTokens int) string {
	if !enabled || len(msgs) == 0 {
		return ""
	}
	strategy := cacheStrategyForFamily(detectModelFamily(model))
	if strategy.Mode == cacheModeNone {
		return ""
	}
	return applyCacheStrategy(msgs, strategy, estimatedTokens)
}

// applyExternalCacheForBody is the body-level entry point for the external
// OpenAI-compatible path.
//
// It exists so the call site does not have to know which cache protocol the
// model's family speaks: it reads the model out of the body, resolves the
// family, and applies that family's strategy. A caller that had to pick the
// protocol itself would eventually pick wrong for one family, and the mistake
// is invisible — the upstream ignores an unknown field instead of rejecting it,
// so the only symptom is a cache that never hits.
//
// enabled is the resolved global/per-account switch, passed in rather than read
// here so the caller's existing precedence rules stay authoritative.
// estimatedTokens gates injection: below a family's documented minimum the
// upstream caches nothing and returns no error, so a breakpoint or key there is
// pure noise in the cache statistics.
func applyExternalCacheForBody(body map[string]interface{}, enabled bool, estimatedTokens int) {
	if !enabled || body == nil {
		return
	}
	model, _ := body["model"].(string)
	strategy := cacheStrategyForFamily(detectModelFamily(model))
	if strategy.Mode == cacheModeNone {
		return
	}

	msgs := bodyMessages(body)
	if len(msgs) == 0 {
		return
	}

	if key := applyCacheStrategy(msgs, strategy, estimatedTokens); key != "" {
		body["prompt_cache_key"] = key
	}
}

// bodyMessages normalises body["messages"] into the map form the injector
// mutates.
//
// After json.Unmarshal the field is []interface{} holding map[string]interface{}
// values. Those maps are the same objects the marshaller will serialise, so
// mutating them in place changes the outgoing request — no copy-back needed.
// Entries of an unexpected shape are skipped rather than failing the request: a
// malformed message is the caller's problem to report, not something a cache
// optimisation should turn into a 500.
func bodyMessages(body map[string]interface{}) []map[string]interface{} {
	raw, ok := body["messages"].([]interface{})
	if !ok {
		return nil
	}
	out := make([]map[string]interface{}, 0, len(raw))
	for _, m := range raw {
		if mm, ok := m.(map[string]interface{}); ok {
			out = append(out, mm)
		}
	}
	return out
}

// estimateMessagesTokens gives a rough token count for a normalised message
// list, used only to decide whether a prefix is long enough to be worth
// caching.
//
// It delegates to the same estimator the request paths use so the threshold
// decision agrees with the token numbers reported in usage. An approximation is
// acceptable here because the gate is coarse (is this prefix ~1000 tokens or
// ~50?) and being slightly off only shifts the boundary, it does not corrupt
// the cache key.
func estimateMessagesTokens(msgs []map[string]interface{}) int {
	total := 0
	for _, m := range msgs {
		if content, ok := m["content"]; ok {
			total += estimateOpenAIContentTokens(content)
		}
	}
	return total
}
