package hub

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/verdictlayer/nexusrun/internal/bundle"
	"github.com/verdictlayer/nexusrun/internal/runtimepkg"
)

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

const unitDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

// fixtureBundle builds a synthetic bundle archive with the same layout and
// integrity metadata the exporter produces. Its executables are stubs: it
// exercises verification and installation, not inference.
func fixtureBundle(t *testing.T, extra map[string]string) (path, runtimeID, runtimeDigest string) {
	t.Helper()
	server, cli := "#!/bin/sh\necho server\n", "#!/bin/sh\necho cli\n"
	payload := sha256.New()
	payload.Write([]byte(cli))
	payload.Write([]byte(server))
	rm := runtimepkg.Metadata{
		Schema: runtimepkg.Schema, Engine: "llama.cpp", Version: "b1", UpstreamRevision: "b1",
		OS: "linux", Arch: "amd64", Accelerator: "cpu", Libc: "glibc>=2.35",
		Executable: "bin/llama-server", CLIExecutable: "bin/llama-cli", Protocol: "openai-chat/v1",
		Licenses: []string{"MIT"}, BuildProvenance: "test", PayloadDigest: hex.EncodeToString(payload.Sum(nil)),
		Files: []runtimepkg.File{
			{Path: "bin/llama-cli", SHA256: sha([]byte(cli)), Size: int64(len(cli)), Mode: 0o755},
			{Path: "bin/llama-server", SHA256: sha([]byte(server)), Size: int64(len(server)), Mode: 0o755},
		},
	}
	rmb, _ := json.Marshal(rm)
	nexus := "#!/bin/sh\necho nexus \"$@\"\n"
	bm := bundle.Manifest{Schema: bundle.Schema, Unit: "log-inspector:0.1.0", UnitDigest: unitDigest,
		RuntimeID: rm.ID(), RuntimeDigest: rm.PayloadDigest, Target: "linux/amd64", NexusSHA256: sha([]byte(nexus)),
		Models: []bundle.Model{{ID: "main", Source: "ollama:test:1b", Digest: "sha256:" + strings.Repeat("2", 64)}}}
	if extra["-models"] == "none" {
		bm.Models = nil
		delete(extra, "-models")
	}
	bmb, _ := json.Marshal(bm)
	files := map[string]string{
		"bundle.json":              string(bmb),
		"run":                      "#!/bin/sh\necho launched \"$@\"\n",
		"bin/nexus":                nexus,
		"runtime/runtime.json":     string(rmb),
		"runtime/bin/llama-cli":    cli,
		"runtime/bin/llama-server": server,
		"agent/log-inspector.nx":   "not really an OCI layout",
	}
	for k, v := range extra {
		files[k] = v
	}
	path = filepath.Join(t.TempDir(), "bundle.tar.gz")
	writeTar(t, path, func(tw *tar.Writer) {
		for name, body := range files {
			mode := int64(0o644)
			if name == "run" || strings.Contains(name, "bin/") {
				mode = 0o755
			}
			tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body)), Typeflag: tar.TypeReg})
			tw.Write([]byte(body))
		}
	})
	return path, rm.ID(), "sha256:" + rm.PayloadDigest
}

func writeTar(t *testing.T, path string, fn func(*tar.Writer)) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	fn(tw)
	tw.Close()
	gz.Close()
	f.Close()
}

func fileDigest(t *testing.T, p string) (string, int64) {
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return "sha256:" + sha(b), int64(len(b))
}

func testApp(version, bundleURL, digest string, size int64, runtimeID, runtimeDigest string) App {
	return App{
		ID: "nexusrun/log-inspector", Name: "Log Inspector", Summary: "Reads a log and points at likely problems.",
		Categories: []string{"devops"}, Publisher: "nexusrun", License: "Apache-2.0",
		SourceURL: "https://github.com/verdictlayer/nexusrun",
		Releases: []Release{{
			Version: version, Status: StatusPublished, Published: "2026-12-02",
			UnitRef: "log-inspector:" + version, UnitDigest: unitDigest,
			Model:        &Model{Name: "test", Source: "ollama:test:1b", Digest: "sha256:" + strings.Repeat("2", 64), License: "Apache-2.0"},
			Capabilities: []string{}, Secrets: []string{},
			Targets: []Target{{OS: "linux", Arch: "amd64", Accelerator: "cpu", BundleURL: bundleURL,
				BundleDigest: digest, DownloadBytes: size, RequiredDiskBytes: size * 4, RecommendedRAMBytes: 1 << 30,
				RuntimeID: runtimeID, RuntimeDigest: runtimeDigest}},
		}},
	}
}

