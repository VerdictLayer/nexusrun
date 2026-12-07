// Package hub is the client side of the NexusRun Hub: a small, curated,
// signed catalog of applications, and an installer for them.
//
// An app is its unit source: the nexus.yaml, prompts and acceptance tests,
// packed as a small archive. It is the same on every operating system;
// NexusRun runs it with whatever inference engine the computer has. The
// model is pinned by digest and comes either from Hugging Face, downloaded
// into the NexusRun store, or from Ollama.
//
// The catalog is one static JSON document plus a detached Ed25519 signature.
// Nothing about an app is trusted until that signature verifies against a
// key compiled into this binary (see sign.go): an archive's SHA-256 proves
// its bytes are the bytes the catalog names, and the signature proves the
// catalog came from the publisher. Neither alone is enough.
package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// SchemaVersion is the catalog format this client writes. Version 1 listed
// per-platform bundles; version 2 lists portable unit sources with Ollama
// models; version 3 adds Hugging Face models and each release's acceptance
// gate; version 4 adds apps that answer from documents (the documents
// capability). This client reads versions 2 to 4.
const SchemaVersion = 4

// minSchemaVersion is the oldest catalog format this client reads.
const minSchemaVersion = 2

// MaxCatalogBytes bounds a catalog document.
const MaxCatalogBytes = 4 << 20

// Release statuses. Only published releases are offered for install;
// deprecated ones still install when named exactly; revoked ones never do,
// and an installed revoked release refuses to start.
const (
	StatusDraft      = "draft"
	StatusPublished  = "published"
	StatusDeprecated = "deprecated"
	StatusRevoked    = "revoked"
)

// Catalog is the signed document.
type Catalog struct {
	SchemaVersion int `json:"schemaVersion"`
	// Sequence increases with every publication. A client never accepts a
	// catalog older than one it has already verified, so an attacker cannot
	// replay a stale catalog to hide a revocation.
	Sequence  int64  `json:"sequence"`
	Generated string `json:"generated"`
	Apps      []App  `json:"apps"`
}

// App is one application and its releases.
type App struct {
	ID          string    `json:"id"` // publisher/slug
	Name        string    `json:"name"`
	Summary     string    `json:"summary"`
	Description string    `json:"description,omitempty"`
	Categories  []string  `json:"categories"`
	Publisher   string    `json:"publisher"`
	License     string    `json:"license"`
	SourceURL   string    `json:"sourceUrl"`
	SupportURL  string    `json:"supportUrl,omitempty"`
	UseCases    []string  `json:"useCases,omitempty"`
	Limitations []string  `json:"limitations,omitempty"`
	Releases    []Release `json:"releases"`
}

// Release is one immutable version.
type Release struct {
	Version       string     `json:"version"`
	Status        string     `json:"status"`
	Published     string     `json:"published,omitempty"` // YYYY-MM-DD
	Changelog     string     `json:"changelog,omitempty"`
	RevokedReason string     `json:"revokedReason,omitempty"`
	UnitRef       string     `json:"unitRef,omitempty"` // name:version from the source's nexus.yaml
	Source        *AppSource `json:"source,omitempty"`
	Model         *Model     `json:"model,omitempty"`
	// RecommendedRAMBytes is the memory a computer should have to run the
	// model comfortably, measured on a real run.
	RecommendedRAMBytes int64       `json:"recommendedRamBytes,omitempty"`
	Capabilities        []string    `json:"capabilities"`
	Secrets             []string    `json:"secrets"`
	Evaluation          *Evaluation `json:"evaluation,omitempty"`
	Sample              *Sample     `json:"sample,omitempty"`
}

// AppSource is the release's unit source archive: a gzip tar of the unit
// directory, the same for every operating system.
type AppSource struct {
	URL    string `json:"url"`
	Digest string `json:"digest"`
	Bytes  int64  `json:"bytes"`
}

