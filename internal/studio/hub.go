package studio

// The Hub inside Studio: browse the signed catalog, install an app with
// everything it needs, test it, and use it through its own form.
//
// Studio coordinates; it decides nothing about trust. Catalog signatures,
// source digests, archive safety and the immutable-version rule are
// internal/hub's; runtime and model downloads, and the acceptance tests, are
// internal/install's. A request from the page names an app by catalog ID and
// a plan by the ID this server gave it. It never names a URL, a path, a
// program or a model, so a compromised page cannot point an install at
// anything the signed catalog does not list.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/verdictlayer/nexusrun/internal/appui"
	"github.com/verdictlayer/nexusrun/internal/engine"
	"github.com/verdictlayer/nexusrun/internal/eval"
	"github.com/verdictlayer/nexusrun/internal/hardware"
	"github.com/verdictlayer/nexusrun/internal/hub"
	"github.com/verdictlayer/nexusrun/internal/install"
	"github.com/verdictlayer/nexusrun/internal/runtimeinstall"
	"github.com/verdictlayer/nexusrun/internal/store"
)

const (
	planLifetime   = 30 * time.Minute
	maxJobEvents   = 400
	maxAppOutput   = 1 << 20
	appRunTimeout  = 10 * time.Minute
	diskHeadroom   = 512 << 20 // left free after a download
	inspectTimeout = 8 * time.Second
)

type hubState struct {
	home    string
	catalog string // catalog location override; "" means the default
	version string
	ctx     context.Context

	mu    sync.Mutex
	plans map[string]*installPlan
	jobs  map[string]*job
	wg    sync.WaitGroup
}

func newHubState(ctx context.Context, home, catalog, version string) *hubState {
	return &hubState{home: home, catalog: catalog, version: version, ctx: ctx, plans: map[string]*installPlan{}, jobs: map[string]*job{}}
}

func (p *project) hubRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/readiness", p.readiness)
	mux.HandleFunc("GET /api/hub/catalog", p.hubCatalog)
	mux.HandleFunc("POST /api/hub/plan", p.hubPlan)
	mux.HandleFunc("POST /api/hub/import", p.hubImport)
	mux.HandleFunc("POST /api/hub/install", p.hubInstall)
	mux.HandleFunc("GET /api/hub/jobs/{id}", p.hubJob)
	mux.HandleFunc("POST /api/hub/jobs/{id}/cancel", p.hubJobCancel)
	mux.HandleFunc("GET /api/hub/apps", p.hubApps)
	mux.HandleFunc("POST /api/hub/apps/test", p.hubAppTest)
	mux.HandleFunc("POST /api/hub/apps/rollback", p.hubRollback)
	mux.HandleFunc("POST /api/hub/apps/remove", p.hubRemove)
	mux.HandleFunc("GET /api/hub/app", p.hubApp)
	mux.HandleFunc("GET /api/hub/app/sample", p.hubSample)
	mux.HandleFunc("GET /api/hub/app/report", p.hubReport)
	mux.HandleFunc("POST /api/hub/app/run", p.hubRun)
	mux.HandleFunc("POST /api/hub/app/save", p.hubSave)
}

func randomID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- readiness -------------------------------------------------------------

type engineState struct {
	Ready   bool   `json:"ready"`
	Name    string `json:"name,omitempty"`
	Version string `json:"version,omitempty"`
	Managed bool   `json:"managed"`
	Detail  string `json:"detail,omitempty"`
}

type runtimeOffer struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Origin  string `json:"origin"`
}

// engineReady reports whether an inference engine that runs model files is
// installed, and which.
func (h *hubState) engineReady() engineState {
	st := engineState{}
	if b, err := os.ReadFile(runtimeinstall.CurrentPath(h.home)); err == nil {
		var cur struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(b, &cur) == nil && cur.Version != "" {
			st.Version, st.Managed = cur.Version, true
		}
	}
	for _, c := range engine.ProbeAll() {
		if c.Available && c.AcceptsModelPath {
			st.Ready, st.Name = true, c.Backend
			if !st.Managed {
				st.Version = ""
			}
			return st
		}
	}
	st.Managed, st.Version = false, ""
	st.Detail = "No inference engine is installed. Installing an app downloads one into NexusRun's own folder."
	return st
}

func (h *hubState) runtimeOffer() *runtimeOffer {
	rel, ok := runtimeinstall.HostRecommendation()
	if !ok {
		return nil
	}
	return &runtimeOffer{Name: rel.Name, Version: rel.Version, Origin: "github.com/ggml-org/llama.cpp"}
}

func (p *project) readiness(w http.ResponseWriter, r *http.Request) {
	h := p.hub
	hw := hardware.Detect()
	eng := h.engineReady()
	offer := h.runtimeOffer()
	free := hub.FreeBytes(h.home)
	writable := true
	if f, err := os.CreateTemp(h.home, ".write-test-*"); err != nil {
		writable = false
	} else {
		f.Close()
		os.Remove(f.Name())
	}
	status, detail := "ready", ""
	switch {
	case !writable:
		status, detail = "blocked", "NexusRun cannot write to "+h.home+"."
	case !eng.Ready && offer == nil:
		status, detail = "unsupported", fmt.Sprintf("NexusRun has no tested inference engine for %s/%s, and none is installed. Install llama.cpp yourself to run apps here.", hw.OS, hw.Arch)
	case !eng.Ready:
		status, detail = "setup", "Apps need an inference engine. Installing your first app downloads "+offer.Name+" "+offer.Version+"; no administrator rights are needed."
	}
	cat := map[string]any{"state": "none"}
	if l, err := (hub.Source{Home: h.home, Location: h.catalog, Offline: true}).Load(r.Context()); err == nil {
		cat = map[string]any{"state": "cached", "fetched": l.Fetched, "sequence": l.Sequence, "apps": len(l.Apps)}
	}
	installed, _ := hub.List(h.home)
	_, ollama := exec.LookPath("ollama")
	writeJSON(w, http.StatusOK, map[string]any{
		"status": status, "detail": detail,
		"version": h.version, "os": hw.OS, "arch": hw.Arch, "cpu": hw.CPUModel, "ramBytes": hw.TotalRAMMB << 20,
		"home": h.home, "writable": writable, "diskFreeBytes": free,
		"engine": eng, "runtimeOffer": offer, "ollama": ollama == nil,
		"catalog": cat, "installedApps": len(installed),
	})
}