func TestValidateRejectsBadCatalogs(t *testing.T) {
	good := testApp("0.1.0", "https://github.com/verdictlayer/nexusrun/releases/download/x/b.tar.gz",
		"sha256:"+strings.Repeat("a", 64), 10, "llama.cpp/b1/linux/amd64/"+strings.Repeat("b", 64), "sha256:"+strings.Repeat("b", 64))
	c := Catalog{SchemaVersion: 1, Sequence: 1, Apps: []App{good}}
	if err := c.Validate(); err != nil {
		t.Fatalf("good catalog rejected: %v", err)
	}
	cases := map[string]func(c *Catalog){
		"duplicate id":      func(c *Catalog) { c.Apps = append(c.Apps, c.Apps[0]) },
		"bad version":       func(c *Catalog) { c.Apps[0].Releases[0].Version = "1.0" },
		"duplicate version": func(c *Catalog) { c.Apps[0].Releases = append(c.Apps[0].Releases, c.Apps[0].Releases[0]) },
		"placeholder digest": func(c *Catalog) {
			c.Apps[0].Releases[0].Targets[0].BundleDigest = "sha256:<64 hex characters>"
		},
		"zero size":       func(c *Catalog) { c.Apps[0].Releases[0].Targets[0].DownloadBytes = 0 },
		"foreign host":    func(c *Catalog) { c.Apps[0].Releases[0].Targets[0].BundleURL = "https://evil.example/b.tar.gz" },
		"http":            func(c *Catalog) { c.Apps[0].Releases[0].Targets[0].BundleURL = "http://github.com/b.tar.gz" },
		"draft":           func(c *Catalog) { c.Apps[0].Releases[0].Status = StatusDraft },
		"secret value":    func(c *Catalog) { c.Apps[0].Releases[0].Secrets = []string{"sk-abc123"} },
		"publisher":       func(c *Catalog) { c.Apps[0].Publisher = "someone" },
		"schema":          func(c *Catalog) { c.SchemaVersion = 2 },
		"unknown cap":     func(c *Catalog) { c.Apps[0].Releases[0].Capabilities = []string{"root"} },
		"windows target":  func(c *Catalog) { c.Apps[0].Releases[0].Targets[0].OS = "windows" },
		"missing secrets": func(c *Catalog) { c.Apps[0].Releases[0].Secrets = nil },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			b, _ := json.Marshal(c)
			var cc Catalog
			json.Unmarshal(b, &cc)
			mutate(&cc)
			if err := cc.Validate(); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	if _, err := Parse([]byte(`{"schemaVersion":1,"sequence":1,"apps":[],"extra":1}`)); err == nil {
		t.Fatal("unknown field accepted")
	}
}

func TestVersionsAndLatest(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"0.1.0", "0.2.0", -1}, {"0.10.0", "0.9.0", 1}, {"1.0.0-rc1", "1.0.0", -1}, {"1.0.0", "1.0.0", 0}} {
		if got := CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("Compare(%s,%s)=%d", c.a, c.b, got)
		}
	}
	a := App{Releases: []Release{{Version: "0.9.0", Status: StatusPublished}, {Version: "0.10.0", Status: StatusPublished}, {Version: "0.11.0", Status: StatusRevoked}}}
	if l := a.Latest(); l == nil || l.Version != "0.10.0" {
		t.Fatalf("latest = %+v", l)
	}
}

// signedCatalog writes catalog + .sig into dir and returns the catalog path.
func signedCatalog(t *testing.T, dir string, priv ed25519.PrivateKey, c Catalog) string {
	t.Helper()
	b, _ := json.MarshalIndent(c, "", "  ")
	sig, err := Sign(priv, b)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "catalog.v1.json")
	os.WriteFile(p, b, 0o644)
	os.WriteFile(p+".sig", sig, 0o644)
	return p
}

func trustKey(t *testing.T, pub ed25519.PublicKey) {
	t.Helper()
	f := filepath.Join(t.TempDir(), "keys")
	os.WriteFile(f, []byte("# test\n"+EncodePublicKey(pub)+"\n"), 0o644)
	t.Setenv(TrustedKeysEnv, f)
}

