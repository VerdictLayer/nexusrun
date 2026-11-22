package fleet

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/verdictlayer/nexusrun/internal/manifest"
	"github.com/verdictlayer/nexusrun/internal/unit"
)

const mb = 1024 * 1024

func candidateUnit(sizes ...int64) (*manifest.Manifest, ocispec.Manifest) {
	mod := manifest.Model{ID: "main", Context: 4096}
	om := ocispec.Manifest{Annotations: map[string]string{unit.AnnotationSealed: "true"}}
	for i, size := range sizes {
		src := fmt.Sprintf("ollama:model-%d", i)
		mod.Candidates = append(mod.Candidates, manifest.Candidate{Source: src})
		om.Layers = append(om.Layers, ocispec.Descriptor{
			MediaType: unit.MediaTypeModelGGUF, Size: size,
			Digest:      digest.FromString(src),
			Annotations: map[string]string{unit.AnnotationModelID: fmt.Sprintf("main.%d", i), unit.AnnotationModelSource: src},
		})
	}
	m := &manifest.Manifest{Models: []manifest.Model{mod}}
	m.Entrypoint.Type = "chat"
	return m, om
}

func TestReleaseModelsAcceptsOneSealedLayerPerCandidate(t *testing.T) {
	m, om := candidateUnit(100*mb, 200*mb)
	mod, choices, err := releaseModels(m, om)
	if err != nil || !mod.Auto() || len(choices) != 2 || choices[1].Source != "ollama:model-1" || choices[1].Context != 4096 {
		t.Fatalf("%v %+v", err, choices)
	}

	m, om = candidateUnit(100*mb, 200*mb)
	om.Layers = om.Layers[:1]
	if _, _, err = releaseModels(m, om); err == nil {
		t.Fatal("accepted a candidate without a sealed layer")
	}

	m, om = candidateUnit(100*mb, 200*mb)
	om.Layers[1].Annotations[unit.AnnotationModelSource] = "ollama:something-else"
	if _, _, err = releaseModels(m, om); err == nil {
		t.Fatal("accepted a layer sealed from a different model than the candidate names")
	}

	m, om = candidateUnit(make([]int64, maxCandidates+1)...)
	if _, _, err = releaseModels(m, om); err == nil {
		t.Fatal("accepted more candidates than a signed statement can carry")
	}
}

// Everything decidable without weights is decided before downloading them.
func TestPlanSelectionSkipsBeforeDownloading(t *testing.T) {
	m, om := candidateUnit(500*mb, 2000*mb, 6000*mb, 800*mb)
	m.Models[0].Candidates[3].Context = 2048
	m.Models[0].Requirements = &manifest.Requirements{MinContext: 4096, MaxSizeMB: 5000}
	mod, choices, err := releaseModels(m, om)
	if err != nil {
		t.Fatal(err)
	}
	sel, keep := planSelection(mod, choices, 2048)
	want := []struct{ status, reason string }{
		{"", ""},                          // 500 MB fits 2 GB
		{CandidateSkipped, ReasonMemory},  // 2000 MB plus headroom does not
		{CandidateSkipped, ReasonSize},    // above max_size_mb
		{CandidateSkipped, ReasonContext}, // 2048 < min_context
	}
	for i, w := range want {
		c := sel.Candidates[i]
		if c.Status != w.status || c.Reason != w.reason || keep[c.Layer] != (w.status == "") {
			t.Errorf("candidate %d: %+v, kept %v", i, c, keep[c.Layer])
		}
	}
	if len(keep) != 1 {
		t.Fatalf("kept %d layers", len(keep))
	}
	if _, keep = planSelection(mod, choices, 0); len(keep) != 2 {
		t.Fatalf("unknown memory size should reject nothing on memory, kept %d", len(keep))
	}
}

func measured(sel *Selection, results ...[3]float64) {
	for i, r := range results {
		c := &sel.Candidates[i]
		c.Passed, c.Total, c.TokPerSec = int(r[0]), int(r[1]), r[2]
		c.Status = CandidatePassed
		if c.Passed != c.Total {
			c.Status, c.Reason = CandidateFailed, ReasonTests
		}
	}
}