// ---- catalog ---------------------------------------------------------------

type appCard struct {
	*hub.App
	Latest     *hub.Release `json:"latest,omitempty"`
	Installed  *appRecord   `json:"installed,omitempty"`
	Compatible bool         `json:"compatible"`
	Reason     string       `json:"reason,omitempty"`
}

type appRecord struct {
	Version         string               `json:"version"`
	UpdateAvailable string               `json:"updateAvailable,omitempty"`
	Evaluation      *hub.LocalEvaluation `json:"evaluation,omitempty"`
}

// compatible says whether this computer can run a release, and why not.
func (h *hubState) compatible(r *hub.Release, eng engineState) (bool, string) {
	if r == nil || r.Model == nil {
		return false, "No release can be installed."
	}
	if r.Model.IsOllama() {
		if hub.ModelPresent(h.home, r.Model) == nil {
			return true, ""
		}
		if _, err := exec.LookPath("ollama"); err != nil {
			return false, "This release runs a model from Ollama, which is not installed on this computer."
		}
		return false, "Get its model first with: " + r.Model.PullCommand()
	}
	if !eng.Ready && h.runtimeOffer() == nil {
		return false, fmt.Sprintf("NexusRun has no tested inference engine for %s/%s.", runtime.GOOS, runtime.GOARCH)
	}
	return true, ""
}

func (h *hubState) load(ctx context.Context, refresh bool) (*hub.Loaded, error) {
	src := hub.Source{Home: h.home, Location: h.catalog, Offline: !refresh}
	l, err := src.Load(ctx)
	if err != nil && !refresh {
		// Nothing verified is stored yet: this is the first visit.
		src.Offline = false
		return src.Load(ctx)
	}
	return l, err
}

func (p *project) hubCatalog(w http.ResponseWriter, r *http.Request) {
	h := p.hub
	refresh := r.URL.Query().Get("refresh") == "1"
	l, err := h.load(r.Context(), refresh)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"apps": []any{}, "error": friendlyCatalogError(err)})
		return
	}
	eng := h.engineReady()
	cards := []appCard{}
	for _, a := range l.Search("", "") {
		a := a
		c := appCard{App: &a, Latest: a.Latest()}
		c.Compatible, c.Reason = h.compatible(c.Latest, eng)
		if rec, _ := hub.Get(h.home, a.ID); rec != nil && rec.Current() {
			c.Installed = &appRecord{Version: rec.Version, Evaluation: rec.Evaluation}
			if c.Latest != nil && hub.CompareVersions(c.Latest.Version, rec.Version) > 0 {
				c.Installed.UpdateAvailable = c.Latest.Version
			}
		}
		cards = append(cards, c)
	}
	out := map[string]any{"apps": cards, "fetched": l.Fetched, "sequence": l.Sequence, "fromCache": l.FromCache || !refresh, "stale": l.Stale}
	if l.Stale && l.StaleErr != nil {
		out["refreshError"] = friendlyCatalogError(l.StaleErr)
	}
	writeJSON(w, http.StatusOK, out)
}

func friendlyCatalogError(err error) string {
	msg := err.Error()
	switch {
	case errors.Is(err, hub.ErrNoTrustedKeys):
		return "This copy of NexusRun has no trusted Hub key, so it cannot verify the catalog."
	case strings.Contains(msg, "no such host"), strings.Contains(msg, "dial tcp"), strings.Contains(msg, "network is unreachable"):
		return "The Hub catalog could not be reached, and no verified copy is stored on this computer yet. Connect to the internet and try again."
	}
	return msg
}

// ---- plans -----------------------------------------------------------------

type planStep struct {
	Kind    string `json:"kind"` // source, runtime, model
	Summary string `json:"summary"`
	Bytes   int64  `json:"bytes"`
	Origin  string `json:"origin,omitempty"`
	Present bool   `json:"present"`
}

type installPlan struct {
	ID            string            `json:"plan"`
	App           string            `json:"app"`
	Name          string            `json:"name"`
	Version       string            `json:"version"`
	Current       string            `json:"current,omitempty"`
	Publisher     string            `json:"publisher"`
	License       string            `json:"license"`
	Model         *hub.Model        `json:"model"`
	Steps         []planStep        `json:"steps"`
	DownloadBytes int64             `json:"downloadBytes"`
	DiskNeeded    int64             `json:"diskNeededBytes"`
	DiskFree      int64             `json:"diskFreeBytes"`
	RAM           int64             `json:"ramBytes"`
	RecommendRAM  int64             `json:"recommendedRamBytes"`
	Capabilities  []string          `json:"capabilities"`
	Secrets       []string          `json:"secrets"`
	Evaluation    *hub.Evaluation   `json:"publisherEvaluation,omitempty"`
	Privacy       string            `json:"privacy"`
	Access        []string          `json:"access"`
	Storage       string            `json:"storage"`
	Warnings      []string          `json:"warnings"`
	Blockers      []string          `json:"blockers"`
	Imported      string            `json:"imported,omitempty"`
	Changelog     string            `json:"changelog,omitempty"`
	Gate          map[string]any    `json:"gate,omitempty"`
	expires       time.Time         `json:"-"`
	digest        string            `json:"-"`
	modelDigest   string            `json:"-"`
	sequence      int64             `json:"-"`
	from          string            `json:"-"` // an imported archive, verified again at install
	extra         map[string]string `json:"-"`
}