func TestCatalogSignatureAndRollback(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	home, dir := t.TempDir(), t.TempDir()
	app := testApp("0.1.0", "https://github.com/verdictlayer/nexusrun/releases/download/x/b.tar.gz",
		"sha256:"+strings.Repeat("a", 64), 10, "llama.cpp/b1/linux/amd64/"+strings.Repeat("b", 64), "sha256:"+strings.Repeat("b", 64))
	ctx := context.Background()

	t.Setenv(TrustedKeysEnv, "")
	p := signedCatalog(t, dir, priv, Catalog{SchemaVersion: 1, Sequence: 5, Apps: []App{app}})
	if _, err := (Source{Home: home, Location: p}).Load(ctx); err == nil || !strings.Contains(err.Error(), "not signed by a key this build trusts") {
		t.Fatalf("untrusted key: %v", err)
	}
	saved := officialKeys
	officialKeys = nil
	if _, err := (Source{Home: home, Location: p}).Load(ctx); err != ErrNoTrustedKeys {
		t.Fatalf("no keys: %v", err)
	}
	officialKeys = saved
	trustKey(t, pub)
	l, err := (Source{Home: home, Location: p}).Load(ctx)
	if err != nil || len(l.Apps) != 1 {
		t.Fatalf("load: %v", err)
	}

	// Tampering with one byte breaks the signature.
	b, _ := os.ReadFile(p)
	os.WriteFile(p, []byte(strings.Replace(string(b), "Log Inspector", "Log Inspectoz", 1)), 0o644)
	if _, err := (Source{Home: home, Location: p}).Load(ctx); err == nil || !strings.Contains(err.Error(), "altered") {
		t.Fatalf("tampered: %v", err)
	}
	// An unknown key is refused.
	signedCatalog(t, dir, other, Catalog{SchemaVersion: 1, Sequence: 6, Apps: []App{app}})
	if _, err := (Source{Home: home, Location: p}).Load(ctx); err == nil || !strings.Contains(err.Error(), "not signed by a key") {
		t.Fatalf("unknown key: %v", err)
	}
	// An older, validly signed catalog is a rollback.
	signedCatalog(t, dir, priv, Catalog{SchemaVersion: 1, Sequence: 4, Apps: []App{app}})
	if _, err := (Source{Home: home, Location: p}).Load(ctx); err == nil || !strings.Contains(err.Error(), "rollback") {
		t.Fatalf("rollback: %v", err)
	}
	// Offline mode uses the verified copy.
	l, err = (Source{Home: home, Location: p, Offline: true}).Load(ctx)
	if err != nil || l.Sequence != 5 || !l.FromCache {
		t.Fatalf("offline: %+v %v", l, err)
	}
}

func TestCatalogOverHTTPWithETag(t *testing.T) {
	allowHTTP = true
	defer func() { allowHTTP = false }()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	trustKey(t, pub)
	dir := t.TempDir()
	p := signedCatalog(t, dir, priv, Catalog{SchemaVersion: 1, Sequence: 1, Apps: []App{}})
	var mu sync.Mutex
	hits304 := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/catalog.v1.json" && r.Header.Get("If-None-Match") == `"v1"` {
			mu.Lock()
			hits304++
			mu.Unlock()
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		http.ServeFile(w, r, filepath.Join(dir, filepath.Base(r.URL.Path)))
	}))
	defer srv.Close()
	home := t.TempDir()
	src := Source{Home: home, Location: srv.URL + "/catalog.v1.json"}
	if _, err := src.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := src.Load(context.Background()); err != nil || hits304 != 1 {
		t.Fatalf("etag: %v hits=%d", err, hits304)
	}
	srv.Close()
	l, err := src.Load(context.Background())
	if err != nil || !l.Stale {
		t.Fatalf("stale fallback: %+v %v", l, err)
	}
	_ = p
}

