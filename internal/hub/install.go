package hub

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/verdictlayer/nexusrun/internal/appui"
	"github.com/verdictlayer/nexusrun/internal/manifest"
	"github.com/verdictlayer/nexusrun/internal/store"
)

// maxSourceEntries bounds the files in a unit source archive.
const maxSourceEntries = 2000

// Installed is the local record of an active app version. Its presence is
// what makes a version active: it is written last, atomically, after the
// version directory is complete and verified.
type Installed struct {
	ID           string    `json:"id"`
	Version      string    `json:"version"`
	UnitRef      string    `json:"unitRef"`
	SourceDigest string    `json:"sourceDigest"`
	ModelSource  string    `json:"modelSource,omitempty"`
	ModelDigest  string    `json:"modelDigest,omitempty"`
	ModelBytes   int64     `json:"modelBytes,omitempty"`
	Dir          string    `json:"dir"` // the unit source: nexus.yaml and its files
	CatalogKey   string    `json:"catalogKey"`
	Catalog      string    `json:"catalog"` // where the catalog came from, for revocation checks
	InstalledAt  time.Time `json:"installedAt"`
	// Tree is the digest of every file in Dir, taken when the source was
	// verified, so a changed or missing file is noticed before the app runs.
	Tree string `json:"tree,omitempty"`
	// Evaluation is the acceptance run that let this version become active
	// on this computer, when one ran.
	Evaluation *LocalEvaluation `json:"evaluation,omitempty"`
	// Previous is the version that was active before this one. Its files
	// are kept so it can be restored with Rollback.
	Previous *Installed `json:"previous,omitempty"`
}

// LocalEvaluation is an acceptance run on this computer.
type LocalEvaluation struct {
	Record      string    `json:"record,omitempty"` // saved `nexus eval` report ID
	Suite       string    `json:"suite"`
	Passed      int       `json:"passed"`
	Total       int       `json:"total"`
	GatePassed  bool      `json:"gatePassed"`
	MinPassed   int       `json:"minPassed"`
	Required    []string  `json:"required,omitempty"`
	Reasons     []string  `json:"reasons,omitempty"`
	Failed      []string  `json:"failed,omitempty"`
	Backend     string    `json:"backend"`
	Device      string    `json:"device"`
	Runtime     string    `json:"runtime,omitempty"` // inference runtime and version
	ModelDigest string    `json:"modelDigest,omitempty"`
	RanAt       time.Time `json:"ranAt"`
}

// Current reports whether the record was written by this installer. Older
// NexusRun releases installed per-platform bundles instead of unit sources.
func (i *Installed) Current() bool {
	if i.SourceDigest == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(i.Dir, "nexus.yaml"))
	return err == nil
}

// Installer installs app sources into the Hub directory.
type Installer struct {
	Home     string
	Client   *http.Client
	Progress func(done, total int64)
	Logf     func(format string, args ...any)
	// CheckModel confirms the release's model is on this computer.
	// Nil means LocalModel.
	CheckModel func(*Model) error
}

// ErrModelMissing reports a model that has to be downloaded before the app
// can run.
var ErrModelMissing = errors.New("the model is not on this computer")

// ModelPresent reports whether the release's model, with its pinned digest,
// is on this computer: in Ollama for an Ollama model, in the NexusRun store
// under home for a Hugging Face one.
func ModelPresent(home string, m *Model) error {
	if m.IsOllama() {
		return LocalModel(m)
	}
	s := &store.Store{Root: home}
	if _, ok := s.Cached(m.Source, m.Digest); ok {
		return nil
	}
	return fmt.Errorf("%w: %s (%s) downloads from Hugging Face", ErrModelMissing, m.Name, human(m.Bytes))
}

// LocalModel checks that Ollama on this computer holds the model with the
// pinned digest, and says how to get it when it does not. A Hugging Face
// model is checked in the default NexusRun store.
func LocalModel(m *Model) error {
	if !m.IsOllama() {
		s, err := store.Open()
		if err != nil {
			return err
		}
		return ModelPresent(s.Root, m)
	}
	_, err := store.ResolvePinnedOllama(m.OllamaRef(), m.Digest)
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "is not on this computer") {
		size := ""
		if m.Bytes > 0 {
			size = ", " + Human(m.Bytes)
		}
		return fmt.Errorf("this app runs %s (%s%s), which is not on this computer; download it first with:\n  %s", m.Name, m.OllamaRef(), size, m.PullCommand())
	}
	return err
}

