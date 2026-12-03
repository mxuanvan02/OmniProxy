package proxy

// Cache modes. Each mode names a different wire mechanism, not a preference.
// Sending cache_control to OpenAI is ignored; sending prompt_cache_key to
// Anthropic is ignored. The mode is derived from the model family so the
// injector cannot drift into sending a field the upstream silently drops —
// a silent drop looks identical to a cache miss and hides the bug.
const (
	cacheModeNone           = "none"              // unknown family: touch nothing
	cacheModeBreakpoints    = "breakpoints"       // Anthropic cache_control blocks
	cacheModePromptCacheKey = "prompt_cache_key"  // OpenAI prompt_cache_key string
	cacheModePrefixAnchor   = "prefix_anchor"     // stable system prefix, no extra field
)

// cacheStrategy is the per-family plan the injector executes. It carries the
// family's documented limits so callers never hardcode a magic number at the
// call site.
type cacheStrategy struct {
	Mode string
	// MaxBreakpoints bounds how many cache_control blocks are attached.
	// Anthropic documents a hard limit of 4 per request; exceeding it is an
	// error rather than a silent truncation, so the cap must be respected.
	MaxBreakpoints int
	// MinCacheableTokens is the family's minimum prefix length before a cache
	// breakpoint has any effect. Below it the upstream caches nothing and
	// returns no error, so injecting a breakpoint there only inflates the
	// cache-create counters without ever producing a hit.
	MinCacheableTokens int
}

// cacheStrategyForFamily resolves the strategy for one family. An unrecognised
// family resolves to cacheModeNone on purpose: guessing a protocol for an
// unknown model is how a caching feature starts returning 400s for a model
// nobody tested.
func cacheStrategyForFamily(family string) cacheStrategy {
	switch family {
	case familyAnthropic:
		return cacheStrategy{
			Mode:               cacheModeBreakpoints,
			MaxBreakpoints:     4,
			MinCacheableTokens: 1024,
		}
	case familyOpenAI:
		return cacheStrategy{
			Mode:               cacheModePromptCacheKey,
			MinCacheableTokens: 1024,
		}
	case familyKimi, familyDeepSeek, familyGemini,
		familyZhipu, familyQwen, familyMiniMax, familyXAI:
		// These families key their cache off the static prefix itself; there is
		// no documented request field to attach. Injecting one would be an
		// unknown parameter on the wire.
		return cacheStrategy{
			Mode:               cacheModePrefixAnchor,
			MinCacheableTokens: 1024,
		}
	default:
		return cacheStrategy{Mode: cacheModeNone}
	}
}
