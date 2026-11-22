package fleet

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/verdictlayer/nexusrun/internal/automodel"
	"github.com/verdictlayer/nexusrun/internal/hardware"
	"github.com/verdictlayer/nexusrun/internal/manifest"
	"github.com/verdictlayer/nexusrun/internal/unit"
)

// maxCandidates bounds an auto-selecting release. Every candidate appears in
// the signed statement, which Cloud stores with a size limit.
const maxCandidates = 8

// Selection is how a host chose among an auto-selecting release's candidate
// models: what it skipped before downloading, what each measured candidate
// scored on the release's acceptance suite, and which one it runs. It is part
// of the signed statement. It names models and layer digests, never paths.
type Selection struct {
	Strategy string `json:"strategy"`
	// Model and Layer name the chosen candidate; both are empty when no
	// candidate passed on this host.
	Model      string            `json:"model,omitempty"`
	Layer      string            `json:"layer,omitempty"`
	Candidates []CandidateResult `json:"candidates"`
}

// Candidate statuses and the reasons a candidate was not chosen.
const (
	CandidateSelected = "selected"
	CandidatePassed   = "passed"
	CandidateFailed   = "failed"
	CandidateSkipped  = "skipped"

	ReasonContext = "context" // context window below requirements.min_context
	ReasonSize    = "size"    // weights above requirements.max_size_mb
	ReasonMemory  = "memory"  // weights do not fit this host's memory
	ReasonTests   = "tests"   // failed acceptance tests
	ReasonError   = "error"   // the suite could not run with this model
)

type CandidateResult struct {
	Source    string  `json:"source"`
	Layer     string  `json:"layer"`
	SizeMB    int64   `json:"sizeMB"`
	Status    string  `json:"status"`
	Reason    string  `json:"reason,omitempty"`
	Passed    int     `json:"passed,omitempty"`
	Total     int     `json:"total,omitempty"`
	TokPerSec float64 `json:"tokPerSec,omitempty"`
}

// modelChoice is one set of sealed weights a release can run with.
type modelChoice struct {
	Source  string
	Context int
	Weight  float64
	Layer   ocispec.Descriptor
}

// releaseModels enforces the fleet execution profile and returns the model
// entry with the weights it can run: its one sealed model, or one sealed
// layer per candidate of an auto-selecting entry. The profile is one model, a
// chat entrypoint, and only what runs from the artifact itself. Script tools
// and secrets qualify; MCP servers do not, because they are fetched and
// started from outside the artifact.
func releaseModels(m *manifest.Manifest, om ocispec.Manifest) (*manifest.Model, []modelChoice, error) {
	if len(m.Models) != 1 || m.Entrypoint.Type != "chat" || len(m.MCPServers) > 0 {
		return nil, nil, errors.New("fleet release must be a sealed single-model chat unit without MCP servers")
	}
	for _, t := range m.Tools {
		if t.Exec.Type != manifest.ToolExecScript {
			return nil, nil, errors.New("fleet release tools must be script tools shipped in the unit")
		}
	}
	if om.Annotations[unit.AnnotationSealed] != "true" {
		return nil, nil, errors.New("fleet release requires sealed model weights")
	}
	mod := &m.Models[0]
	byID := map[string][]ocispec.Descriptor{}
	count := 0
	for _, l := range om.Layers {
		if l.MediaType == unit.MediaTypeModelGGUF {
			byID[l.Annotations[unit.AnnotationModelID]] = append(byID[l.Annotations[unit.AnnotationModelID]], l)
			count++
		}
	}
	if !mod.Auto() {
		if count != 1 || len(byID[mod.ID]) != 1 {
			return nil, nil, errors.New("fleet release requires exactly one matching sealed model layer")
		}
		return mod, []modelChoice{{Source: mod.Source, Context: mod.Context, Weight: 1, Layer: byID[mod.ID][0]}}, nil
	}
	if len(mod.Candidates) > maxCandidates {
		return nil, nil, fmt.Errorf("fleet release declares %d candidate models; at most %d are allowed", len(mod.Candidates), maxCandidates)
	}
	if count != len(mod.Candidates) {
		return nil, nil, errors.New("fleet release requires one sealed layer for each candidate model")
	}
	choices := make([]modelChoice, 0, len(mod.Candidates))
	for i, c := range mod.Candidates {
		layers := byID[fmt.Sprintf("%s.%d", mod.ID, i)]
		if len(layers) != 1 || layers[0].Annotations[unit.AnnotationModelSource] != c.Source {
			return nil, nil, fmt.Errorf("candidate %s has no matching sealed model layer", c.Source)
		}
		window := c.Context
		if window == 0 {
			window = mod.Context
		}
		choices = append(choices, modelChoice{Source: c.Source, Context: window, Weight: c.Weight, Layer: layers[0]})
	}
	return mod, choices, nil
}

// hostMemoryMB is the memory this process can use: the machine's total, or
// less when a cgroup limits it, as a systemd MemoryMax or a container memory
// limit does. 0 means unknown.
func hostMemoryMB() int64 { return usableMemoryMB(hardware.Detect().TotalRAMMB) }

// usableMemoryMB is total, or the cgroup limit when that is tighter.
func usableMemoryMB(total int64) int64 {
	if limit := cgroupMemoryLimitMB("/proc/self/cgroup", "/sys/fs/cgroup"); limit > 0 && (total <= 0 || limit < total) {
		return limit
	}
	return total
}