func (h *hubState) makePlan(ctx context.Context, l *hub.Loaded, a *hub.App, rel *hub.Release, from string) *installPlan {
	hw := hardware.Detect()
	pl := &installPlan{
		ID: randomID(), App: a.ID, Name: a.Name, Version: rel.Version, Publisher: a.Publisher, License: a.License,
		Model: rel.Model, RAM: hw.TotalRAMMB << 20, RecommendRAM: rel.RecommendedRAMBytes,
		Capabilities: rel.Capabilities, Secrets: rel.Secrets, Evaluation: rel.Evaluation, Changelog: rel.Changelog,
		Storage: hub.Root(h.home), DiskFree: hub.FreeBytes(h.home), Warnings: []string{}, Blockers: []string{}, Access: []string{},
		expires: time.Now().Add(planLifetime), sequence: l.Sequence, from: from,
	}
	if rel.Source != nil {
		pl.digest = rel.Source.Digest
	}
	if rel.Model != nil {
		pl.modelDigest = rel.Model.Digest
	}
	if e := rel.Evaluation; e != nil && e.MinPassed > 0 {
		pl.Gate = map[string]any{"minPassed": e.MinPassed, "total": e.Total, "required": e.Required}
	}
	if rec, _ := hub.Get(h.home, a.ID); rec != nil && rec.Current() {
		pl.Current = rec.Version
	}
	if !rel.Installable() {
		msg := fmt.Sprintf("%s %s is %s and cannot be installed.", a.Name, rel.Version, rel.Status)
		if rel.RevokedReason != "" {
			msg += " " + rel.RevokedReason
		}
		pl.Blockers = append(pl.Blockers, msg)
	}
	if rel.Source == nil || rel.Model == nil {
		pl.Blockers = append(pl.Blockers, "The catalog lists no source or model for this release.")
		return pl
	}
	srcStep := planStep{Kind: "source", Summary: "App source, verified against the signed catalog", Bytes: rel.Source.Bytes, Origin: hostOf(rel.Source.URL)}
	if from != "" {
		srcStep.Summary, srcStep.Origin, srcStep.Present = "App source from the file you chose, verified against the signed catalog", "", true
		pl.Imported = filepath.Base(from)
	}
	pl.Steps = append(pl.Steps, srcStep)
	eng := h.engineReady()
	if !eng.Ready {
		if rel, ok := runtimeinstall.HostRecommendation(); ok {
			ictx, cancel := context.WithTimeout(ctx, inspectTimeout)
			size := rel.SizeBytes
			if size == 0 {
				size = rel.InspectSize(ictx)
			}
			cancel()
			pl.Steps = append(pl.Steps, planStep{Kind: "runtime", Summary: fmt.Sprintf("Inference engine: %s %s, pinned by SHA-256", rel.Name, rel.Version), Bytes: size, Origin: "github.com"})
		} else {
			pl.Blockers = append(pl.Blockers, fmt.Sprintf("NexusRun has no tested inference engine for %s/%s.", runtime.GOOS, runtime.GOARCH))
		}
	} else {
		label := eng.Name
		if eng.Version != "" {
			label += " " + eng.Version
		}
		pl.Steps = append(pl.Steps, planStep{Kind: "runtime", Summary: "Inference engine: " + label + " (installed)", Present: true})
	}
	m := rel.Model
	ms := planStep{Kind: "model", Summary: fmt.Sprintf("Model: %s (%s license), pinned by SHA-256", m.Name, m.License), Bytes: m.Bytes, Origin: map[bool]string{true: "Ollama", false: "huggingface.co"}[m.IsOllama()]}
	if err := hub.ModelPresent(h.home, m); err == nil {
		ms.Present = true
	} else if m.IsOllama() {
		if _, lerr := exec.LookPath("ollama"); lerr != nil {
			pl.Blockers = append(pl.Blockers, "This release runs a model from Ollama, which is not installed on this computer.")
		} else {
			pl.Blockers = append(pl.Blockers, "Get its model first with: "+m.PullCommand())
		}
	}
	pl.Steps = append(pl.Steps, ms)
	for _, s := range pl.Steps {
		if !s.Present {
			pl.DownloadBytes += s.Bytes
		}
	}
	pl.DiskNeeded = pl.DownloadBytes + rel.Source.Bytes
	if pl.DiskFree >= 0 && pl.DiskFree < pl.DiskNeeded+diskHeadroom {
		pl.Blockers = append(pl.Blockers, fmt.Sprintf("This needs about %s of free space in %s and %s is free.", hub.Human(pl.DiskNeeded+diskHeadroom), h.home, hub.Human(pl.DiskFree)))
	}
	if pl.RAM > 0 && pl.RecommendRAM > 0 && pl.RAM < pl.RecommendRAM {
		pl.Warnings = append(pl.Warnings, fmt.Sprintf("This computer has %s of memory, less than the %s recommended. The app may be slow or fail to load its model.", hub.Human(pl.RAM), hub.Human(pl.RecommendRAM)))
	}
	// Studio grants the documents capability: the app reads only the
	// collections the person picks in its form. Anything else it cannot
	// grant yet.
	var ungranted []string
	for _, c := range rel.Capabilities {
		if c == "documents" {
			pl.Access = append(pl.Access, "Reads the documents you add to a collection and choose in its form. Their text is kept in NexusRun's folder on this computer; the original files are not copied, and nothing is sent anywhere.")
			continue
		}
		ungranted = append(ungranted, c)
	}
	ungranted = append(ungranted, rel.Secrets...)
	if len(ungranted) > 0 {
		pl.Blockers = append(pl.Blockers, "This app asks for access Studio does not grant yet ("+strings.Join(ungranted, ", ")+"). Install it with the nexus command instead.")
	}
	pl.Privacy = "Runs on this computer. Studio downloads only the files listed above and sends nothing about you, your files or your answers anywhere."
	return pl
}

