package fleet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/verdictlayer/nexusrun/internal/agent"
	"github.com/verdictlayer/nexusrun/internal/docs"
	"github.com/verdictlayer/nexusrun/internal/engine"
	"github.com/verdictlayer/nexusrun/internal/eval"
	"github.com/verdictlayer/nexusrun/internal/hardware"
	"github.com/verdictlayer/nexusrun/internal/manifest"
	"github.com/verdictlayer/nexusrun/internal/runtimepkg"
	"github.com/verdictlayer/nexusrun/internal/secrets"
	"github.com/verdictlayer/nexusrun/internal/store"
	"github.com/verdictlayer/nexusrun/internal/unit"
)

// HostHardware is what a host reports at check-in. Its memory is what this
// agent can use, as model selection counts it, so a host held to a memory
// limit does not appear to have the whole machine's.
func HostHardware() Hardware {
	h := hardware.Detect()
	return Hardware{h.OS, h.Arch, h.CPUCores, usableMemoryMB(h.TotalRAMMB)}
}

func pinnedRuntime(home string, r Release) (*engine.LlamaServer, error) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return nil, errors.New("fleet execution requires Linux amd64")
	}
	path, m, err := runtimepkg.Resolve(home, r.RuntimeID)
	if err != nil {
		return nil, err
	}
	if _, err = runtimepkg.VerifyDirectory(path); err != nil {
		return nil, err
	}
	if m.Accelerator != "cpu" || runtimepkg.HostCompatible(*m) != nil {
		return nil, errors.New("fleet runtime must match the Linux amd64 CPU profile")
	}
	features := strings.Join(hardware.Detect().CPUFeatures, " ")
	for _, f := range m.CPUFeatures {
		if !strings.Contains(" "+features+" ", " "+f+" ") {
			return nil, errors.New("required runtime CPU feature unavailable")
		}
	}
	var libraries []string
	for _, p := range m.LibraryPaths {
		libraries = append(libraries, filepath.Join(path, filepath.FromSlash(p)))
	}
	return engine.NewPinnedServer(filepath.Join(path, filepath.FromSlash(m.Executable)), libraries), nil
}

// codeError carries the failure code a host reports for a rejected candidate.
type codeError struct {
	code string
	err  error
}

func (e *codeError) Error() string { return e.err.Error() }

func failure(code string, err error) error { return &codeError{code, err} }

// Code is the report code for an error from OpenAgent or preparation.
func Code(err error) string {
	var c *codeError
	if errors.As(err, &c) {
		return c.code
	}
	return "artifact"
}

// Agent is one verified release, ready to answer. Its tools run from a private
// copy of the release's own files, under the unit's sandbox, with the secrets
// this host holds for the unit. Nothing is fetched or installed.
type Agent struct {
	Release  Release
	Manifest *manifest.Manifest

	backend *engine.LlamaServer
	model   string
	source  string
	context int
	dir     string
	inj     *secrets.Injection
	tools   []engine.ToolDef
	scripts *agent.ScriptTools
	docs    *docs.Snapshot // the release's own documents, for a documents release
}

// OpenAgent verifies a downloaded release against its digest and readies it
// with one of its models. layer names the sealed model layer to run, as a
// selection records it; it is empty for a release with a single model.
func OpenAgent(ctx context.Context, home string, r Release, layer string) (*Agent, error) {
	backend, err := pinnedRuntime(home, r)
	if err != nil {
		return nil, failure("runtime", errors.New("pinned fleet runtime is unavailable or corrupt"))
	}
	a := &Agent{Release: r, backend: backend}
	if err = a.open(ctx, home, layer); err != nil {
		a.Close()
		return nil, err
	}
	return a, nil
}