func TestChooseOnlyAmongCandidatesThatPassedEveryTest(t *testing.T) {
	for _, tc := range []struct {
		strategy string
		want     int
	}{
		{manifest.StrategyBestEval, 1},        // equal full passes; weight breaks the tie
		{manifest.StrategyFastestPassing, 2},  // fastest of the full passes
		{manifest.StrategySmallestPassing, 1}, // smallest of the full passes
	} {
		t.Run(tc.strategy, func(t *testing.T) {
			m, om := candidateUnit(100*mb, 300*mb, 900*mb)
			m.Models[0].SelectionStrategy = tc.strategy
			m.Models[0].Candidates[1].Weight = 1
			m.Models[0].Candidates[2].Weight = 0.5
			mod, choices, _ := releaseModels(m, om)
			sel, _ := planSelection(mod, choices, 0)
			// The smallest and fastest candidate failed a test, so it can
			// never be chosen, whatever the strategy prefers.
			measured(sel, [3]float64{4, 5, 90}, [3]float64{5, 5, 20}, [3]float64{5, 5, 30})
			i, err := sel.choose(mod, choices)
			if err != nil || i != tc.want || sel.Model != choices[tc.want].Source || sel.Layer != choices[tc.want].Layer.Digest.String() || sel.Candidates[i].Status != CandidateSelected {
				t.Fatalf("chose %d (%v) %+v", i, err, sel)
			}
		})
	}
}

func TestChooseFailsWhenNoCandidatePassed(t *testing.T) {
	m, om := candidateUnit(100*mb, 300*mb)
	mod, choices, _ := releaseModels(m, om)
	sel, _ := planSelection(mod, choices, 0)
	measured(sel, [3]float64{3, 5, 50}, [3]float64{4, 5, 20})
	if _, err := sel.choose(mod, choices); err == nil || !strings.Contains(err.Error(), "ollama:model-1 failed (tests) 4/5") {
		t.Fatalf("%v", err)
	}
	if sel.Model != "" || sel.Layer != "" {
		t.Fatalf("recorded a selection when none passed: %+v", sel)
	}
}

// The host's choice is signed with its report, and fixed in its activation so
// later runs use the same model without selecting again.
func TestSyncSignsAndFixesTheSelection(t *testing.T) {
	home, r := fixture(t)
	key, err := NewHostKey()
	if err != nil {
		t.Fatal(err)
	}
	if err = SaveHostKey(home, key); err != nil {
		t.Fatal(err)
	}
	sel := &Selection{Strategy: manifest.StrategyFastestPassing, Model: "ollama:small", Layer: "sha256:" + strings.Repeat("c", 64), Candidates: []CandidateResult{
		{Source: "ollama:small", Layer: "sha256:" + strings.Repeat("c", 64), SizeMB: 900, Status: CandidateSelected, Passed: 3, Total: 3, TokPerSec: 21.5},
		{Source: "ollama:large", Layer: "sha256:" + strings.Repeat("d", 64), SizeMB: 4700, Status: CandidateSkipped, Reason: ReasonMemory},
	}}
	var signed []*Attestation
	control := controlFunc(func(_ context.Context, c Checkin) (Desired, error) {
		if c.Attestation != nil {
			signed = append(signed, c.Attestation)
		}
		return Desired{&r, true}, nil
	})
	if _, err = Sync(context.Background(), home, hw, control, func(context.Context, Enrollment, Release) Outcome {
		return Outcome{Passed: 3, Total: 3, Code: "ok", Selection: sel}
	}); err != nil {
		t.Fatal(err)
	}
	if got := selectedLayer(home, r.ID); got != sel.Layer {
		t.Fatalf("activation fixed layer %q", got)
	}
	if selectedLayer(home, "33333333-3333-3333-3333-333333333333") != "" {
		t.Fatal("selection applied to a different release")
	}
	if len(signed) != 2 {
		t.Fatalf("%d signed reports", len(signed))
	}
	pub := EncodePublicKey(key.Public().(ed25519.PublicKey))
	rec := Record{Release: r, Reports: []RecordEntry{{HostID: "11111111-1111-1111-1111-111111111111", PublicKey: pub, Status: "active", Passed: 3, Total: 3, Code: "ok", Statement: signed[1].Statement, Signature: signed[1].Signature}}}
	check := rec.Verify()[0]
	if !check.Valid || check.Statement.Selection == nil || check.Statement.Selection.Model != "ollama:small" || check.Statement.Selection.Candidates[1].Reason != ReasonMemory {
		t.Fatalf("%+v", check)
	}
}

