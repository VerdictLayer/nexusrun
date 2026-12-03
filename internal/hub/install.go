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
	"sort"
	"strings"
	"time"

	"github.com/verdictlayer/nexusrun/internal/bundle"
	"github.com/verdictlayer/nexusrun/internal/runtimepkg"
	"github.com/verdictlayer/nexusrun/internal/store"
)

// Limits on a bundle archive, independent of what the catalog declares.
const (
	maxBundleEntries = 20000
	maxBundleBytes   = 32 << 30
)

// Installed is the local record of an active app version. Its presence is
// what makes a version active: it is written last, atomically, after the
// version directory is complete and verified.
type Installed struct {
	ID            string    `json:"id"`
	Version       string    `json:"version"`
	Platform      string    `json:"platform"`
	BundleDigest  string    `json:"bundleDigest"`
	UnitRef       string    `json:"unitRef"`
	UnitDigest    string    `json:"unitDigest"`
	RuntimeID     string    `json:"runtimeId"`
	RuntimeDigest string    `json:"runtimeDigest"`
	ModelDigest   string    `json:"modelDigest,omitempty"`
	Dir           string    `json:"dir"`
	CatalogKey    string    `json:"catalogKey"`
	Catalog       string    `json:"catalog"` // where the catalog came from, for revocation checks
	InstalledAt   time.Time `json:"installedAt"`
}

// Launcher is the bundle's entry point.
func (i *Installed) Launcher() string { return filepath.Join(i.Dir, "run") }

// Installer installs bundles into the Hub directory.
type Installer struct {
	Home     string
	Client   *http.Client
	Progress func(done, total int64)
	Logf     func(format string, args ...any)
	// CheckModel confirms the release's model is on this computer.
	// Nil means LocalModel.
	CheckModel func(*Model) error
}

// LocalModel checks that Ollama on this computer holds the model with the
// pinned digest, and says how to get it when it does not.
func LocalModel(m *Model) error {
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
	if rec.ID != id || !strings.HasPrefix(rec.Dir, appDir(home, id)+string(os.PathSeparator)) {
		return nil, fmt.Errorf("installed record for %s does not match its location", id)
	}
	return &rec, nil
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
	Target  *Target
	KeyID   string
	Catalog string
	// From is a bundle archive already on this computer (copied from a
	// connected machine). It is verified exactly like a download.
	From string
}