func (a *Agent) open(ctx context.Context, home, layer string) error {
	r := a.Release
	local := &store.Store{Root: ReleaseHome(home, r)}
	corrupt := failure("artifact", errors.New("fleet artifact is unavailable or corrupt"))
	m, om, err := unit.Resolve(ctx, local, r.Digest)
	if err != nil {
		return corrupt
	}
	mod, choices, err := releaseModels(m, om)
	if err != nil {
		return failure("artifact", err)
	}
	var chosen *modelChoice
	for i := range choices {
		if (layer == "" && !mod.Auto()) || choices[i].Layer.Digest.String() == layer {
			chosen = &choices[i]
		}
	}
	if chosen == nil {
		return failure("artifact", errors.New("the release's selected model is not recorded on this host"))
	}
	// The manifest, config, source and the one model this agent runs are
	// verified; a host keeps only the candidate weights it selected.
	if err = unit.VerifyModels(ctx, local, r.Digest, []string{chosen.Layer.Digest.String()}); err != nil {
		return corrupt
	}
	a.Manifest, a.model = m, unit.LayerPath(local, chosen.Layer.Digest)
	a.source, a.context = chosen.Source, chosen.Context
	// A fresh copy per agent: a tool can write to its own directory, and what
	// one run left behind must not change what the next one starts from.
	if a.dir, err = os.MkdirTemp(local.Root, ".run-*"); err != nil {
		return failure("storage", err)
	}
	if err = unit.UnpackSource(ctx, local, r.Digest, a.dir); err != nil {
		return corrupt
	}
	if answersFromDocuments(m) {
		if a.docs, err = releaseDocuments(home, r, m, a.dir); err != nil {
			return failure("artifact", err)
		}
	}
	if len(m.Secrets) > 0 || len(m.Config) > 0 {
		st, err := secrets.Open(&store.Store{Root: home})
		if err != nil {
			return failure("secrets", err)
		}
		if a.inj, err = st.Inject(m, secrets.InjectOptions{Device: os.Getenv("NEXUS_DEVICE_ID")}); err != nil {
			return failure("secrets", err)
		}
	}
	if len(m.Tools) > 0 {
		self, err := os.Executable()
		if err != nil {
			return failure("runtime", err)
		}
		userHome, _ := os.UserHomeDir()
		var env []string
		if a.inj != nil {
			env = a.inj.Env
		}
		a.tools = agent.ToolDefs(m.Tools)
		a.scripts = agent.NewScriptTools(m, agent.ScriptOptions{WorkDir: a.dir, HomeDir: userHome, SelfExe: self, Env: env})
	}
	return nil
}

// Dir is the unpacked release.
func (a *Agent) Dir() string { return a.dir }

// Close stops the model server and removes the unpacked copy and any secret
// files written for it.
func (a *Agent) Close() {
	a.backend.Shutdown()
	if a.inj != nil {
		a.inj.Close()
	}
	if a.dir != "" {
		_ = os.RemoveAll(a.dir)
	}
}

func (a *Agent) temperature() float64 {
	if t := a.Manifest.Models[0].Temperature; t != nil {
		return *t
	}
	return 0.7
}

// run answers one request through the agent loop, executing the release's
// tools when the model calls them.
func (a *Agent) run(ctx context.Context, req engine.Request, stream func(string)) (*agent.Result, error) {
	req.ModelPath, req.ModelRef = a.model, a.source
	req.Context, req.Device, req.Chat = a.context, "cpu", true
	opts := agent.Options{Backend: a.backend, Request: req, Stream: stream}
	if a.scripts != nil {
		opts.Tools, opts.Executors = a.tools, []agent.Executor{a.scripts}
	}
	return agent.Run(ctx, opts)
}

// Chat continues a conversation. The release's own system prompt comes
// first; a caller's system messages are added to it, never put in its place.
func (a *Agent) Chat(ctx context.Context, msgs []engine.Message, maxTokens int, stream func(string)) (*agent.Result, error) {
	if answersFromDocuments(a.Manifest) {
		return a.ask(ctx, msgs, stream)
	}
	system := a.Manifest.Entrypoint.SystemPrompt
	var rest []engine.Message
	for _, m := range msgs {
		if m.Role == engine.RoleSystem {
			if system != "" {
				system += "\n\n"
			}
			system += m.Content
			continue
		}
		rest = append(rest, m)
	}
	var conv []engine.Message
	if system != "" {
		conv = append(conv, engine.Message{Role: engine.RoleSystem, Content: system})
	}
	conv = append(conv, rest...)
	return a.run(ctx, engine.Request{Messages: conv, MaxTokens: maxTokens, Temperature: a.temperature()}, stream)
}

// generate is the eval hook: each case is answered the way a request would be.
func (a *Agent) generate(ctx context.Context, _ engine.Backend, req engine.Request) (*engine.Result, error) {
	res, err := a.run(ctx, req, nil)
	if err != nil {
		return nil, err
	}
	return &engine.Result{Text: res.Text, TokensOut: res.TokensOut, EvalTPS: res.EvalTPS, Backend: res.Backend, Device: res.Device}, nil
}

func checkCandidate(ctx context.Context, home string, r Release, models []string) error {
	s := &store.Store{Root: ReleaseHome(home, r)}
	if err := unit.VerifyModels(ctx, s, r.Digest, models); err != nil {
		return err
	}
	digest, err := unit.Digest(ctx, s, r.Digest)
	if err != nil || digest != r.Digest {
		return errors.New("local fleet artifact integrity failure")
	}
	return unit.ValidateFleetAgent(ctx, s, r.Digest, "linux/amd64/cpu")
}