func TestCgroupMemoryLimitTakesTheTightestOnThePath(t *testing.T) {
	dir := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	self := filepath.Join(dir, "cgroup")
	root := filepath.Join(dir, "fs")
	write(self, "0::/system.slice/nexus.service\n")
	write(filepath.Join(root, "memory.max"), "max\n")
	write(filepath.Join(root, "system.slice/memory.max"), "4294967296\n")
	write(filepath.Join(root, "system.slice/nexus.service/memory.max"), "max\n")
	if got := cgroupMemoryLimitMB(self, root); got != 4096 {
		t.Fatalf("parent limit: got %d MB", got)
	}
	write(filepath.Join(root, "system.slice/nexus.service/memory.max"), "3221225472\n")
	if got := cgroupMemoryLimitMB(self, root); got != 3072 {
		t.Fatalf("own limit: got %d MB", got)
	}
	write(self, "12:memory:/legacy\n")
	if got := cgroupMemoryLimitMB(self, root); got != 0 {
		t.Fatalf("cgroup v1 reported a limit: %d", got)
	}
}

// Only memory is this host's own reason; context and size limits rule a
// candidate out on every host, so a release they empty is at fault.
func TestNoFitIsHardwareOnlyWhenMemoryRuledOutACandidate(t *testing.T) {
	m, om := candidateUnit(6000*mb, 3000*mb)
	m.Models[0].Requirements = &manifest.Requirements{MaxSizeMB: 5000}
	mod, choices, _ := releaseModels(m, om)
	sel, keep := planSelection(mod, choices, 2048)
	if len(keep) != 0 || sel.noFitCode() != CodeHardware {
		t.Fatalf("size and memory: kept %d, code %q", len(keep), sel.noFitCode())
	}
	m.Models[0].Requirements.MaxSizeMB = 100
	mod, choices, _ = releaseModels(m, om)
	if sel, _ = planSelection(mod, choices, 0); sel.noFitCode() != "evaluation" {
		t.Fatalf("size alone: code %q", sel.noFitCode())
	}
}

// A host no candidate fits reports that, signed, and stays as it is without
// calling it a failure.
func TestSyncSkipsAReleaseNoCandidateFits(t *testing.T) {
	home, r := fixture(t)
	var reports []*Evaluation
	control := controlFunc(func(_ context.Context, c Checkin) (Desired, error) {
		if c.Report != nil {
			reports = append(reports, c.Report)
		}
		return Desired{&r, true}, nil
	})
	res, err := Sync(context.Background(), home, hw, control, func(context.Context, Enrollment, Release) Outcome {
		return Outcome{Code: CodeHardware, Detail: "no candidate model can run on this host", Selection: &Selection{Strategy: manifest.StrategyBestEval}}
	})
	if err != nil || res.Status != "skipped" || res.Code != CodeHardware || res.Detail == "" {
		t.Fatalf("%+v %v", res, err)
	}
	if len(reports) != 1 || reports[0].Status != "rejected" || reports[0].Code != CodeHardware {
		t.Fatalf("reports %+v", reports)
	}
	if s, _ := LoadState(home); s.Active != nil {
		t.Fatal("activated a release no candidate fits")
	}
}

func TestPublishWarningsNameHostsNoCandidateFits(t *testing.T) {
	m, om := candidateUnit(900*mb, 2000*mb)
	hosts := []ChannelHost{{"kiosk", 1000}, {"server", 16000}, {"unknown", 0}}
	w := PublishWarnings(m, om, hosts)
	if len(w) != 1 || !strings.Contains(w[0], "kiosk (1000 MB)") {
		t.Fatalf("%q", w)
	}
	if w = PublishWarnings(m, om, hosts[:1]); len(w) != 2 || !strings.Contains(w[1], "cannot activate anywhere") {
		t.Fatalf("%q", w)
	}
	m.Models[0].Requirements = &manifest.Requirements{MaxSizeMB: 100}
	if w = PublishWarnings(m, om, hosts); len(w) != 1 || !strings.Contains(w[0], "whatever its memory") {
		t.Fatalf("%q", w)
	}
	single, sm := candidateUnit(900 * mb)
	single.Models[0].Candidates = nil
	sm.Layers[0].Annotations[unit.AnnotationModelID] = "main"
	if w = PublishWarnings(single, sm, hosts); w != nil {
		t.Fatalf("single-model release warned: %q", w)
	}
}