// Install downloads (or reads), verifies and activates a release. A failure
// at any step leaves the previously active version untouched.
func (in *Installer) Install(ctx context.Context, rq Request) (*Installed, bool, error) {
	if !rq.Release.Installable() {
		return nil, false, fmt.Errorf("%s@%s is %s and cannot be installed", rq.App.ID, rq.Release.Version, rq.Release.Status)
	}
	unlock, err := lock(Root(in.Home))
	if err != nil {
		return nil, false, err
	}
	defer unlock()

	// A bundle file the user handed over is checked first, whatever else
	// happens: being told "already installed" about a corrupt copy would
	// hide the fact that the copy is bad.
	if rq.From != "" {
		if err := verifyFile(rq.From, rq.Target); err != nil {
			return nil, false, err
		}
	}
	// The app is useless without its model, and pulling it is the user's
	// step: check before downloading anything.
	check := in.CheckModel
	if check == nil {
		check = LocalModel
	}
	if rq.Release.Model == nil {
		return nil, false, fmt.Errorf("%s@%s names no model", rq.App.ID, rq.Release.Version)
	}
	if err := check(rq.Release.Model); err != nil {
		return nil, false, err
	}
	dir := appDir(in.Home, rq.App.ID)
	cur, err := Get(in.Home, rq.App.ID)
	if err != nil {
		return nil, false, err
	}
	if cur != nil && cur.Version == rq.Release.Version {
		// Versions are immutable. The same version with different bytes is
		// either a publishing mistake or tampering, and neither should
		// replace what is running.
		if cur.BundleDigest != rq.Target.BundleDigest {
			return nil, false, fmt.Errorf("%s@%s was installed with bundle %s, but the catalog now names %s; a published version must never change, so it is not replaced",
				rq.App.ID, rq.Release.Version, cur.BundleDigest, rq.Target.BundleDigest)
		}
		if _, err := os.Stat(cur.Launcher()); err == nil {
			return cur, false, nil
		}
		return nil, false, fmt.Errorf("%s@%s is recorded as installed but its files are missing; run `nexus hub remove %s` and install again", rq.App.ID, rq.Release.Version, rq.App.ID)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, false, err
	}
	if free := freeBytes(dir); free >= 0 {
		need := rq.Target.RequiredDiskBytes
		if rq.From == "" {
			need += rq.Target.DownloadBytes
		}
		if free < need {
			return nil, false, fmt.Errorf("not enough disk space in %s: %s free, %s needed", dir, human(free), human(need))
		}
	}

	archive := rq.From
	if archive == "" {
		if archive, err = in.download(ctx, dir, rq.Target); err != nil {
			return nil, false, err
		}
		defer os.Remove(archive)
	}

	stage, err := os.MkdirTemp(dir, ".stage-")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(stage)
	in.logf("verifying and unpacking %s", filepath.Base(archive))
	if err := Extract(archive, stage, rq.Target.RequiredDiskBytes); err != nil {
		return nil, false, err
	}
	if err := checkBundle(stage, rq.Release, rq.Target); err != nil {
		return nil, false, err
	}
	if err := sealReleaseFiles(stage); err != nil {
		return nil, false, err
	}

	final := filepath.Join(dir, rq.Release.Version)
	// A leftover directory for this version that is not active is debris
	// from an earlier failed attempt.
	_ = os.RemoveAll(final)
	if err := os.Rename(stage, final); err != nil {
		return nil, false, err
	}
	rec := &Installed{
		ID: rq.App.ID, Version: rq.Release.Version, Platform: rq.Target.Platform(),
		BundleDigest: rq.Target.BundleDigest, UnitRef: rq.Release.UnitRef, UnitDigest: rq.Release.UnitDigest,
		RuntimeID: rq.Target.RuntimeID, RuntimeDigest: rq.Target.RuntimeDigest,
		Dir: final, CatalogKey: rq.KeyID, Catalog: rq.Catalog, InstalledAt: time.Now().UTC(),
	}
	if rq.Release.Model != nil {
		rec.ModelDigest = rq.Release.Model.Digest
	}
	if err := writeJSON(filepath.Join(dir, "installed.json"), rec); err != nil {
		return nil, false, err
	}
	// Only now that the new version is active are older ones removed.
	if cur != nil && cur.Dir != final {
		_ = os.RemoveAll(cur.Dir)
	}
	return rec, true, nil
}

// Remove deletes an installed app: its release files and the run history
// kept beside them. Nothing outside the app's own directory is touched.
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
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	_ = os.Remove(filepath.Dir(dir)) // the publisher directory, if now empty
	return nil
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
	if req.URL.Scheme != "https" || !(BundleHosts[h] || RedirectHosts[h]) {
		return fmt.Errorf("download redirected to %s, which is not an official download host", req.URL.Host)
	}
	return nil
}

// download streams the bundle into dir, hashing as it goes. It reads at
// most the declared size plus one byte, so a server cannot fill the disk.
func (in *Installer) download(ctx context.Context, dir string, t *Target) (string, error) {
	if err := checkBundleURL(t.BundleURL); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.BundleURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := in.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", t.BundleURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: server answered %s", t.BundleURL, resp.Status)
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
	in.logf("downloading %s (%s)", path.Base(t.BundleURL), human(t.DownloadBytes))
	h := sha256.New()
	pw := &progressWriter{total: t.DownloadBytes, fn: in.Progress}
	n, err := io.Copy(io.MultiWriter(f, h, pw), io.LimitReader(resp.Body, t.DownloadBytes+1))
	if err != nil {
		return "", fmt.Errorf("download interrupted after %s: %w", human(n), err)
	}
	if n != t.DownloadBytes {
		return "", fmt.Errorf("download was %d bytes, the catalog says %d; refusing it", n, t.DownloadBytes)
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != t.BundleDigest {
		return "", fmt.Errorf("downloaded bundle has digest %s, the signed catalog says %s; refusing it", got, t.BundleDigest)
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	ok = true
	return name, nil
}

func verifyFile(p string, t *Target) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() != t.DownloadBytes {
		return fmt.Errorf("%s is %d bytes, the catalog says %d; it is not this release's bundle", p, info.Size(), t.DownloadBytes)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != t.BundleDigest {
		return fmt.Errorf("%s has digest %s, the signed catalog says %s; refusing it", p, got, t.BundleDigest)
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
	if limit <= 0 || limit > maxBundleBytes {
		limit = maxBundleBytes
	}
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("bundle is not a gzip archive: %w", err)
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
			return fmt.Errorf("bundle archive is corrupt: %w", err)
		}
		if entries >= maxBundleEntries {
			return fmt.Errorf("bundle has more than %d entries", maxBundleEntries)
		}
		name, err := cleanEntry(hdr.Name)
		if err != nil {
			return err
		}
		if name == "." {
			continue
		}
		if seen[name] {
			return fmt.Errorf("bundle lists %s twice", name)
		}
		seen[name] = true
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if hdr.Size < 0 || total+hdr.Size > limit {
				return fmt.Errorf("bundle expands past %s; refusing it", human(limit))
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
				return fmt.Errorf("bundle entry %s is truncated", name)
			}
			total += n
		default:
			return fmt.Errorf("bundle entry %s is a link or special file; refusing it", name)
		}
	}
}