func hostOf(u string) string {
	if i := strings.Index(u, "://"); i >= 0 {
		u = u[i+3:]
	}
	if i := strings.IndexAny(u, "/:"); i >= 0 {
		u = u[:i]
	}
	return u
}

func (h *hubState) keepPlan(pl *installPlan) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for id, old := range h.plans {
		if now.After(old.expires) {
			if old.from != "" {
				os.Remove(old.from)
			}
			delete(h.plans, id)
		}
	}
	h.plans[pl.ID] = pl
}

func (p *project) hubPlan(w http.ResponseWriter, r *http.Request) {
	var in struct {
		App     string `json:"app"`
		Version string `json:"version"`
	}
	if !decodeStrict(w, r, &in) {
		return
	}
	h := p.hub
	l, err := h.load(r.Context(), false)
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "%s", friendlyCatalogError(err))
		return
	}
	a, err := l.Find(in.App)
	if err != nil {
		fail(w, http.StatusNotFound, "%v", err)
		return
	}
	rel, err := a.Release(in.Version)
	if err != nil {
		fail(w, http.StatusNotFound, "%v", err)
		return
	}
	pl := h.makePlan(r.Context(), l, a, rel, "")
	h.keepPlan(pl)
	writeJSON(w, http.StatusOK, pl)
}