// Sample is a real run of the release, captured from its own output, for
// the app's page.
type Sample struct {
	Command string `json:"command"`
	Input   string `json:"input,omitempty"`
	Output  string `json:"output"`
}

// Model identifies the weights a release runs. Hub apps never carry
// them: each computer downloads the model from its origin, and NexusRun
// refuses weights whose digest differs from Digest.
type Model struct {
	Name string `json:"name"`
	// Source is ollama:<name>:<tag>, or (schema 3)
	// hf:<org>/<repo>@<commit>/<file>.gguf at a fixed 40-character commit.
	Source  string `json:"source"`
	Digest  string `json:"digest"`
	Bytes   int64  `json:"bytes,omitempty"` // size of the weights
	License string `json:"license"`
}

// IsOllama reports whether the model comes from Ollama.
func (m *Model) IsOllama() bool { return strings.HasPrefix(m.Source, "ollama:") }

// OllamaRef is the model's name:tag as Ollama knows it.
func (m *Model) OllamaRef() string { return strings.TrimPrefix(m.Source, "ollama:") }

// PullCommand is what a user runs to get an Ollama model.
func (m *Model) PullCommand() string { return "ollama pull " + m.OllamaRef() }

// Origin names where the weights are downloaded from, for people.
func (m *Model) Origin() string {
	if m.IsOllama() {
		return "Ollama"
	}
	return "Hugging Face"
}

