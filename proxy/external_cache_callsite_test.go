package proxy

import (
	"strings"
	"testing"
)

func cacheMsgs(model string) []map[string]interface{} {
	return []map[string]interface{}{
		{"role": "system", "content": strings.Repeat("stable instruction ", 400)},
		{"role": "user", "content": "hi"},
	}
}

// With the family-aware switch off, the call site must behave exactly as it did
// before this feature existed: fixed Anthropic-style breakpoints on every
// family, no prompt_cache_key. An upgrade must not change behaviour until an
// operator opts in.
func TestCallSiteLegacyPathUnchangedWhenFlagOff(t *testing.T) {
	msgs := cacheMsgs("gpt-5.6-sol")

	key := applyExternalCacheForCallSite(msgs, "gpt-5.6-sol", true, false)
	if key != "" {
		t.Errorf("legacy path returned key %q, want empty", key)
	}
	// Legacy behaviour: cache_control is attached regardless of family.
	if _, ok := msgs[0]["cache_control"]; !ok {
		t.Error("legacy path must attach cache_control on the system message")
	}
}

// With the switch on, the family decides: GPT gets a key and no breakpoints.
func TestCallSiteFamilyAwarePathForGPT(t *testing.T) {
	msgs := cacheMsgs("gpt-5.6-sol")

	key := applyExternalCacheForCallSite(msgs, "gpt-5.6-sol", true, true)
	if key == "" {
		t.Fatal("family-aware path must return a prompt_cache_key for gpt")
	}
	for i, m := range msgs {
		if _, ok := m["cache_control"]; ok {
			t.Errorf("msg %d must not carry cache_control on gpt", i)
		}
	}
}

func TestCallSiteFamilyAwarePathForClaude(t *testing.T) {
	msgs := cacheMsgs("claude-sonnet-5")

	key := applyExternalCacheForCallSite(msgs, "claude-sonnet-5", true, true)
	if key != "" {
		t.Errorf("claude returned key %q, want empty", key)
	}
	if _, ok := msgs[0]["cache_control"]; !ok {
		t.Error("claude must carry cache_control")
	}
}

// The passthrough switch stays authoritative over both paths: with it off,
// nothing at all is injected.
func TestCallSiteRespectsPassthroughSwitch(t *testing.T) {
	for _, familyAware := range []bool{false, true} {
		msgs := cacheMsgs("claude-sonnet-5")
		if key := applyExternalCacheForCallSite(msgs, "claude-sonnet-5", false, familyAware); key != "" {
			t.Errorf("familyAware=%v: disabled returned key %q", familyAware, key)
		}
		for i, m := range msgs {
			if _, ok := m["cache_control"]; ok {
				t.Errorf("familyAware=%v: msg %d mutated while passthrough disabled", familyAware, i)
			}
		}
	}
}

// Empty input must be safe on both paths.
func TestCallSiteEmptyListSafe(t *testing.T) {
	for _, familyAware := range []bool{false, true} {
		if key := applyExternalCacheForCallSite(nil, "gpt-5.6-sol", true, familyAware); key != "" {
			t.Errorf("familyAware=%v: nil list returned key %q", familyAware, key)
		}
	}
}
