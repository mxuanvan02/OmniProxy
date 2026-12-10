package proxy

import (
	"os"
	"path/filepath"
	"testing"
)

func baselineForTest(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("OMNIPROXY_DATA_DIR", dir)
	return dir
}

func sampleBaseline(model string) *identityBaseline {
	return &identityBaseline{
		Model:         model,
		Family:        detectModelFamily(model),
		SourceAccount: "acct-trusted",
		CapturedAt:    1767300000,
		Probes: []identityProbeOut{
			{ProbeID: "svg_compiler", Score: 70, MaxScore: 100, OutputChars: 1200, LatencyMs: 4200},
			{ProbeID: "constraint_sat", Score: 100, MaxScore: 100, OutputChars: 210, LatencyMs: 900},
			{ProbeID: "state_trace", Score: 100, MaxScore: 100, OutputChars: 40, LatencyMs: 700},
		},
	}
}

func TestIdentityBaselineRoundTrip(t *testing.T) {
	baselineForTest(t)
	in := sampleBaseline("claude-sonnet-5")

	if err := saveIdentityBaseline(in); err != nil {
		t.Fatalf("saveIdentityBaseline: %v", err)
	}
	out, err := loadIdentityBaseline("claude-sonnet-5")
	if err != nil {
		t.Fatalf("loadIdentityBaseline: %v", err)
	}
	if out == nil {
		t.Fatal("baseline missing after save")
	}
	if out.Model != in.Model || out.SourceAccount != in.SourceAccount {
		t.Errorf("round trip lost fields: model=%q source=%q", out.Model, out.SourceAccount)
	}
	if len(out.Probes) != 3 || out.Probes[0].ProbeID != "svg_compiler" {
		t.Errorf("probes did not survive: %+v", out.Probes)
	}
}

// Baselines hold capability evidence for a model. Mode 0600 because they carry
// per-account routing hints and the data directory may be readable by others.
func TestIdentityBaselineFileMode0600(t *testing.T) {
	baselineForTest(t)
	if err := saveIdentityBaseline(sampleBaseline("gpt-5.6-sol")); err != nil {
		t.Fatalf("saveIdentityBaseline: %v", err)
	}
	info, err := os.Stat(filepath.Join(identityBaselineDir(), "gpt-5.6-sol.json"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("file mode = %o, want 600", perm)
	}
}

func TestIdentityBaselineMissingFileIsNilNotError(t *testing.T) {
	baselineForTest(t)
	out, err := loadIdentityBaseline("never-captured-model")
	if err != nil {
		t.Fatalf("missing baseline returned error: %v", err)
	}
	if out != nil {
		t.Errorf("missing baseline returned %+v, want nil", out)
	}
}

// A model id with a slash must never become a path traversal. Model ids are
// operator-supplied through the admin API, so they are untrusted input.
func TestIdentityBaselineRejectsUnsafeModelID(t *testing.T) {
	baselineForTest(t)
	for _, model := range []string{"../etc/passwd", "a/b", "a\\b", "", "x y"} {
		if err := saveIdentityBaseline(sampleBaseline(model)); err == nil {
			t.Errorf("unsafe model id %q was accepted", model)
		}
	}
}

func TestIdentityBaselineAtomicWriteLeavesNoTemp(t *testing.T) {
	baselineForTest(t)
	if err := saveIdentityBaseline(sampleBaseline("glm-5.3")); err != nil {
		t.Fatalf("save: %v", err)
	}
	entries, err := os.ReadDir(identityBaselineDir())
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			t.Errorf("leftover non-json entry: %s", e.Name())
		}
	}
}
