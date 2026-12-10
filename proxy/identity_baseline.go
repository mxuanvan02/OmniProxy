package proxy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// identityBaseline is a frozen capability fingerprint for one model, captured
// from a source account the operator trusts. The audit path replays the same
// probes against a suspect account and compares — a model that silently serves
// a weaker sibling (Flash instead of Pro, Haiku instead of Opus) scores lower
// and the drift is surfaced.
//
// Only the probe scores and light metadata are stored, never prompt text or
// sample outputs, so a baseline is safe to keep alongside the config.
type identityBaseline struct {
	Model         string             `json:"model"`
	Family        string             `json:"family"`
	SourceAccount string             `json:"sourceAccount"`
	CapturedAt    int64              `json:"capturedAt"`
	Probes        []identityProbeOut `json:"probes"`
	Note          string             `json:"note,omitempty"`
}

// identityProbeOut is one probe's measurable outcome. Score is the rubric score
// (0..MaxScore); the token/latency fields are kept for observability and are
// deliberately NOT part of the drift comparison — a slower sibling is not
// necessarily a weaker model, and latency is too noisy to gate on.
type identityProbeOut struct {
	ProbeID      string `json:"probeId"`
	Score        int    `json:"score"`
	MaxScore     int    `json:"maxScore"`
	PromptTokens int    `json:"promptTokens"`
	OutputTokens int    `json:"outputTokens"`
	OutputChars  int    `json:"outputChars"`
	LatencyMs    int64  `json:"latencyMs"`
}

// safeModelFilePattern keeps a model id from becoming a path. Model ids are
// operator-supplied through the admin API, so they are untrusted input.
var safeModelFilePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// identityBaselineDir resolves the baseline directory. Kept behind a function
// so tests can redirect it via OMNIPROXY_DATA_DIR instead of writing into the
// real install.
func identityBaselineDir() string {
	base := os.Getenv("OMNIPROXY_DATA_DIR")
	if base == "" {
		base = "data"
	}
	return filepath.Join(base, "identity-baseline")
}

func safeIdentityModelID(model string) bool {
	return safeModelFilePattern.MatchString(strings.TrimSpace(model))
}

// saveIdentityBaseline writes one baseline atomically (temp + rename) with
// mode 0600. Atomicity matters because a crash mid-write must not leave a
// truncated baseline that the audit path then reads as authoritative.
func saveIdentityBaseline(b *identityBaseline) error {
	if b == nil || !safeIdentityModelID(b.Model) {
		return &baselineError{"unsafe model id"}
	}
	dir := identityBaselineDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "."+b.Model+".tmp")
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, b.Model+".json"))
}

// loadIdentityBaseline reads a baseline for model, returning nil (no error)
// when no baseline exists.
func loadIdentityBaseline(model string) (*identityBaseline, error) {
	if !safeIdentityModelID(model) {
		return nil, &baselineError{"unsafe model id"}
	}
	data, err := os.ReadFile(filepath.Join(identityBaselineDir(), model+".json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var b identityBaseline
	if err := json.Unmarshal(data, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

type baselineError struct{ msg string }

func (e *baselineError) Error() string { return "identity baseline: " + e.msg }