// hubImport takes an app source archive the person picked, finds the release
// in the verified catalog whose digest it has, and plans installing it from
// that file. Nothing about the file is trusted beyond its digest.
func (p *project) hubImport(w http.ResponseWriter, r *http.Request) {
	h := p.hub
	l, err := (hub.Source{Home: h.home, Location: h.catalog, Offline: true}).Load(r.Context())
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "Importing an app needs a verified Hub catalog on this computer. Open the Hub once while online, then try again.")
		return
	}
	// The archive arrives base64-encoded in JSON: the guard accepts only JSON
	// bodies, which a page on another site cannot send without asking first.
	var in struct {
		Name string `json:"name"`
		Data []byte `json:"data"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, hub.MaxSourceBytes/3*4+8<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			fail(w, http.StatusBadRequest, "That file is larger than an app source can be (%s).", hub.Human(hub.MaxSourceBytes))
		} else {
			fail(w, http.StatusBadRequest, "invalid request: %v", err)
		}
		return
	}
	if len(in.Data) > hub.MaxSourceBytes {
		fail(w, http.StatusBadRequest, "That file is larger than an app source can be (%s).", hub.Human(hub.MaxSourceBytes))
		return
	}
	if err := os.MkdirAll(hub.Root(h.home), 0o755); err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	tmp, err := os.CreateTemp(hub.Root(h.home), ".import-*.tar.gz")
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	keep := false
	defer func() {
		if !keep {
			os.Remove(tmp.Name())
		}
	}()
	_, err = tmp.Write(in.Data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	sum := sha256.Sum256(in.Data)
	n := int64(len(in.Data))
	digest := "sha256:" + hex.EncodeToString(sum[:])
	for i := range l.Apps {
		a := &l.Apps[i]
		for j := range a.Releases {
			rel := &a.Releases[j]
			if rel.Source != nil && rel.Source.Digest == digest && rel.Source.Bytes == n {
				pl := h.makePlan(r.Context(), l, a, rel, tmp.Name())
				pl.Imported = importName(in.Name)
				keep = true
				h.keepPlan(pl)
				writeJSON(w, http.StatusOK, pl)
				return
			}
		}
	}
	fail(w, http.StatusUnprocessableEntity, "That file is not the source of any release in the verified catalog (%s). It may be incomplete or not from the Hub, or it may be newer than the catalog this computer last verified: open the Hub while online to update it, then try again.", digest[:19]+"…")
}

// ---- jobs ------------------------------------------------------------------

type jobEvent struct {
	Seq     int    `json:"sequence"`
	Stage   string `json:"stage"`
	Status  string `json:"status"`
	Message string `json:"message"`
	Done    int64  `json:"bytesCompleted,omitempty"`
	Total   int64  `json:"bytesTotal,omitempty"`
	At      int64  `json:"at"`
}

type job struct {
	ID      string `json:"jobId"`
	Kind    string `json:"kind"`
	App     string `json:"app"`
	Version string `json:"version"`

	mu      sync.Mutex
	events  []jobEvent
	seq     int
	stage   string
	status  string // running, completed, failed, cancelled
	errMsg  string
	tests   *install.Tests
	started time.Time
	ended   time.Time
	cancel  context.CancelFunc
}

func (j *job) emit(stage, status, msg string, done, total int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.stage = stage
	// Byte counts for the same step update the last event instead of
	// growing the list.
	if n := len(j.events); n > 0 && (done > 0 || total > 0) {
		last := &j.events[n-1]
		if last.Stage == stage && last.Message == msg && last.Status == status {
			j.seq++
			last.Seq, last.Done, last.Total, last.At = j.seq, done, total, time.Now().UnixMilli()
			return
		}
	}
	j.seq++
	j.events = append(j.events, jobEvent{Seq: j.seq, Stage: stage, Status: status, Message: msg, Done: done, Total: total, At: time.Now().UnixMilli()})
	if len(j.events) > maxJobEvents {
		j.events = j.events[len(j.events)-maxJobEvents:]
	}
}

func (j *job) finish(status, msg string) {
	j.mu.Lock()
	if j.status == "running" {
		j.status, j.errMsg, j.ended = status, msg, time.Now()
	}
	j.mu.Unlock()
	stage := status
	if status == "completed" {
		msg = "Done"
	}
	j.emit(stage, status, msg, 0, 0)
}

func (h *hubState) startJob(kind, app, version string, fn func(ctx context.Context, j *job) error) (*job, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, j := range h.jobs {
		j.mu.Lock()
		running := j.status == "running"
		j.mu.Unlock()
		if running {
			return nil, fmt.Errorf("%s of %s is still running; wait for it to finish or stop it", j.Kind, j.App)
		}
	}
	ctx, cancel := context.WithCancel(h.ctx)
	j := &job{ID: randomID(), Kind: kind, App: app, Version: version, status: "running", started: time.Now(), cancel: cancel}
	// Old finished jobs are dropped; one at a time runs, so a handful is plenty.
	if len(h.jobs) > 20 {
		for id, old := range h.jobs {
			if old.status != "running" {
				delete(h.jobs, id)
			}
		}
	}
	h.jobs[j.ID] = j
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		defer cancel()
		err := fn(ctx, j)
		switch {
		case ctx.Err() != nil:
			j.finish("cancelled", "Stopped. Nothing was activated; anything already installed is unchanged.")
		case err != nil:
			j.finish("failed", err.Error())
		default:
			j.finish("completed", "")
		}
	}()
	return j, nil
}

// shutdown stops running jobs and waits briefly for them to clean up.
func (h *hubState) shutdown() {
	h.mu.Lock()
	for _, j := range h.jobs {
		j.cancel()
	}
	h.mu.Unlock()
	done := make(chan struct{})
	go func() { h.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
	}
}

func (h *hubState) busy() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, j := range h.jobs {
		j.mu.Lock()
		running := j.status == "running"
		j.mu.Unlock()
		if running {
			return true
		}
	}
	return false
}

func (p *project) hubJob(w http.ResponseWriter, r *http.Request) {
	h := p.hub
	h.mu.Lock()
	j := h.jobs[r.PathValue("id")]
	h.mu.Unlock()
	if j == nil {
		fail(w, http.StatusNotFound, "no such job; it may have finished before Studio restarted")
		return
	}
	after, _ := strconv.Atoi(r.URL.Query().Get("after"))
	j.mu.Lock()
	defer j.mu.Unlock()
	evs := []jobEvent{}
	for _, e := range j.events {
		if e.Seq > after {
			evs = append(evs, e)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"schemaVersion": 1, "jobId": j.ID, "kind": j.Kind, "app": j.App, "version": j.Version,
		"stage": j.stage, "status": j.status, "error": j.errMsg, "events": evs, "sequence": j.seq,
		"tests": j.tests, "startedAt": j.started, "elapsedMs": time.Since(j.started).Milliseconds(),
	})
}

func (p *project) hubJobCancel(w http.ResponseWriter, r *http.Request) {
	h := p.hub
	h.mu.Lock()
	j := h.jobs[r.PathValue("id")]
	h.mu.Unlock()
	if j == nil {
		fail(w, http.StatusNotFound, "no such job")
		return
	}
	j.cancel()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- install ---------------------------------------------------------------

func (p *project) hubInstall(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Plan string `json:"plan"`
	}
	if !decodeStrict(w, r, &in) {
		return
	}
	h := p.hub
	h.mu.Lock()
	pl := h.plans[in.Plan]
	if pl != nil {
		delete(h.plans, in.Plan)
	}
	h.mu.Unlock()
	if pl == nil || time.Now().After(pl.expires) {
		fail(w, http.StatusGone, "this install plan has expired; review it again")
		return
	}
	if len(pl.Blockers) > 0 {
		fail(w, http.StatusConflict, "%s", pl.Blockers[0])
		return
	}
	j, err := h.startJob("install", pl.App, pl.Version, func(ctx context.Context, j *job) error {
		if pl.from != "" {
			defer os.Remove(pl.from)
		}
		return h.install(ctx, j, pl)
	})
	if err != nil {
		fail(w, http.StatusConflict, "%v", err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"jobId": j.ID})
}

// install runs the pipeline: re-resolve the plan against the verified
// catalog, stage the source, prepare the engine and model, run the
// acceptance tests, and activate only if they meet the release's gate.
func (h *hubState) install(ctx context.Context, j *job, pl *installPlan) error {
	j.emit("resolve", "running", "Checking the plan against the verified catalog", 0, 0)
	l, err := (hub.Source{Home: h.home, Location: h.catalog, Offline: true}).Load(ctx)
	if err != nil {
		return fmt.Errorf("the verified catalog could not be read: %v", err)
	}
	a, err := l.Find(pl.App)
	if err != nil {
		return err
	}
	rel, err := a.Release(pl.Version)
	if err != nil {
		return err
	}
	// The plan the person approved must still be exactly this release.
	if rel.Source == nil || rel.Source.Digest != pl.digest || rel.Model == nil || rel.Model.Digest != pl.modelDigest {
		return errors.New("the catalog changed since this plan was made; review the install again")
	}
	if !rel.Installable() {
		return fmt.Errorf("%s %s is %s and cannot be installed", a.Name, rel.Version, rel.Status)
	}
	s, err := store.OpenRoot(h.home)
	if err != nil {
		return err
	}
	if free := hub.FreeBytes(h.home); free >= 0 && free < pl.DiskNeeded+diskHeadroom {
		return fmt.Errorf("not enough free space: about %s is needed and %s is free", hub.Human(pl.DiskNeeded+diskHeadroom), hub.Human(free))
	}

	stage := "download"
	if pl.from != "" {
		stage = "verify"
	}
	j.emit(stage, "running", "Getting the app source", 0, 0)
	in := &hub.Installer{Home: h.home, Progress: func(done, total int64) {
		j.emit("download", "running", "Downloading the app source", done, total)
	}, CheckModel: func(*hub.Model) error { return nil }}
	st, err := in.Begin(ctx, hub.Request{App: a, Release: rel, KeyID: l.KeyID, Catalog: l.Location, From: pl.from})
	if err != nil {
		return err
	}
	activated := false
	defer func() {
		if !activated {
			st.Discard()
		}
	}()
	dir := st.Dir
	if st.Same != nil {
		dir = st.Same.Dir
	}
	j.emit("verify", "completed", "Source matches the signed catalog ("+rel.Source.Digest[:19]+"…)", 0, 0)

	eng := h.engineReady()
	req := install.Request{Models: true, Runtime: !eng.Ready, RunTests: true}
	req.Progress = func(kind, message string, done, total int64) {
		switch kind {
		case "runtime":
			j.emit("prepare_runtime", "running", message, done, total)
		case "model":
			j.emit("prepare_model", "running", "Downloading "+rel.Model.Name, done, total)
		case "tests":
			j.emit("evaluate", "running", message, 0, 0)
		default:
			j.emit(kind, "running", message, done, total)
		}
	}
	j.emit("prepare_runtime", "running", "Checking the inference engine", 0, 0)
	result, err := install.Apply(ctx, s, dir, req)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	j.mu.Lock()
	j.tests = result.Tests
	j.mu.Unlock()
	for _, c := range result.Checks {
		if c.Status == install.ActionRequired || c.Status == install.Blocked {
			return fmt.Errorf("%s: %s", c.Summary, c.Detail)
		}
	}
	t := result.Tests
	if reason := t.GateFailure(); reason != "" {
		cur := "Nothing was activated."
		if rec, _ := hub.Get(h.home, a.ID); rec != nil && rec.Current() && rec.Version != rel.Version {
			cur = rec.Version + " stays active."
		}
		return fmt.Errorf("%s %s did not pass its acceptance tests on this computer (%s). %s", a.Name, rel.Version, reason, cur)
	}
	ev := t.HubEvaluation(rel.Model.Digest, h.runtimeName())
	j.emit("activate", "running", "Activating "+rel.Version, 0, 0)
	if _, err := in.Activate(st, ev); err != nil {
		return err
	}
	activated = true
	return nil
}

// runtimeName is the inference engine an acceptance run used, for the
// installed version's record.
func (h *hubState) runtimeName() string {
	if e := h.engineReady(); e.Ready {
		return strings.TrimSpace(e.Name + " " + e.Version)
	}
	return ""
}

// ---- my apps ---------------------------------------------------------------

type installedView struct {
	hub.Installed
	Name            string `json:"name"`
	Summary         string `json:"summary"`
	UpdateAvailable string `json:"updateAvailable,omitempty"`
	Ready           bool   `json:"ready"`
	Problem         string `json:"problem,omitempty"`
	Revoked         string `json:"revoked,omitempty"`
	ModelOrigin     string `json:"modelOrigin,omitempty"`
}

func (h *hubState) view(ctx context.Context, rec hub.Installed, l *hub.Loaded, eng engineState) installedView {
	v := installedView{Installed: rec, Name: rec.ID, Ready: true}
	if l != nil {
		if a, err := l.Find(rec.ID); err == nil {
			v.Name, v.Summary = a.Name, a.Summary
			if latest := a.Latest(); latest != nil && hub.CompareVersions(latest.Version, rec.Version) > 0 {
				v.UpdateAvailable = latest.Version
			}
			if r, err := a.Release(rec.Version); err == nil && r.Status == hub.StatusRevoked {
				v.Revoked = "This version was revoked by its publisher."
				if r.RevokedReason != "" {
					v.Revoked += " " + r.RevokedReason
				}
			}
		}
	}
	if rec.ModelSource != "" {
		m := &hub.Model{Source: rec.ModelSource, Digest: rec.ModelDigest, Bytes: rec.ModelBytes, Name: rec.ModelSource}
		v.ModelOrigin = m.Origin()
		if err := hub.ModelPresent(h.home, m); err != nil {
			v.Ready, v.Problem = false, "Its model is missing. Install the app again to download it."
		}
	}
	if !eng.Ready && v.Ready {
		v.Ready, v.Problem = false, "No inference engine is installed. Install the app again to download one."
	}
	if err := rec.Verify(); err != nil {
		v.Ready, v.Problem = false, err.Error()
	}
	if v.Revoked != "" {
		v.Ready = false
	}
	return v
}

func (p *project) hubApps(w http.ResponseWriter, r *http.Request) {
	h := p.hub
	list, err := hub.List(h.home)
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	l, _ := (hub.Source{Home: h.home, Location: h.catalog, Offline: true}).Load(r.Context())
	eng := h.engineReady()
	out := []installedView{}
	for _, rec := range list {
		if !rec.Current() {
			out = append(out, installedView{Installed: rec, Name: rec.ID, Problem: "Installed by an older NexusRun. Install it again from the Hub."})
			continue
		}
		out = append(out, h.view(r.Context(), rec, l, eng))
	}
	writeJSON(w, http.StatusOK, map[string]any{"apps": out})
}

func (h *hubState) installed(ctx context.Context, id string) (*hub.Installed, error) {
	rec, err := hub.Get(h.home, id)
	if err != nil {
		return nil, err
	}
	if rec == nil || !rec.Current() {
		return nil, fmt.Errorf("%s is not installed", id)
	}
	return rec, nil
}

func (p *project) hubAppTest(w http.ResponseWriter, r *http.Request) {
	var in struct {
		App string `json:"app"`
	}
	if !decodeStrict(w, r, &in) {
		return
	}
	h := p.hub
	rec, err := h.installed(r.Context(), in.App)
	if err != nil {
		fail(w, http.StatusNotFound, "%v", err)
		return
	}
	j, err := h.startJob("test", rec.ID, rec.Version, func(ctx context.Context, j *job) error {
		if err := rec.Verify(); err != nil {
			return err
		}
		s, err := store.OpenRoot(h.home)
		if err != nil {
			return err
		}
		eng := h.engineReady()
		j.emit("evaluate", "running", "Running the acceptance tests", 0, 0)
		res, err := install.Apply(ctx, s, rec.Dir, install.Request{RunTests: true, Models: true, Runtime: !eng.Ready, Progress: func(kind, msg string, done, total int64) {
			stage := map[string]string{"runtime": "prepare_runtime", "model": "prepare_model"}[kind]
			if stage == "" {
				stage, done, total = "evaluate", 0, 0
			}
			j.emit(stage, "running", msg, done, total)
		}})
		if err != nil {
			return err
		}
		j.mu.Lock()
		j.tests = res.Tests
		j.mu.Unlock()
		if res.Tests == nil || res.Tests.Status == install.Skipped {
			return errors.New("this app has no acceptance tests")
		}
		ev := res.Tests.HubEvaluation(rec.ModelDigest, h.runtimeName())
		if _, err := hub.SetEvaluation(h.home, rec.ID, rec.Version, ev); err != nil {
			return err
		}
		if !ev.GatePassed {
			return fmt.Errorf("the acceptance tests did not pass on this computer: %s", strings.Join(ev.Reasons, "; "))
		}
		return nil
	})
	if err != nil {
		fail(w, http.StatusConflict, "%v", err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"jobId": j.ID})
}

func (p *project) hubRollback(w http.ResponseWriter, r *http.Request) {
	var in struct {
		App string `json:"app"`
	}
	if !decodeStrict(w, r, &in) {
		return
	}
	if p.hub.busy() {
		fail(w, http.StatusConflict, "an install or test is running; wait for it to finish")
		return
	}
	rec, err := hub.Rollback(p.hub.home, in.App)
	if err != nil {
		fail(w, http.StatusConflict, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (p *project) hubRemove(w http.ResponseWriter, r *http.Request) {
	var in struct {
		App string `json:"app"`
	}
	if !decodeStrict(w, r, &in) {
		return
	}
	if p.hub.busy() {
		fail(w, http.StatusConflict, "an install or test is running; wait for it to finish")
		return
	}
	if err := hub.Remove(p.hub.home, in.App); err != nil {
		fail(w, http.StatusConflict, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- using an app ----------------------------------------------------------

// openApp returns an installed app that may run: files as verified, model
// present, and not revoked according to the catalog stored on this computer.
func (h *hubState) openApp(ctx context.Context, id string) (*hub.Installed, *appui.Descriptor, installedView, error) {
	rec, err := h.installed(ctx, id)
	if err != nil {
		return nil, nil, installedView{}, err
	}
	l, _ := (hub.Source{Home: h.home, Location: rec.Catalog, Offline: true}).Load(ctx)
	v := h.view(ctx, *rec, l, h.engineReady())
	d, derr := appui.Load(rec.Dir)
	if derr != nil {
		return rec, nil, v, fmt.Errorf("this app's form cannot be shown: %v", derr)
	}
	if d == nil {
		d = appui.Generic(v.Name)
	}
	return rec, d, v, nil
}

func (p *project) hubApp(w http.ResponseWriter, r *http.Request) {
	rec, d, v, err := p.hub.openApp(r.Context(), r.URL.Query().Get("app"))
	if rec == nil {
		fail(w, http.StatusNotFound, "%v", err)
		return
	}
	out := map[string]any{"app": v, "ui": d}
	if err != nil {
		out["ui"], out["uiError"] = nil, err.Error()
	}
	writeJSON(w, http.StatusOK, out)
}

func (p *project) hubSample(w http.ResponseWriter, r *http.Request) {
	rec, d, _, err := p.hub.openApp(r.Context(), r.URL.Query().Get("app"))
	if err != nil || d == nil {
		fail(w, http.StatusNotFound, "%v", err)
		return
	}
	text, err := d.ReadSample(rec.Dir, r.URL.Query().Get("label"))
	if err != nil {
		fail(w, http.StatusNotFound, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"text": text})
}

// hubReport returns the saved acceptance report behind an installed
// version's evaluation.
func (p *project) hubReport(w http.ResponseWriter, r *http.Request) {
	h := p.hub
	rec, err := h.installed(r.Context(), r.URL.Query().Get("app"))
	if err != nil {
		fail(w, http.StatusNotFound, "%v", err)
		return
	}
	if rec.Evaluation == nil || rec.Evaluation.Record == "" {
		fail(w, http.StatusNotFound, "no acceptance run is recorded for this version on this computer")
		return
	}
	rep, err := eval.LoadRecord(&store.Store{Root: h.home}, rec.Evaluation.Record)
	if err != nil {
		fail(w, http.StatusNotFound, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"evaluation": rec.Evaluation, "report": rep})
}

func (p *project) hubRun(w http.ResponseWriter, r *http.Request) {
	var in struct {
		App    string                 `json:"app"`
		Values map[string]appui.Value `json:"values"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, appui.MaxInputBytes*2+maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		fail(w, http.StatusBadRequest, "invalid request: %v", err)
		return
	}
	h := p.hub
	rec, d, v, err := h.openApp(r.Context(), in.App)
	if err != nil {
		fail(w, http.StatusNotFound, "%v", err)
		return
	}
	if !v.Ready {
		msg := v.Problem
		if v.Revoked != "" {
			msg = v.Revoked + " Update it from the Hub."
		}
		fail(w, http.StatusConflict, "%s", msg)
		return
	}
	b, err := d.Bind(in.Values)
	if err != nil {
		fail(w, http.StatusBadRequest, "%v", err)
		return
	}
	if !p.busy.CompareAndSwap(false, true) {
		fail(w, http.StatusConflict, "something is already running; wait for it to finish or stop it")
		return
	}
	defer p.busy.Store(false)

	// A documents app answers from the chosen collection. The question
	// goes on standard input, not the command line.
	if b.Collection != "" {
		ctx, cancel := context.WithTimeout(r.Context(), appRunTimeout)
		defer cancel()
		start := time.Now()
		ans, err := p.askCollection(ctx, rec.Dir, b.Collection, b.Prompt)
		if r.Context().Err() != nil {
			return // the page stopped the run
		}
		if err != nil {
			fail(w, http.StatusUnprocessableEntity, "%v", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"version": rec.Version, "tookMs": time.Since(start).Milliseconds(), "model": rec.ModelSource, "answer": ans})
		return
	}

	// Inputs go in private files, never on the command line, where other
	// accounts on this computer could read them.
	tmp, err := os.MkdirTemp("", "studio-app-*")
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	defer os.RemoveAll(tmp)
	tokens := d.MaxTokens
	if tokens <= 0 {
		tokens = defaultTokens * 2
	}
	args := []string{"run", rec.Dir, "--json", "-n", strconv.Itoa(tokens)}
	if b.Prompt != "" {
		pf := filepath.Join(tmp, "prompt.txt")
		if err := os.WriteFile(pf, []byte(b.Prompt), 0o600); err != nil {
			fail(w, http.StatusInternalServerError, "%v", err)
			return
		}
		args = append(args, "--prompt-file", pf)
	}
	if b.Input != nil {
		inDir := filepath.Join(tmp, "in")
		if err := os.Mkdir(inDir, 0o700); err != nil {
			fail(w, http.StatusInternalServerError, "%v", err)
			return
		}
		f := filepath.Join(inDir, b.InputName)
		if err := os.WriteFile(f, b.Input, 0o600); err != nil {
			fail(w, http.StatusInternalServerError, "%v", err)
			return
		}
		args = append(args, "--input", f)
		if b.MaxBytes > 0 {
			args = append(args, "--input-max-bytes", strconv.Itoa(b.MaxBytes))
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), appRunTimeout)
	defer cancel()
	start := time.Now()
	cmd := p.command(ctx, tmp, args...)
	var stdout limitedBuffer
	stdout.limit = maxAppOutput
	stderr := &tailWriter{}
	cmd.Stdout, cmd.Stderr = &stdout, stderr
	runErr := cmd.Run()
	took := time.Since(start).Milliseconds()
	if ctx.Err() == context.DeadlineExceeded {
		fail(w, http.StatusGatewayTimeout, "no answer within %s", appRunTimeout)
		return
	}
	if r.Context().Err() != nil {
		return // the page stopped the run
	}
	if runErr != nil {
		msg := stderr.tail()
		if msg == "" {
			msg = runErr.Error()
		}
		fail(w, http.StatusUnprocessableEntity, "%s", msg)
		return
	}
	var res map[string]any
	if err := json.Unmarshal(stdout.buf, &res); err != nil {
		fail(w, http.StatusInternalServerError, "the app ran but its answer could not be read")
		return
	}
	keep := map[string]any{"version": rec.Version, "tookMs": took, "model": rec.ModelSource}
	for _, k := range []string{"text", "backend", "device", "tokens_out", "eval_tokens_per_sec", "load_ms", "total_ms", "line_check"} {
		if v, ok := res[k]; ok {
			keep[k] = v
		}
	}
	writeJSON(w, http.StatusOK, keep)
}