func (in *Installer) logf(f string, a ...any) {
	if in.Logf != nil {
		in.Logf(f, a...)
	}
}

func appDir(home, id string) string { return filepath.Join(Root(home), "apps", filepath.FromSlash(id)) }

// Get returns the installed record for id, or nil when it is not installed.
func Get(home, id string) (*Installed, error) {
	b, err := os.ReadFile(filepath.Join(appDir(home, id), "installed.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec Installed
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil, fmt.Errorf("installed record for %s is unreadable: %w", id, err)
	}
	inside := func(r *Installed) bool {
		return r.ID == id && strings.HasPrefix(r.Dir, appDir(home, id)+string(os.PathSeparator))
	}
	if !inside(&rec) || (rec.Previous != nil && (!inside(rec.Previous) || rec.Previous.Previous != nil)) {
		return nil, fmt.Errorf("installed record for %s does not match its location", id)
	}
	return &rec, nil
}

// Verify checks the installed files against the tree digest taken when they
// were verified. Records written before tree digests existed pass.
func (i *Installed) Verify() error {
	if !i.Current() {
		return fmt.Errorf("%s@%s is missing files; install it again", i.ID, i.Version)
	}
	if i.Tree == "" {
		return nil
	}
	got, err := TreeDigest(i.Dir)
	if err != nil {
		return fmt.Errorf("%s@%s: %w", i.ID, i.Version, err)
	}
	if got != i.Tree {
		return fmt.Errorf("%s@%s has files that differ from the verified release; install it again to repair it", i.ID, i.Version)
	}
	return nil
}

// TreeDigest hashes every regular file under dir with its relative path, in
// a fixed order. Links and special files are refused: a verified source has
// none.
func TreeDigest(dir string) (string, error) {
	type entry struct{ rel, sum string }
	var entries []entry
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", p)
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		entries = append(entries, entry{filepath.ToSlash(rel), hex.EncodeToString(h.Sum(nil))})
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })
	h := sha256.New()
	for _, e := range entries {
		fmt.Fprintf(h, "%s\x00%s\n", e.rel, e.sum)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// List returns every installed app.
func List(home string) ([]Installed, error) {
	matches, _ := filepath.Glob(filepath.Join(Root(home), "apps", "*", "*", "installed.json"))
	var out []Installed
	for _, m := range matches {
		rel, _ := filepath.Rel(filepath.Join(Root(home), "apps"), filepath.Dir(m))
		rec, err := Get(home, filepath.ToSlash(rel))
		if err != nil || rec == nil {
			continue
		}
		out = append(out, *rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Request is one install.
type Request struct {
	App     *App
	Release *Release
	KeyID   string
	Catalog string
	// From is a source archive already on this computer. It is verified
	// exactly like a download.
	From string
}

// Staged is a verified release unpacked beside the active version, not yet
// active. While it exists it holds the Hub lock, so nothing else installs,
// updates or removes apps until it is activated or discarded.
type Staged struct {
	App     *App
	Release *Release
	KeyID   string
	Catalog string
	// Dir is the unpacked, verified unit source. It is empty when Same is
	// set.
	Dir  string
	Tree string
	// Same is the active record when this exact release is already active;
	// nothing was staged.
	Same *Installed

	home   string
	unlock func()
}

// Install downloads (or reads), verifies and activates a release. A failure
// at any step leaves the previously active version untouched.
func (in *Installer) Install(ctx context.Context, rq Request) (*Installed, bool, error) {
	r := rq.Release
	if !r.Installable() {
		return nil, false, fmt.Errorf("%s@%s is %s and cannot be installed", rq.App.ID, r.Version, r.Status)
	}
	if r.Source == nil || r.Model == nil {
		return nil, false, fmt.Errorf("%s@%s has no source or model in the catalog", rq.App.ID, r.Version)
	}
	// The app is useless without its model. Pulling an Ollama model is the
	// user's step: check before downloading anything.
	check := in.CheckModel
	if check == nil {
		check = func(m *Model) error { return ModelPresent(in.Home, m) }
	}
	if rq.From != "" {
		// A file the user handed over is checked first, whatever else
		// happens: being told about a missing model or "already installed"
		// for a corrupt copy would hide the fact that the copy is bad.
		if err := verifyFile(rq.From, r.Source); err != nil {
			return nil, false, err
		}
	}
	if err := check(r.Model); err != nil {
		return nil, false, err
	}
	st, err := in.Begin(ctx, rq)
	if err != nil {
		return nil, false, err
	}
	if st.Same != nil {
		st.Discard()
		return st.Same, false, nil
	}
	rec, err := in.Activate(st, nil)
	if err != nil {
		return nil, false, err
	}
	return rec, true, nil
}

// Begin takes the Hub lock, then downloads (or reads) and verifies a
// release's source and unpacks it into a staging directory. The caller then
// prepares and tests it, and calls Activate or Discard; one of them must be
// called to release the lock.
func (in *Installer) Begin(ctx context.Context, rq Request) (*Staged, error) {
	r := rq.Release
	if !r.Installable() {
		return nil, fmt.Errorf("%s@%s is %s and cannot be installed", rq.App.ID, r.Version, r.Status)
	}
	if r.Source == nil || r.Model == nil {
		return nil, fmt.Errorf("%s@%s has no source or model in the catalog", rq.App.ID, r.Version)
	}
	unlock, err := lock(Root(in.Home))
	if err != nil {
		return nil, err
	}
	st := &Staged{App: rq.App, Release: r, KeyID: rq.KeyID, Catalog: rq.Catalog, home: in.Home, unlock: unlock}
	ok := false
	defer func() {
		if !ok {
			st.Discard()
		}
	}()
	if rq.From != "" {
		if err := verifyFile(rq.From, r.Source); err != nil {
			return nil, err
		}
	}
	dir := appDir(in.Home, rq.App.ID)
	// Holding the lock, nothing else is staging: anything left in a stage
	// directory is debris from an interrupted install.
	ReclaimStaging(in.Home, rq.App.ID)
	cur, err := Get(in.Home, rq.App.ID)
	if err != nil {
		return nil, err
	}
	if cur != nil && cur.Current() && cur.Version == r.Version {
		// Versions are immutable. The same version with different bytes is
		// either a publishing mistake or tampering, and neither should
		// replace what is installed.
		if cur.SourceDigest != r.Source.Digest {
			return nil, fmt.Errorf("%s@%s was installed with source %s, but the catalog now names %s; a published version must never change, so it is not replaced",
				rq.App.ID, r.Version, cur.SourceDigest, r.Source.Digest)
		}
		if cur.Verify() == nil {
			st.Same = cur
			ok = true
			return st, nil
		}
		// Files changed since they were verified: stage a fresh copy.
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	archive, name := rq.From, filepath.Base(rq.From)
	if archive == "" {
		name = path.Base(r.Source.URL)
		if archive, err = in.download(ctx, dir, r.Source); err != nil {
			return nil, err
		}
		defer os.Remove(archive)
	}
	stage, err := os.MkdirTemp(dir, ".stage-")
	if err != nil {
		return nil, err
	}
	st.Dir = stage
	in.logf("verifying and unpacking %s", name)
	if err := Extract(archive, stage, MaxSourceBytes); err != nil {
		return nil, err
	}
	if err := CheckSource(stage, r); err != nil {
		return nil, err
	}
	if err := sealReleaseFiles(stage); err != nil {
		return nil, err
	}
	if st.Tree, err = TreeDigest(stage); err != nil {
		return nil, err
	}
	ok = true
	return st, nil
}

// Discard deletes the staged source, if any, and releases the lock.
func (st *Staged) Discard() {
	if st.Dir != "" {
		_ = removeTree(st.Dir)
		st.Dir = ""
	}
	if st.unlock != nil {
		st.unlock()
		st.unlock = nil
	}
}

// Activate makes a staged release the active version and releases the lock.
// The version it replaces is kept as Previous for Rollback; the one before
// that is deleted. ev, when not nil, is the acceptance run that justified
// activation.
func (in *Installer) Activate(st *Staged, ev *LocalEvaluation) (*Installed, error) {
	defer st.Discard()
	if st.unlock == nil {
		return nil, errors.New("this staged release was already activated or discarded")
	}
	if st.Same != nil {
		if ev == nil {
			return st.Same, nil
		}
		rec := *st.Same
		rec.Evaluation = ev
		if err := writeJSON(filepath.Join(appDir(in.Home, st.App.ID), "installed.json"), &rec); err != nil {
			return nil, err
		}
		return &rec, nil
	}
	r := st.Release
	dir := appDir(in.Home, st.App.ID)
	cur, err := Get(in.Home, st.App.ID)
	if err != nil {
		return nil, err
	}
	final := filepath.Join(dir, r.Version)
	var prev *Installed
	if cur != nil && cur.Current() && cur.Dir != final {
		p := *cur
		p.Previous = nil
		prev = &p
	}
	// A leftover directory for this version that is not active is debris
	// from an earlier failed attempt, an older install format, or the
	// rollback copy of the same version.
	if err := removeTree(final); err != nil {
		return nil, err
	}
	if err := os.Rename(st.Dir, final); err != nil {
		return nil, err
	}
	st.Dir = ""
	rec := &Installed{
		ID: st.App.ID, Version: r.Version, UnitRef: r.UnitRef, SourceDigest: r.Source.Digest,
		ModelSource: r.Model.Source, ModelDigest: r.Model.Digest, ModelBytes: r.Model.Bytes,
		Dir: final, CatalogKey: st.KeyID, Catalog: st.Catalog, InstalledAt: time.Now().UTC(),
		Tree: st.Tree, Evaluation: ev, Previous: prev,
	}
	if err := writeJSON(filepath.Join(dir, "installed.json"), rec); err != nil {
		return nil, err
	}
	// Only now that the new version is active is anything removed: every
	// version directory other than the active one and the one kept for
	// rollback.
	keep := map[string]bool{final: true}
	if prev != nil {
		keep[prev.Dir] = true
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && !keep[p] {
				_ = removeTree(p)
			}
		}
	}
	return rec, nil
}

// ReclaimStaging deletes stage directories and partial downloads an
// interrupted install left behind. Call it only while holding the Hub lock,
// or when no install can be running.
func ReclaimStaging(home, id string) {
	dir := appDir(home, id)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".stage-") || strings.HasPrefix(e.Name(), ".download-") {
			_ = removeTree(filepath.Join(dir, e.Name()))
		}
	}
}

// Rollback makes the previous version active again and keeps the current one
// as its Previous, so a rollback can itself be undone.
func Rollback(home, id string) (*Installed, error) {
	unlock, err := lock(Root(home))
	if err != nil {
		return nil, err
	}
	defer unlock()
	cur, err := Get(home, id)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		return nil, fmt.Errorf("%s is not installed", id)
	}
	if cur.Previous == nil {
		return nil, fmt.Errorf("%s has no earlier version to go back to", id)
	}
	back := *cur.Previous
	if err := back.Verify(); err != nil {
		return nil, fmt.Errorf("the earlier version cannot be restored: %w", err)
	}
	now := *cur
	now.Previous = nil
	back.Previous = &now
	if err := writeJSON(filepath.Join(appDir(home, id), "installed.json"), &back); err != nil {
		return nil, err
	}
	return &back, nil
}

// SetEvaluation records an acceptance run against the active version.
func SetEvaluation(home, id, version string, ev *LocalEvaluation) (*Installed, error) {
	unlock, err := lock(Root(home))
	if err != nil {
		return nil, err
	}
	defer unlock()
	cur, err := Get(home, id)
	if err != nil {
		return nil, err
	}
	if cur == nil || cur.Version != version {
		return nil, fmt.Errorf("%s@%s is not the active version", id, version)
	}
	cur.Evaluation = ev
	if err := writeJSON(filepath.Join(appDir(home, id), "installed.json"), cur); err != nil {
		return nil, err
	}
	return cur, nil
}

// CheckSource confirms an unpacked unit source is the release the signed
// catalog describes: the unit it names, the model it pins, and nothing a Hub
// app may not do.
func CheckSource(dir string, r *Release) error {
	m, err := manifest.Load(dir)
	if err != nil {
		return fmt.Errorf("app source: %w", err)
	}
	var problems []string
	if m.Ref() != r.UnitRef {
		problems = append(problems, fmt.Sprintf("source is unit %s, the catalog says %s", m.Ref(), r.UnitRef))
	}
	switch {
	case len(m.Models) != 1:
		problems = append(problems, fmt.Sprintf("source declares %d models, the catalog lists one", len(m.Models)))
	default:
		mod := m.Models[0]
		digest := mod.SHA256
		if digest != "" && !strings.HasPrefix(digest, "sha256:") {
			digest = "sha256:" + digest
		}
		if mod.Source != r.Model.Source || digest != r.Model.Digest {
			problems = append(problems, fmt.Sprintf("source uses %s (%s), the catalog says %s (%s)", mod.Source, digest, r.Model.Source, r.Model.Digest))
		}
	}
	if m.Entrypoint.Type != "chat" {
		problems = append(problems, "Hub apps are chat agents; the source's entrypoint is "+m.Entrypoint.Type)
	}
	if len(m.Tools) > 0 || len(m.MCPServers) > 0 {
		problems = append(problems, "Hub apps have no tools or MCP servers; the source declares some")
	}
	if len(m.Secrets) > 0 {
		problems = append(problems, "Hub apps need no secrets; the source declares some")
	}
	// The catalog's capabilities are what the user agrees to before
	// install, so the source may not ask for more, or anything else.
	want := slices.Sorted(slices.Values(r.Capabilities))
	got := slices.Sorted(slices.Values(m.Capabilities))
	if !slices.Equal(want, got) {
		problems = append(problems, fmt.Sprintf("source declares capabilities [%s], the catalog lists [%s]", strings.Join(got, ", "), strings.Join(want, ", ")))
	}
	ui, err := appui.Load(dir)
	if err != nil {
		problems = append(problems, err.Error())
	}
	// A documents app is used by choosing a collection; any other app
	// cannot offer one.
	docsApp := slices.Contains(m.Capabilities, "documents")
	switch hasCollection := err == nil && ui != nil && ui.CollectionInput() != nil; {
	case docsApp && !hasCollection:
		problems = append(problems, "an app with the documents capability needs an app-ui.yaml with a collection input")
	case !docsApp && hasCollection:
		problems = append(problems, "app-ui.yaml offers a collection, but the app does not declare the documents capability")
	}
	if len(problems) > 0 {
		return fmt.Errorf("app source does not match the signed catalog: %s", strings.Join(problems, "; "))
	}
	return nil
}

// Remove deletes an installed app: its source and nothing else. Run history
// and the model in Ollama are not touched.
func Remove(home, id string) error {
	unlock, err := lock(Root(home))
	if err != nil {
		return err
	}
	defer unlock()
	rec, err := Get(home, id)
	if err != nil {
		return err
	}
	if rec == nil {
		return fmt.Errorf("%s is not installed", id)
	}
	dir := appDir(home, id)
	// Drop the record first: an interrupted removal then leaves debris,
	// never an app that claims to be installed but is half deleted.
	if err := os.Remove(filepath.Join(dir, "installed.json")); err != nil {
		return err
	}
	if err := removeTree(dir); err != nil {
		return err
	}
	_ = os.Remove(filepath.Dir(dir)) // the publisher directory, if now empty
	return nil
}

// removeTree deletes a directory tree whose files may be read-only. On
// Windows a read-only file cannot be deleted until it is made writable.
func removeTree(dir string) error {
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			_ = os.Chmod(p, 0o644)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

func (in *Installer) client() *http.Client {
	if in.Client != nil {
		return in.Client
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		},
		CheckRedirect: checkRedirect,
	}
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	h := req.URL.Hostname()
	if req.URL.Scheme != "https" || !(DownloadHosts[h] || RedirectHosts[h]) {
		return fmt.Errorf("download redirected to %s, which is not an official download host", req.URL.Host)
	}
	return nil
}

// download streams the source archive into dir, hashing as it goes. It
// reads at most the declared size plus one byte.
func (in *Installer) download(ctx context.Context, dir string, src *AppSource) (string, error) {
	if err := checkDownloadURL(src.URL); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.URL, nil)
	if err != nil {
		return "", err
	}
	resp, err := in.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", src.URL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: server answered %s", src.URL, resp.Status)
	}
	f, err := os.CreateTemp(dir, ".download-*.tar.gz")
	if err != nil {
		return "", err
	}
	name := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(name)
		}
	}()
	in.logf("downloading %s (%s)", path.Base(src.URL), human(src.Bytes))
	h := sha256.New()
	pw := &progressWriter{total: src.Bytes, fn: in.Progress}
	n, err := io.Copy(io.MultiWriter(f, h, pw), io.LimitReader(resp.Body, src.Bytes+1))
	if err != nil {
		return "", fmt.Errorf("download interrupted after %s: %w", human(n), err)
	}
	if n != src.Bytes {
		return "", fmt.Errorf("download was %d bytes, the catalog says %d; refusing it", n, src.Bytes)
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != src.Digest {
		return "", fmt.Errorf("downloaded source has digest %s, the signed catalog says %s; refusing it", got, src.Digest)
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	ok = true
	return name, nil
}

func verifyFile(p string, src *AppSource) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() != src.Bytes {
		return fmt.Errorf("%s is %d bytes, the catalog says %d; it is not this release's source", p, info.Size(), src.Bytes)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != src.Digest {
		return fmt.Errorf("%s has digest %s, the signed catalog says %s; refusing it", p, got, src.Digest)
	}
	return nil
}

type progressWriter struct {
	done, total, last int64
	fn                func(done, total int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.done += int64(len(b))
	if p.fn != nil && (p.done-p.last >= 8<<20 || p.done == p.total) {
		p.last = p.done
		p.fn(p.done, p.total)
	}
	return len(b), nil
}

// Extract unpacks a gzip tar into dest, which must exist and be empty. Only
// regular files and directories are accepted; absolute paths, "..", links,
// devices, duplicate names and archives past the size or entry limits are
// rejected before anything is written outside dest.
func Extract(archive, dest string, limit int64) error {
	if limit <= 0 || limit > MaxSourceBytes {
		limit = MaxSourceBytes
	}
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("archive is not gzip: %w", err)
	}
	defer gz.Close()
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	tr := tar.NewReader(gz)
	seen := map[string]bool{}
	var total int64
	for entries := 0; ; entries++ {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("archive is corrupt: %w", err)
		}
		if entries >= maxSourceEntries {
			return fmt.Errorf("archive has more than %d entries", maxSourceEntries)
		}
		name, err := cleanEntry(hdr.Name)
		if err != nil {
			return err
		}
		if name == "." {
			continue
		}
		if seen[name] {
			return fmt.Errorf("archive lists %s twice", name)
		}
		seen[name] = true
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if hdr.Size < 0 || total+hdr.Size > limit {
				return fmt.Errorf("archive expands past %s; refusing it", human(limit))
			}
			if d := path.Dir(name); d != "." {
				if err := root.MkdirAll(d, 0o755); err != nil {
					return err
				}
			}
			mode := os.FileMode(0o644)
			if hdr.Mode&0o111 != 0 {
				mode = 0o755
			}
			out, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			n, err := io.Copy(out, io.LimitReader(tr, hdr.Size))
			cerr := out.Close()
			if err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
			if n != hdr.Size {
				return fmt.Errorf("archive entry %s is truncated", name)
			}
			total += n
		default:
			return fmt.Errorf("archive entry %s is a link or special file; refusing it", name)
		}
	}
}

func cleanEntry(name string) (string, error) {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("archive entry %q has an unsafe path", name)
	}
	c := path.Clean(name)
	if c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("archive entry %q leaves the archive", name)
	}
	return c, nil
}

// sealReleaseFiles makes release files read-only, so the installed source
// stays the source the catalog signed.
func sealReleaseFiles(dir string) error {
	return filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.Chmod(p, info.Mode().Perm()&^0o222)
	})
}

func human(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// Human formats a byte count.
func Human(n int64) string { return human(n) }