func cleanEntry(name string) (string, error) {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("bundle entry %q has an unsafe path", name)
	}
	c := path.Clean(name)
	if c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("bundle entry %q leaves the bundle", name)
	}
	return c, nil
}

// checkBundle confirms the unpacked bundle is the release the signed
// catalog describes, and that its runtime is intact, before it can run.
func checkBundle(dir string, r *Release, t *Target) error {
	b, err := os.ReadFile(filepath.Join(dir, "bundle.json"))
	if err != nil {
		return fmt.Errorf("bundle has no bundle.json: %w", err)
	}
	var m bundle.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return fmt.Errorf("bundle.json is malformed: %w", err)
	}
	var problems []string
	if m.Schema != bundle.Schema {
		problems = append(problems, "unknown bundle schema "+m.Schema)
	}
	if m.Target != t.OS+"/"+t.Arch {
		problems = append(problems, fmt.Sprintf("bundle targets %s, the catalog says %s/%s", m.Target, t.OS, t.Arch))
	}
	if m.UnitDigest != r.UnitDigest {
		problems = append(problems, fmt.Sprintf("bundle unit %s, the catalog says %s", m.UnitDigest, r.UnitDigest))
	}
	if m.RuntimeID != t.RuntimeID || strings.TrimPrefix(m.RuntimeDigest, "sha256:") != strings.TrimPrefix(t.RuntimeDigest, "sha256:") {
		problems = append(problems, fmt.Sprintf("bundle runtime %s, the catalog says %s", m.RuntimeID, t.RuntimeID))
	}
	switch {
	case len(m.Models) == 0:
		problems = append(problems, "bundle carries its own model weights; Hub apps use a model pulled with Ollama")
	case len(m.Models) != 1 || r.Model == nil:
		problems = append(problems, fmt.Sprintf("bundle needs %d model(s), the catalog lists one", len(m.Models)))
	case m.Models[0].Source != r.Model.Source || m.Models[0].Digest != r.Model.Digest:
		problems = append(problems, fmt.Sprintf("bundle uses %s (%s), the catalog says %s (%s)", m.Models[0].Source, m.Models[0].Digest, r.Model.Source, r.Model.Digest))
	}
	if len(problems) > 0 {
		return fmt.Errorf("bundle does not match the signed catalog: %s", strings.Join(problems, "; "))
	}
	sum, err := fileSHA(filepath.Join(dir, "bin", "nexus"))
	if err != nil || sum != m.NexusSHA256 {
		return errors.New("bundle's NexusRun executable does not match bundle.json")
	}
	if _, err := runtimepkg.VerifyDirectory(filepath.Join(dir, "runtime")); err != nil {
		return fmt.Errorf("bundle runtime failed verification: %w", err)
	}
	if info, err := os.Stat(filepath.Join(dir, "run")); err != nil || info.Mode()&0o111 == 0 {
		return errors.New("bundle has no executable launcher")
	}
	return nil
}

// sealReleaseFiles makes release files read-only. Directories stay
// writable so the launcher can create its state directory and so removal
// works without changing modes back.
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

func fileSHA(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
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