type limitedBuffer struct {
	buf   []byte
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if len(b.buf)+len(p) > b.limit {
		return 0, errors.New("the answer is too large")
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

// hubSave writes an answer the person chose to keep into their Downloads
// folder (or home folder) under a new name. The page supplies only the text;
// the folder and name are chosen here, and nothing is ever overwritten.
func (p *project) hubSave(w http.ResponseWriter, r *http.Request) {
	var in struct {
		App  string `json:"app"`
		Text string `json:"text"`
	}
	if !decodeStrict(w, r, &in) {
		return
	}
	rec, err := p.hub.installed(r.Context(), in.App)
	if err != nil {
		fail(w, http.StatusNotFound, "%v", err)
		return
	}
	if strings.TrimSpace(in.Text) == "" {
		fail(w, http.StatusBadRequest, "there is nothing to save")
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	dir := filepath.Join(home, "Downloads")
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		dir = home
	}
	slug := rec.ID[strings.LastIndex(rec.ID, "/")+1:]
	base := slug + "-" + time.Now().Format("2006-01-02-150405")
	for i := 0; i < 100; i++ {
		name := base + ".txt"
		if i > 0 {
			name = fmt.Sprintf("%s-%d.txt", base, i)
		}
		path := filepath.Join(dir, name)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			fail(w, http.StatusInternalServerError, "could not save: %v", err)
			return
		}
		_, werr := f.WriteString(strings.TrimRight(in.Text, "\n") + "\n")
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			os.Remove(path)
			fail(w, http.StatusInternalServerError, "could not save: %v", werr)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"path": path})
		return
	}
	fail(w, http.StatusConflict, "could not find a free file name in %s", dir)
}

// decodeStrict reads a JSON request body and refuses fields it does not know.
func decodeStrict(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "invalid request: %v", err)
		return false
	}
	return true
}

// importName is the chosen file's name for display: its last element, at most
// 80 characters of plain text.
func importName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	if name == "." || name == "/" || name == "" {
		return "the file you chose"
	}
	if len([]rune(name)) > 80 {
		name = string([]rune(name)[:80]) + "…"
	}
	return name
}