// acceptanceSuite reads the suite shipped in an unpacked release, with the
// digest of its exact bytes.
func acceptanceSuite(dir string) (*eval.Suite, string, error) {
	path, err := eval.Discover(dir)
	if err != nil {
		return nil, "", err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	suite, err := eval.Parse(raw)
	if err != nil {
		return nil, "", err
	}
	inputs, err := suite.ResolveInputs(filepath.Dir(path))
	if err != nil {
		return nil, "", err
	}
	// A suite without input files keeps the digest of its bytes alone, as
	// before. Input files are part of what was tested, so when there are
	// any they are folded in, each length-prefixed with its path.
	h := sha256.New()
	h.Write(raw)
	for _, in := range inputs {
		fmt.Fprintf(h, "\x00input %d %s %d\x00", len(in.Path), in.Path, len(in.Data))
		h.Write(in.Data)
	}
	return suite, "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// tested is one acceptance run: its outcome, the model's median throughput,
// and whether the suite itself failed to run rather than tests failing.
type tested struct {
	Outcome
	TokPerSec float64
	Broken    bool
}

// test runs the acceptance suite with this agent's model and turns the result
// into an outcome: "ok" only when every test passed.
func (a *Agent) test(ctx context.Context, suite *eval.Suite, suiteDigest string) (tested, error) {
	m := a.Manifest
	generate := a.generate
	if answersFromDocuments(m) {
		g, cleanup, err := a.docsEvalGenerator(suite)
		if err != nil {
			return tested{}, err
		}
		defer cleanup()
		generate = g
	}
	report, err := eval.Run(ctx, eval.Options{Suite: suite, UnitRef: m.Ref(), UnitDigest: a.Release.Digest, ModelPath: a.model, ModelRef: a.source, System: m.Entrypoint.SystemPrompt, Context: a.context, Chat: true, Repeats: 1, Devices: []string{"cpu"}, Prefer: []string{"cpu"}, Backends: []engine.Backend{a.backend}, Generate: generate})
	if err != nil {
		return tested{}, err
	}
	if len(report.Targets) != 1 {
		return tested{}, errors.New("acceptance tests did not run on the CPU runtime")
	}
	target := report.Targets[0]
	outcome := &SuiteOutcome{Digest: suiteDigest}
	var failed []string
	for _, c := range target.Cases {
		outcome.Cases = append(outcome.Cases, CaseOutcome{c.Name, c.Passed()})
		if !c.Passed() {
			failed = append(failed, c.Name)
		}
	}
	out := Outcome{Passed: target.Passed, Total: target.Total, Code: "ok", Suite: outcome}
	switch {
	case target.Error != "":
		out.Code, out.Detail = "evaluation", target.Error
	case target.Total == 0:
		out.Code, out.Detail = "evaluation", "the acceptance suite has no tests"
	case target.Passed != target.Total:
		out.Code, out.Detail = "evaluation", "failed: "+strings.Join(failed, ", ")
	}
	return tested{out, target.EvalTPS, target.Error != "" || target.Total == 0}, nil
}

func NativePrepare(home string) Prepare {
	return func(ctx context.Context, e Enrollment, r Release) Outcome {
		fail := func(code string, err error) Outcome { return Outcome{Code: code, Detail: err.Error()} }
		// Check the runtime before downloading anything it could not run.
		if _, err := pinnedRuntime(home, r); err != nil {
			return fail("runtime", err)
		}
		if err := os.MkdirAll(ReleaseHome(home, r), 0o700); err != nil {
			return fail("storage", err)
		}
		s, err := store.OpenRoot(ReleaseHome(home, r))
		if err != nil {
			return fail("storage", err)
		}
		// The profile and, for candidate models, everything decidable without
		// the weights are checked before any weights are downloaded.
		var mod *manifest.Model
		var choices []modelChoice
		var sel *Selection
		var keep map[string]bool
		choose := func(m *manifest.Manifest, om ocispec.Manifest) (map[string]bool, error) {
			if mod, choices, err = releaseModels(m, om); err != nil {
				return nil, failure("artifact", err)
			}
			if !mod.Auto() {
				keep = map[string]bool{choices[0].Layer.Digest.String(): true}
				return keep, nil
			}
			sel, keep = planSelection(mod, choices, hostMemoryMB())
			if len(keep) == 0 {
				return nil, failure(sel.noFitCode(), errors.New("no candidate model can run on this host: "+sel.summary()))
			}
			return keep, nil
		}
		if err = unit.PullPinnedSelect(ctx, s, e.Repository, r.Digest, e.Token, choose); err != nil {
			out := fail(Code(err), err)
			out.Selection = sel
			return out
		}
		var models []string
		for d := range keep {
			models = append(models, d)
		}
		if err = checkCandidate(ctx, home, r, models); err != nil {
			return fail("artifact", err)
		}
		if !mod.Auto() {
			a, err := OpenAgent(ctx, home, r, "")
			if err != nil {
				return fail(Code(err), err)
			}
			defer a.Close()
			suite, digest, err := acceptanceSuite(a.Dir())
			if err != nil {
				return fail("evaluation", err)
			}
			t, err := a.test(ctx, suite, digest)
			if err != nil {
				return fail("evaluation", err)
			}
			return t.Outcome
		}
		return measureCandidates(ctx, home, r, mod, choices, sel)
	}
}

// measureCandidates tests each downloaded candidate against the release's
// acceptance suite, one at a time, and chooses among those that passed every
// test. The weights of every candidate not chosen are deleted.
func measureCandidates(ctx context.Context, home string, r Release, mod *manifest.Model, choices []modelChoice, sel *Selection) Outcome {
	local := &store.Store{Root: ReleaseHome(home, r)}
	outcomes := make([]Outcome, len(choices))
	for i := range sel.Candidates {
		c := &sel.Candidates[i]
		if c.Status == CandidateSkipped {
			continue
		}
		// A failure to open is about the release, not the model: a missing
		// secret or a broken tool applies to every candidate alike.
		a, err := OpenAgent(ctx, home, r, c.Layer)
		if err != nil {
			return Outcome{Code: Code(err), Detail: err.Error(), Selection: sel}
		}
		suite, digest, err := acceptanceSuite(a.Dir())
		if err != nil {
			a.Close()
			return Outcome{Code: "evaluation", Detail: err.Error(), Selection: sel}
		}
		t, err := a.test(ctx, suite, digest)
		a.Close()
		if ctx.Err() != nil {
			return Outcome{Code: "cancelled", Selection: sel}
		}
		if err != nil {
			t = tested{Outcome: Outcome{Code: "evaluation", Detail: err.Error()}, Broken: true}
		}
		outcomes[i] = t.Outcome
		c.Passed, c.Total, c.TokPerSec = t.Passed, t.Total, t.TokPerSec
		switch {
		case t.Broken:
			c.Status, c.Reason = CandidateFailed, ReasonError
		case t.Code != "ok":
			c.Status, c.Reason = CandidateFailed, ReasonTests
		default:
			c.Status = CandidatePassed
		}
	}
	chosen, chooseErr := sel.choose(mod, choices)
	for i, c := range sel.Candidates {
		if i != chosen && c.Status != CandidateSkipped {
			_ = os.Remove(unit.LayerPath(local, choices[i].Layer.Digest))
		}
	}
	if chooseErr != nil {
		// Report the closest candidate's result: the most tests passed.
		best := -1
		for i, c := range sel.Candidates {
			if c.Status != CandidateSkipped && (best < 0 || c.Passed > sel.Candidates[best].Passed) {
				best = i
			}
		}
		out := Outcome{Code: "evaluation", Detail: chooseErr.Error(), Selection: sel}
		if best >= 0 {
			out.Passed, out.Total, out.Suite = outcomes[best].Passed, outcomes[best].Total, outcomes[best].Suite
		}
		return out
	}
	out := outcomes[chosen]
	out.Selection = sel
	return out
}

// Run answers one prompt with the active release. Updates affect subsequent
// invocations; an invocation already using an older release keeps it.
func Run(ctx context.Context, home, prompt string, maxTokens int) (*agent.Result, error) {
	unlock, err := Lock(home)
	if err != nil {
		return nil, err
	}
	defer unlock()
	a, err := openActive(ctx, home)
	if err != nil {
		return nil, err
	}
	defer a.Close()
	return a.Chat(ctx, []engine.Message{{Role: engine.RoleUser, Content: prompt}}, maxTokens, nil)
}

var errNoActive = errors.New("no active fleet release; run nexus fleet sync")

// activeRelease is the release this host has activated, checked against its
// enrollment.
func activeRelease(home string) (*Release, error) {
	e, err := LoadEnrollment(home)
	if err != nil {
		return nil, err
	}
	s, err := LoadState(home)
	if err != nil {
		return nil, err
	}
	if s.Active == nil {
		return nil, errNoActive
	}
	r := s.Active.Release
	c, err := NewClient(e.Repository, e.Token)
	if err != nil {
		return nil, err
	}
	if err = r.Validate(c.Repository, e.Channel); err != nil {
		return nil, err
	}
	return &r, nil
}

func openActive(ctx context.Context, home string) (*Agent, error) {
	r, err := activeRelease(home)
	if err != nil {
		return nil, err
	}
	return OpenAgent(ctx, home, *r, selectedLayer(home, r.ID))
}

// selectedLayer is the model layer this host selected for a release when it
// activated it, or "" for a release with a single model. The choice is fixed
// at activation; a later run never re-selects.
func selectedLayer(home, releaseID string) string {
	s, err := LoadState(home)
	if err != nil || s.Active == nil || s.Active.Release.ID != releaseID || s.Active.Selection == nil {
		return ""
	}
	return s.Active.Selection.Layer
}