// cgroupMemoryLimitMB is the tightest cgroup v2 memory.max on the path from
// this process's cgroup to the root. Limits nest, so a parent's can be the
// binding one. 0 means no limit, or no cgroup v2.
func cgroupMemoryLimitMB(selfCgroup, root string) int64 {
	b, err := os.ReadFile(selfCgroup)
	if err != nil {
		return 0
	}
	var dir string
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			dir = rest
		}
	}
	if !strings.HasPrefix(dir, "/") {
		return 0
	}
	var limit int64
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if raw, err := os.ReadFile(filepath.Join(root, d, "memory.max")); err == nil {
			if v, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err == nil && v > 0 && (limit == 0 || v/(1024*1024) < limit) {
				limit = v / (1024 * 1024)
			}
		}
		if d == "/" {
			return limit
		}
	}
}

// fitsMemory is the rule for whether a candidate's weights can run here: the
// weights plus a quarter again, for the context cache and the runtime, must
// fit in the host's total memory. An unknown memory size rejects nothing.
func fitsMemory(sizeBytes, ramMB int64) bool {
	if ramMB <= 0 {
		return true
	}
	return sizeBytes/(1024*1024)*5/4 <= ramMB
}

// planSelection applies the checks that need no download, in the order
// automodel uses: context window, then declared size limit, then this host's
// memory. It returns the selection with every candidate listed and the layer
// digests worth downloading.
func planSelection(mod *manifest.Model, choices []modelChoice, ramMB int64) (*Selection, map[string]bool) {
	req := mod.Requirements
	if req == nil {
		req = &manifest.Requirements{}
	}
	sel := &Selection{Strategy: mod.Strategy()}
	keep := map[string]bool{}
	for _, c := range choices {
		r := CandidateResult{Source: c.Source, Layer: c.Layer.Digest.String(), SizeMB: c.Layer.Size / (1024 * 1024)}
		switch {
		case req.MinContext > 0 && c.Context > 0 && c.Context < req.MinContext:
			r.Status, r.Reason = CandidateSkipped, ReasonContext
		case req.MaxSizeMB > 0 && c.Layer.Size > req.MaxSizeMB*1024*1024:
			r.Status, r.Reason = CandidateSkipped, ReasonSize
		case !fitsMemory(c.Layer.Size, ramMB):
			r.Status, r.Reason = CandidateSkipped, ReasonMemory
		default:
			keep[r.Layer] = true
		}
		sel.Candidates = append(sel.Candidates, r)
	}
	return sel, keep
}

// choose ranks the measured candidates with the unit's strategy. A candidate
// is eligible only if it passed every acceptance test: that is the bar a
// fleet release activates on, and it subsumes min_quality_score.
func (sel *Selection) choose(mod *manifest.Model, choices []modelChoice) (int, error) {
	rows := make([]automodel.Considered, len(sel.Candidates))
	for i, c := range sel.Candidates {
		rows[i] = automodel.Considered{Source: c.Source, Passed: c.Passed, Total: c.Total, TokPerSec: c.TokPerSec, SizeBytes: choices[i].Layer.Size, Weight: choices[i].Weight}
		if c.Status != CandidatePassed {
			rows[i].Rejected = c.Status
		}
	}
	i, _, err := automodel.Pick(rows, mod.Requirements, sel.Strategy)
	if err != nil {
		return -1, errors.New("no candidate model passed every acceptance test on this host: " + sel.summary())
	}
	sel.Candidates[i].Status = CandidateSelected
	sel.Model, sel.Layer = sel.Candidates[i].Source, sel.Candidates[i].Layer
	return i, nil
}

// CodeHardware reports that no candidate model fits this host's memory. It
// says nothing about the release itself, so Cloud does not pause the rollout
// for it: the host keeps its current release and the others carry on.
const CodeHardware = "hardware"

// noFitCode is the report code when the checks before downloading rule out
// every candidate. Context and size limits rule a candidate out on every
// host alike, which is a fault in the release; memory is this host's own.
// So the release is only excused when memory ruled out at least one of them.
func (sel *Selection) noFitCode() string {
	for _, c := range sel.Candidates {
		if c.Reason == ReasonMemory {
			return CodeHardware
		}
	}
	return "evaluation"
}

// summary is one line per candidate, for the local error message.
func (sel *Selection) summary() string {
	var parts []string
	for _, c := range sel.Candidates {
		s := c.Source + " " + c.Status
		if c.Reason != "" {
			s += " (" + c.Reason + ")"
		}
		if c.Total > 0 {
			s += fmt.Sprintf(" %d/%d", c.Passed, c.Total)
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

// ChannelHost is an enrolled host as Cloud reports it, with the memory it
// last reported (0 when unknown).
type ChannelHost struct {
	Name  string
	RAMMB int64
}

// PublishWarnings checks a release before it is published, by the rules its
// hosts will apply before downloading: it names each host that no candidate
// model fits, and says so when no host could run the release at all. A
// release without candidate models has nothing to check here.
func PublishWarnings(m *manifest.Manifest, om ocispec.Manifest, hosts []ChannelHost) []string {
	mod, choices, err := releaseModels(m, om)
	if err != nil {
		return []string{"every host will reject this artifact: " + err.Error()}
	}
	if !mod.Auto() {
		return nil
	}
	if sel, keep := planSelection(mod, choices, 0); len(keep) == 0 {
		return []string{"every host will reject this release, whatever its memory: " + sel.summary()}
	}
	var out []string
	unfit := 0
	for _, h := range hosts {
		if _, keep := planSelection(mod, choices, h.RAMMB); len(keep) == 0 {
			unfit++
			out = append(out, fmt.Sprintf("no candidate model fits %s (%d MB); it will keep its current release", h.Name, h.RAMMB))
		}
	}
	if unfit > 0 && unfit == len(hosts) {
		out = append(out, "no host in this channel can run any candidate, so the release cannot activate anywhere")
	}
	return out
}