var (
	ollamaSourceRE = regexp.MustCompile(`^ollama:[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)*:[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	hfSourceRE     = regexp.MustCompile(`^hf:[A-Za-z0-9][A-Za-z0-9._-]{0,95}/[A-Za-z0-9][A-Za-z0-9._-]{0,95}@[0-9a-f]{40}/([A-Za-z0-9][A-Za-z0-9._-]{0,127}/)*[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.gguf$`)
)

// Evaluation is the result of the release's acceptance suite on the
// publisher's computer, copied from a saved `nexus eval` record. Anyone can
// run the same suite on their own computer with `nexus hub test`.
type Evaluation struct {
	Suite   string `json:"suite"`
	Passed  int    `json:"passed"`
	Total   int    `json:"total"`
	Backend string `json:"backend"`
	Device  string `json:"device"`
	Host    string `json:"host,omitempty"` // os/arch it ran on
	Record  string `json:"record,omitempty"`
	// Schema 3: the suite's acceptance gate, repeated from the signed source
	// so it can be shown before installing, and the cases that failed.
	MinPassed int      `json:"minPassed,omitempty"`
	Required  []string `json:"required,omitempty"`
	Failed    []string `json:"failed,omitempty"`
}

// Installable reports whether a release may be installed at all.
func (r Release) Installable() bool {
	return r.Status == StatusPublished || r.Status == StatusDeprecated
}

// Parse decodes and validates a catalog. Unknown fields are rejected so a
// typo in a published document fails here rather than being ignored.
func Parse(data []byte) (*Catalog, error) {
	if len(data) > MaxCatalogBytes {
		return nil, fmt.Errorf("catalog is larger than %d bytes", MaxCatalogBytes)
	}
	var c Catalog
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse catalog: %w", err)
	}
	if dec.More() {
		return nil, errors.New("parse catalog: trailing data")
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// ParseApp decodes and validates one app's metadata source file.
func ParseApp(data []byte) (*App, error) {
	var a App
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return nil, fmt.Errorf("parse app: %w", err)
	}
	if errs := a.validate(); len(errs) > 0 {
		return nil, fmt.Errorf("invalid app %s:\n  - %s", a.ID, strings.Join(errs, "\n  - "))
	}
	return &a, nil
}

// Validate checks the whole catalog.
func (c *Catalog) Validate() error {
	var errs []string
	if c.SchemaVersion < minSchemaVersion || c.SchemaVersion > SchemaVersion {
		errs = append(errs, fmt.Sprintf("schemaVersion %d is not supported (this client reads %d to %d); update NexusRun", c.SchemaVersion, minSchemaVersion, SchemaVersion))
	}
	if c.Sequence <= 0 {
		errs = append(errs, "sequence must be positive")
	}
	seen := map[string]bool{}
	for _, a := range c.Apps {
		if seen[a.ID] {
			errs = append(errs, "duplicate app id "+a.ID)
		}
		seen[a.ID] = true
		for _, e := range a.validate() {
			errs = append(errs, a.ID+": "+e)
		}
		if c.SchemaVersion < 3 {
			for _, r := range a.Releases {
				if r.Model != nil && !r.Model.IsOllama() {
					errs = append(errs, a.ID+"@"+r.Version+": a schema 2 catalog lists only Ollama models")
				}
				if e := r.Evaluation; e != nil && (e.MinPassed != 0 || e.Required != nil || e.Failed != nil) {
					errs = append(errs, a.ID+"@"+r.Version+": evaluation gates need schema 3")
				}
			}
		}
		// A client that reads only schema 3 rejects a capability it does
		// not know, and with it the whole catalog.
		if c.SchemaVersion < 4 {
			for _, r := range a.Releases {
				if slices.Contains(r.Capabilities, "documents") {
					errs = append(errs, a.ID+"@"+r.Version+": the documents capability needs schema 4")
				}
			}
		}
		for _, r := range a.Releases {
			if r.Status == StatusDraft {
				errs = append(errs, a.ID+"@"+r.Version+": draft releases do not belong in a published catalog")
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid catalog:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

var (
	idRE       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}/[a-z0-9][a-z0-9-]{0,62}$`)
	categoryRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,23}$`)
	licenseRE  = regexp.MustCompile(`^[A-Za-z0-9.+-]+( (AND|OR|WITH) [A-Za-z0-9.+-]+)*$`)
	versionRE  = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$`)
	digestRE   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	dateRE     = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	secretRE   = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	unitRefRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}:[0-9A-Za-z][0-9A-Za-z.+-]{0,63}$`)
)

// MaxSourceBytes bounds a unit source archive, compressed and unpacked.
const MaxSourceBytes = 16 << 20

// Capabilities a release may declare, shown to the user before install.
var knownCapabilities = map[string]bool{"network": true, "storage": true, "documents": true}

func (a App) validate() []string {
	var errs []string
	add := func(f string, v ...any) { errs = append(errs, fmt.Sprintf(f, v...)) }
	if !idRE.MatchString(a.ID) {
		add("id %q must be publisher/slug in lowercase letters, digits and hyphens", a.ID)
	} else if pub := strings.SplitN(a.ID, "/", 2)[0]; a.Publisher != pub {
		add("publisher %q must match the id prefix %q", a.Publisher, pub)
	}
	if l := len(strings.TrimSpace(a.Name)); l == 0 || l > 60 {
		add("name must be 1-60 characters")
	}
	if l := len(strings.TrimSpace(a.Summary)); l == 0 || l > 200 {
		add("summary must be 1-200 characters")
	}
	if len(a.Description) > 4000 {
		add("description is longer than 4000 characters")
	}
	if len(a.Categories) == 0 || len(a.Categories) > 5 {
		add("1-5 categories are required")
	}
	for _, c := range a.Categories {
		if !categoryRE.MatchString(c) {
			add("category %q is not a lowercase slug", c)
		}
	}
	if !licenseRE.MatchString(a.License) {
		add("license %q is not an SPDX expression", a.License)
	}
	if err := checkURL(a.SourceURL, false); err != nil {
		add("sourceUrl: %v", err)
	}
	if a.SupportURL != "" {
		if err := checkURL(a.SupportURL, true); err != nil {
			add("supportUrl: %v", err)
		}
	}
	if len(a.Releases) == 0 {
		add("at least one release is required")
	}
	versions := map[string]bool{}
	for _, r := range a.Releases {
		label := "release " + r.Version
		if !versionRE.MatchString(r.Version) {
			add("%s: version must be semantic (1.2.3)", label)
		}
		if versions[r.Version] {
			add("%s: duplicate version", label)
		}
		versions[r.Version] = true
		for _, e := range r.validate() {
			add("%s: %s", label, e)
		}
	}
	return errs
}

func (r Release) validate() []string {
	var errs []string
	add := func(f string, v ...any) { errs = append(errs, fmt.Sprintf(f, v...)) }
	switch r.Status {
	case StatusDraft, StatusPublished, StatusDeprecated, StatusRevoked:
	default:
		add("status %q must be draft, published, deprecated or revoked", r.Status)
	}
	final := r.Status != StatusDraft
	if r.Published != "" && !dateRE.MatchString(r.Published) {
		add("published must be YYYY-MM-DD")
	}
	if final && r.Published == "" {
		add("published date is required")
	}
	if len(r.Changelog) > 2000 {
		add("changelog is longer than 2000 characters")
	}
	if r.Capabilities == nil || r.Secrets == nil {
		add("capabilities and secrets must be listed, even when empty")
	}
	for _, c := range r.Capabilities {
		if !knownCapabilities[c] {
			add("capability %q is not one of network, storage, documents", c)
		}
	}
	for _, s := range r.Secrets {
		if !secretRE.MatchString(s) {
			add("secret %q must be an UPPER_SNAKE name, never a value", s)
		}
	}
	if r.UnitRef != "" && !unitRefRE.MatchString(r.UnitRef) {
		add("unitRef must be name:version")
	}
	if final && r.UnitRef == "" {
		add("unitRef is required")
	}
	if r.Source != nil {
		if err := checkDownloadURL(r.Source.URL); err != nil {
			add("source url: %v", err)
		}
		if !digestRE.MatchString(r.Source.Digest) {
			add("source digest must be sha256:<64 hex>")
		}
		if r.Source.Bytes <= 0 || r.Source.Bytes > MaxSourceBytes {
			add("source bytes must be between 1 and %d", MaxSourceBytes)
		}
	} else if final {
		add("source is required")
	}
	if r.RecommendedRAMBytes < 0 || (final && r.RecommendedRAMBytes == 0) {
		add("recommendedRamBytes must be a measured, positive size")
	}
	if r.Model != nil {
		if r.Model.Name == "" || !licenseRE.MatchString(r.Model.License) {
			add("model needs a name and an SPDX license")
		}
		if !digestRE.MatchString(r.Model.Digest) {
			add("model digest must be sha256:<64 hex>")
		}
		switch {
		case ollamaSourceRE.MatchString(r.Model.Source):
		case hfSourceRE.MatchString(r.Model.Source):
			// Disk space is checked before a download starts, so the size
			// must be known.
			if r.Model.Bytes <= 0 {
				add("a Hugging Face model needs its size in bytes")
			}
		default:
			add("model source must be ollama:<name>:<tag> or hf:<org>/<repo>@<40-hex commit>/<file>.gguf; Hub apps never carry model weights")
		}
		if r.Model.Bytes < 0 {
			add("model bytes must not be negative")
		}
	} else if final {
		add("model is required")
	}
	if r.Sample != nil {
		if r.Sample.Command == "" || r.Sample.Output == "" || len(r.Sample.Command)+len(r.Sample.Input)+len(r.Sample.Output) > 8000 {
			add("sample needs a command and output, together under 8000 characters")
		}
	}
	if r.Evaluation != nil {
		e := r.Evaluation
		if e.Suite == "" || e.Total <= 0 || e.Passed < 0 || e.Passed > e.Total || e.Backend == "" || e.Device == "" {
			add("evaluation needs suite, backend, device and 0 <= passed <= total > 0")
		}
		if e.MinPassed < 0 || e.MinPassed > e.Total {
			add("evaluation minPassed must be between 0 and total")
		}
		if e.Failed != nil && len(e.Failed) != e.Total-e.Passed {
			add("evaluation lists %d failed cases, but %d of %d passed", len(e.Failed), e.Passed, e.Total)
		}
	}
	return errs
}

func checkURL(raw string, allowMailto bool) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if allowMailto && u.Scheme == "mailto" && u.Opaque != "" {
		return nil
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil {
		return fmt.Errorf("%q must be an https URL", raw)
	}
	return nil
}

// DownloadHosts are the origins official app sources may be downloaded
// from. The digest is what actually protects the bytes; the allowlist keeps
// the catalog from pointing installs at arbitrary servers.
var DownloadHosts = map[string]bool{
	"github.com":             true,
	"nexusrun.dev":           true,
	"downloads.nexusrun.dev": true,
}

// RedirectHosts are where an allowed download host may redirect.
var RedirectHosts = map[string]bool{
	"objects.githubusercontent.com":        true,
	"release-assets.githubusercontent.com": true,
}

// allowHTTP permits plain-HTTP loopback URLs; only tests set it.
var allowHTTP = false

func checkDownloadURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if allowHTTP && u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost") {
		return nil
	}
	if u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%q must be a plain https URL", raw)
	}
	if !DownloadHosts[u.Hostname()] || u.Port() != "" {
		return fmt.Errorf("host %q is not an official download host", u.Host)
	}
	return nil
}

// Find returns the app with id.
func (c *Catalog) Find(id string) (*App, error) {
	for i := range c.Apps {
		if c.Apps[i].ID == id {
			return &c.Apps[i], nil
		}
	}
	return nil, fmt.Errorf("no app %q in the catalog; try `nexus hub search`", id)
}

// Search matches query against id, name, summary and categories.
func (c *Catalog) Search(query, category string) []App {
	q := strings.ToLower(strings.TrimSpace(query))
	var out []App
	for _, a := range c.Apps {
		if category != "" && !contains(a.Categories, category) {
			continue
		}
		if a.Latest() == nil {
			continue
		}
		hay := strings.ToLower(a.ID + " " + a.Name + " " + a.Summary + " " + strings.Join(a.Categories, " "))
		if q == "" || strings.Contains(hay, q) {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Latest is the newest published release, or nil.
func (a *App) Latest() *Release {
	var best *Release
	for i := range a.Releases {
		r := &a.Releases[i]
		if r.Status != StatusPublished {
			continue
		}
		if best == nil || CompareVersions(r.Version, best.Version) > 0 {
			best = r
		}
	}
	return best
}

// Release returns the release with an exact version, or the latest
// published one when version is empty.
func (a *App) Release(version string) (*Release, error) {
	if version == "" || version == "latest" {
		if r := a.Latest(); r != nil {
			return r, nil
		}
		return nil, fmt.Errorf("%s has no published release", a.ID)
	}
	for i := range a.Releases {
		if a.Releases[i].Version == version {
			return &a.Releases[i], nil
		}
	}
	return nil, fmt.Errorf("%s has no release %s", a.ID, version)
}

// SplitRef splits "publisher/slug@version".
func SplitRef(ref string) (id, version string) {
	if i := strings.LastIndex(ref, "@"); i > 0 {
		return ref[:i], ref[i+1:]
	}
	return ref, ""
}

// CompareVersions orders semantic versions; a pre-release sorts before its
// release. Unparseable versions compare as strings.
func CompareVersions(a, b string) int {
	pa, pb := versionRE.FindStringSubmatch(a), versionRE.FindStringSubmatch(b)
	if pa == nil || pb == nil {
		return strings.Compare(a, b)
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	switch {
	case pa[4] == pb[4]:
		return 0
	case pa[4] == "":
		return 1
	case pb[4] == "":
		return -1
	}
	return strings.Compare(pa[4], pb[4])
}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}
