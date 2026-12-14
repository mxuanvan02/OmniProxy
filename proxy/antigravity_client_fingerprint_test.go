package proxy

import (
	"net/http"
	"strings"
	"testing"
)

// M229: the upstream fingerprints the client, so a request must look like one
// product. Mixing an Antigravity User-Agent with a Cloud Shell Editor API client
// — or letting a sibling provider's headers ride along — is a chimera that reads
// as a proxy and is a plausible ban trigger.

// TestAntigravityUserAgentPinsBSLParityVersion pins the client version. The UA
// is a fingerprint, so a stale build reads as an old client; this asserts the
// literal rather than the constant so a parity bump cannot go unnoticed.
func TestAntigravityUserAgentPinsBSLParityVersion(t *testing.T) {
	req, err := http.NewRequest("POST", "https://cloudcode-pa.googleapis.com/v1internal:generateContent", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	setAntigravityHeaders(req, "tok")

	if got := req.Header.Get("User-Agent"); !strings.Contains(got, "antigravity/2.33.0") {
		t.Fatalf("User-Agent = %q, want it to carry the antigravity/2.33.0 client", got)
	}
}

// TestAntigravityHeadersCarryNoForeignClientFamily rejects any header that
// describes a different client than the User-Agent claims.
func TestAntigravityHeadersCarryNoForeignClientFamily(t *testing.T) {
	req, err := http.NewRequest("POST", "https://cloudcode-pa.googleapis.com/v1internal:generateContent", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	setAntigravityHeaders(req, "tok")

	ua := req.Header.Get("User-Agent")

	// An API-client string naming another product is the chimera this guards.
	if got := req.Header.Get("X-Goog-Api-Client"); got != "" {
		t.Fatalf("X-Goog-Api-Client = %q, want unset so the request presents one client", got)
	}
	// Gemini CLI markers must not appear behind an Antigravity User-Agent.
	if strings.Contains(ua, "gl-node") || strings.Contains(ua, "gemini-cli") {
		t.Fatalf("User-Agent = %q, want no Gemini CLI marker", ua)
	}
	// The CLI session header belongs to the Claude Code client.
	if got := req.Header.Get("X-Claude-Code-Session-Id"); got != "" {
		t.Fatalf("X-Claude-Code-Session-Id leaked into an Antigravity request: %q", got)
	}
}

// TestAntigravityHeadersScrubForeignFamilyHeaders starts from a request that
// already carries sibling-provider and proxy headers, which is what happens when
// a shared client builder or a passthrough path seeds the request.
func TestAntigravityHeadersScrubForeignFamilyHeaders(t *testing.T) {
	req, err := http.NewRequest("POST", "https://cloudcode-pa.googleapis.com/v1internal:generateContent", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	foreign := []string{
		"Anthropic-Version",
		"Anthropic-Beta",
		"X-Stainless-Lang",
		"X-Stainless-Package-Version",
		"X-Claude-Code-Session-Id",
		"X-App",
		"X-Request-Source",
		"X-Forwarded-For",
		"X-Real-Ip",
		"Via",
		"Forwarded",
		"X-Goog-Api-Client",
	}
	for _, h := range foreign {
		req.Header.Set(h, "leaked")
	}

	setAntigravityHeaders(req, "tok")

	for _, h := range foreign {
		if got := req.Header.Get(h); got != "" {
			t.Errorf("%s = %q, want it removed from an Antigravity request", h, got)
		}
	}
	// The contract headers must survive the scrub.
	if got := req.Header.Get("Authorization"); got != "Bearer tok" {
		t.Errorf("Authorization = %q, want Bearer tok", got)
	}
	if req.Header.Get("Client-Metadata") == "" {
		t.Error("Client-Metadata was removed; the API misroutes calls without it")
	}
}