func TestExtractRejectsHostileArchives(t *testing.T) {
	cases := map[string]func(*tar.Writer){
		"traversal": func(tw *tar.Writer) {
			tw.WriteHeader(&tar.Header{Name: "../evil", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
			tw.Write([]byte("x"))
		},
		"absolute": func(tw *tar.Writer) {
			tw.WriteHeader(&tar.Header{Name: "/tmp/evil", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
			tw.Write([]byte("x"))
		},
		"symlink": func(tw *tar.Writer) {
			tw.WriteHeader(&tar.Header{Name: "link", Linkname: "/etc", Typeflag: tar.TypeSymlink})
		},
		"hardlink": func(tw *tar.Writer) {
			tw.WriteHeader(&tar.Header{Name: "link", Linkname: "/etc/passwd", Typeflag: tar.TypeLink})
		},
		"device": func(tw *tar.Writer) {
			tw.WriteHeader(&tar.Header{Name: "dev", Typeflag: tar.TypeChar})
		},
		"duplicate": func(tw *tar.Writer) {
			for i := 0; i < 2; i++ {
				tw.WriteHeader(&tar.Header{Name: "a", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
				tw.Write([]byte("x"))
			}
		},
		"oversize": func(tw *tar.Writer) {
			tw.WriteHeader(&tar.Header{Name: "big", Mode: 0o644, Size: 2048, Typeflag: tar.TypeReg})
			tw.Write(make([]byte, 2048))
		},
	}
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) {
			outside := t.TempDir()
			p := filepath.Join(outside, "a.tar.gz")
			writeTar(t, p, fn)
			dest := filepath.Join(outside, "dest")
			os.Mkdir(dest, 0o755)
			if err := Extract(p, dest, 1024); err == nil {
				t.Fatal("accepted")
			}
			if _, err := os.Stat(filepath.Join(outside, "evil")); err == nil {
				t.Fatal("wrote outside the staging root")
			}
		})
	}
}

func TestInstallFromFileUpdateAndRemove(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	b1, rid, rdig := fixtureBundle(t, nil)
	d1, n1 := fileDigest(t, b1)
	app := testApp("0.1.0", "https://github.com/verdictlayer/nexusrun/releases/download/x/b.tar.gz", d1, n1, rid, rdig)
	in := &Installer{Home: home, CheckModel: haveModel}
	rq := Request{App: &app, Release: &app.Releases[0], Target: &app.Releases[0].Targets[0], From: b1}

	rec, changed, err := in.Install(ctx, rq)
	if err != nil || !changed {
		t.Fatalf("install: %v", err)
	}
	if _, err := os.Stat(rec.Launcher()); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(filepath.Join(rec.Dir, "bin", "nexus")); info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("release file left writable: %v", info.Mode())
	}
	// Exact reinstall is a no-op.
	if _, changed, err = in.Install(ctx, rq); err != nil || changed {
		t.Fatalf("reinstall: changed=%v %v", changed, err)
	}
	// ...but a corrupt copy of the same version is still reported.
	short := filepath.Join(t.TempDir(), "short.tar.gz")
	full, _ := os.ReadFile(b1)
	os.WriteFile(short, full[:len(full)/2], 0o644)
	bad := rq
	bad.From = short
	if _, _, err = in.Install(ctx, bad); err == nil {
		t.Fatal("corrupt copy of an installed version accepted")
	}

	// A failed update must leave the active version alone.
	tampered := filepath.Join(t.TempDir(), "t.tar.gz")
	raw, _ := os.ReadFile(b1)
	raw[len(raw)/2] ^= 0xff
	os.WriteFile(tampered, raw, 0o644)
	app2 := testApp("0.2.0", app.Releases[0].Targets[0].BundleURL, d1, n1, rid, rdig)
	if _, _, err := in.Install(ctx, Request{App: &app2, Release: &app2.Releases[0], Target: &app2.Releases[0].Targets[0], From: tampered}); err == nil {
		t.Fatal("tampered bundle accepted")
	}
	if cur, _ := Get(home, app.ID); cur == nil || cur.Version != "0.1.0" {
		t.Fatalf("active version changed after failure: %+v", cur)
	}

	// A bundle whose contents do not match the catalog's unit digest.
	other := app2
	other.Releases = []Release{app2.Releases[0]}
	other.Releases[0].UnitDigest = "sha256:" + strings.Repeat("9", 64)
	if _, _, err := in.Install(ctx, Request{App: &other, Release: &other.Releases[0], Target: &other.Releases[0].Targets[0], From: b1}); err == nil || !strings.Contains(err.Error(), "does not match the signed catalog") {
		t.Fatalf("mismatched unit: %v", err)
	}

	// A good update switches and removes the old version.
	rec2, changed, err := in.Install(ctx, Request{App: &app2, Release: &app2.Releases[0], Target: &app2.Releases[0].Targets[0], From: b1})
	if err != nil || !changed || rec2.Version != "0.2.0" {
		t.Fatalf("update: %v", err)
	}
	if _, err := os.Stat(rec.Dir); !os.IsNotExist(err) {
		t.Fatal("old version left behind")
	}

	// Same version, different digest: refused.
	b3, _, _ := fixtureBundle(t, map[string]string{"extra.txt": "x"})
	d3, n3 := fileDigest(t, b3)
	app3 := testApp("0.2.0", app.Releases[0].Targets[0].BundleURL, d3, n3, rid, rdig)
	if _, _, err := in.Install(ctx, Request{App: &app3, Release: &app3.Releases[0], Target: &app3.Releases[0].Targets[0], From: b3}); err == nil || !strings.Contains(err.Error(), "must never change") {
		t.Fatalf("changed digest: %v", err)
	}

	list, _ := List(home)
	if len(list) != 1 || list[0].Version != "0.2.0" {
		t.Fatalf("list = %+v", list)
	}
	if err := Remove(home, app.ID); err != nil {
		t.Fatal(err)
	}
	if list, _ := List(home); len(list) != 0 {
		t.Fatalf("after remove: %+v", list)
	}
}

func TestInstallDownloadChecksSizeDigestAndRedirects(t *testing.T) {
	allowHTTP = true
	defer func() { allowHTTP = false }()
	b1, rid, rdig := fixtureBundle(t, nil)
	d1, n1 := fileDigest(t, b1)
	raw, _ := os.ReadFile(b1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/good.tar.gz":
			w.Write(raw)
		case "/long.tar.gz":
			w.Write(append(append([]byte{}, raw...), make([]byte, 4096)...))
		case "/redirect.tar.gz":
			http.Redirect(w, r, "https://evil.example/x", http.StatusFound)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	try := func(name string) error {
		app := testApp("0.1.0", srv.URL+"/"+name, d1, n1, rid, rdig)
		_, _, err := (&Installer{Home: t.TempDir(), CheckModel: haveModel}).Install(ctx, Request{App: &app, Release: &app.Releases[0], Target: &app.Releases[0].Targets[0]})
		return err
	}
	if err := try("good.tar.gz"); err != nil {
		t.Fatalf("good download: %v", err)
	}
	if err := try("long.tar.gz"); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("oversized download: %v", err)
	}
	if err := try("redirect.tar.gz"); err == nil || !strings.Contains(err.Error(), "not an official download host") {
		t.Fatalf("redirect: %v", err)
	}
}

func TestConcurrentInstallIsRefused(t *testing.T) {
	home := t.TempDir()
	unlock, err := lock(Root(home))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := Remove(home, "nexusrun/log-inspector"); err == nil || !strings.Contains(err.Error(), "in progress") {
		t.Fatalf("second operation: %v", err)
	}
}

// haveModel stands in for a computer that has already pulled the model.
func haveModel(*Model) error { return nil }

func TestInstallNeedsTheModelAndNoWeights(t *testing.T) {
	ctx := context.Background()
	b, rid, rdig := fixtureBundle(t, nil)
	d, n := fileDigest(t, b)
	app := testApp("0.1.0", "https://github.com/verdictlayer/nexusrun/releases/download/x/b.tar.gz", d, n, rid, rdig)
	rq := Request{App: &app, Release: &app.Releases[0], Target: &app.Releases[0].Targets[0], From: b}

	t.Setenv("OLLAMA_MODELS", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	_, _, err := (&Installer{Home: t.TempDir()}).Install(ctx, rq)
	if err == nil || !strings.Contains(err.Error(), "ollama pull test:1b") {
		t.Fatalf("missing model: %v", err)
	}

	heavy, rid, rdig := fixtureBundle(t, map[string]string{"-models": "none"})
	d, n = fileDigest(t, heavy)
	app = testApp("0.1.0", "https://github.com/verdictlayer/nexusrun/releases/download/x/b.tar.gz", d, n, rid, rdig)
	rq = Request{App: &app, Release: &app.Releases[0], Target: &app.Releases[0].Targets[0], From: heavy}
	_, _, err = (&Installer{Home: t.TempDir(), CheckModel: haveModel}).Install(ctx, rq)
	if err == nil || !strings.Contains(err.Error(), "carries its own model weights") {
		t.Fatalf("bundle with weights: %v", err)
	}

	app.Releases[0].Model.Source = "hf:org/repo/model.gguf"
	if err := (&Catalog{SchemaVersion: 1, Sequence: 1, Apps: []App{app}}).Validate(); err == nil || !strings.Contains(err.Error(), "never carry model weights") {
		t.Fatalf("non-Ollama model accepted: %v", err)
	}
}
