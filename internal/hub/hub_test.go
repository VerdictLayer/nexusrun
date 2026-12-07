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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

const modelDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"

// unitYAML is a minimal Hub app source for version v.
func unitYAML(v, extra string) string {
	return `apiVersion: nexusrun.dev/v1
name: log-inspector
version: ` + v + `
description: test app
license: Apache-2.0
models:
  - id: main
    source: ollama:test:1b
    sha256: ` + strings.TrimPrefix(modelDigest, "sha256:") + `
entrypoint:
  type: chat
  system_prompt: Read the log.
` + extra
}

// fixtureSource builds a unit source archive for version v; files override
// or add entries.
func fixtureSource(t *testing.T, v string, files map[string]string) string {
	t.Helper()
	all := map[string]string{"nexus.yaml": unitYAML(v, ""), "evals/suite.yaml": "name: x\n"}
	for k, val := range files {
		if val == "" {
			delete(all, k)
		} else {
			all[k] = val
		}
	}
	path := filepath.Join(t.TempDir(), "app.tar.gz")
	writeTar(t, path, func(tw *tar.Writer) {
		for name, body := range all {
			tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
			tw.Write([]byte(body))
		}
	})
	return path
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

func testApp(version, url, digest string, size int64) App {
	return App{
		ID: "nexusrun/log-inspector", Name: "Log Inspector", Summary: "Reads a log and points at likely problems.",
		Categories: []string{"devops"}, Publisher: "nexusrun", License: "Apache-2.0",
		SourceURL: "https://github.com/verdictlayer/nexusrun",
		Releases: []Release{{
			Version: version, Status: StatusPublished, Published: "2026-12-02",
			UnitRef:             "log-inspector:" + version,
			Source:              &AppSource{URL: url, Digest: digest, Bytes: size},
			Model:               &Model{Name: "test", Source: "ollama:test:1b", Digest: modelDigest, License: "Apache-2.0"},
			RecommendedRAMBytes: 1 << 30,
			Capabilities:        []string{}, Secrets: []string{},
		}},
	}
}

const srcURL = "https://nexusrun.dev/hub/src/nexusrun/log-inspector.tar.gz"

func someApp(version string) App {
	return testApp(version, srcURL, "sha256:"+strings.Repeat("a", 64), 10)
}

func TestValidateRejectsBadCatalogs(t *testing.T) {
	good := someApp("0.1.0")
	c := Catalog{SchemaVersion: SchemaVersion, Sequence: 1, Apps: []App{good}}
	if err := c.Validate(); err != nil {
		t.Fatalf("good catalog rejected: %v", err)
	}
	cases := map[string]func(c *Catalog){
		"duplicate id":      func(c *Catalog) { c.Apps = append(c.Apps, c.Apps[0]) },
		"bad version":       func(c *Catalog) { c.Apps[0].Releases[0].Version = "1.0" },
		"duplicate version": func(c *Catalog) { c.Apps[0].Releases = append(c.Apps[0].Releases, c.Apps[0].Releases[0]) },
		"placeholder digest": func(c *Catalog) {
			c.Apps[0].Releases[0].Source.Digest = "sha256:<64 hex characters>"
		},
		"zero size":       func(c *Catalog) { c.Apps[0].Releases[0].Source.Bytes = 0 },
		"huge source":     func(c *Catalog) { c.Apps[0].Releases[0].Source.Bytes = MaxSourceBytes + 1 },
		"foreign host":    func(c *Catalog) { c.Apps[0].Releases[0].Source.URL = "https://evil.example/b.tar.gz" },
		"http":            func(c *Catalog) { c.Apps[0].Releases[0].Source.URL = "http://nexusrun.dev/b.tar.gz" },
		"no source":       func(c *Catalog) { c.Apps[0].Releases[0].Source = nil },
		"no unit":         func(c *Catalog) { c.Apps[0].Releases[0].UnitRef = "" },
		"no memory":       func(c *Catalog) { c.Apps[0].Releases[0].RecommendedRAMBytes = 0 },
		"weights model":   func(c *Catalog) { c.Apps[0].Releases[0].Model.Source = "hf:org/repo/model.gguf" },
		"draft":           func(c *Catalog) { c.Apps[0].Releases[0].Status = StatusDraft },
		"secret value":    func(c *Catalog) { c.Apps[0].Releases[0].Secrets = []string{"sk-abc123"} },
		"publisher":       func(c *Catalog) { c.Apps[0].Publisher = "someone" },
		"schema v1":       func(c *Catalog) { c.SchemaVersion = 1 },
		"unknown cap":     func(c *Catalog) { c.Apps[0].Releases[0].Capabilities = []string{"root"} },
		"missing secrets": func(c *Catalog) { c.Apps[0].Releases[0].Secrets = nil },
		"documents in v3": func(c *Catalog) { c.SchemaVersion = 3; c.Apps[0].Releases[0].Capabilities = []string{"documents"} },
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
	docs := c
	docs.Apps = append([]App(nil), c.Apps...)
	docs.Apps[0].Releases = append([]Release(nil), c.Apps[0].Releases...)
	docs.Apps[0].Releases[0].Capabilities = []string{"documents"}
	if err := docs.Validate(); err != nil {
		t.Fatalf("documents app in schema %d: %v", SchemaVersion, err)
	}
	if _, err := Parse([]byte(`{"schemaVersion":2,"sequence":1,"apps":[],"extra":1}`)); err == nil {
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
	p := filepath.Join(dir, "catalog.v2.json")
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
	app := someApp("0.1.0")
	ctx := context.Background()

	t.Setenv(TrustedKeysEnv, "")
	p := signedCatalog(t, dir, priv, Catalog{SchemaVersion: SchemaVersion, Sequence: 5, Apps: []App{app}})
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
	signedCatalog(t, dir, other, Catalog{SchemaVersion: SchemaVersion, Sequence: 6, Apps: []App{app}})
	if _, err := (Source{Home: home, Location: p}).Load(ctx); err == nil || !strings.Contains(err.Error(), "not signed by a key") {
		t.Fatalf("unknown key: %v", err)
	}
	// An older, validly signed catalog is a rollback.
	signedCatalog(t, dir, priv, Catalog{SchemaVersion: SchemaVersion, Sequence: 4, Apps: []App{app}})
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
	p := signedCatalog(t, dir, priv, Catalog{SchemaVersion: SchemaVersion, Sequence: 1, Apps: []App{}})
	var mu sync.Mutex
	hits304 := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/catalog.v2.json" && r.Header.Get("If-None-Match") == `"v1"` {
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
	src := Source{Home: home, Location: srv.URL + "/catalog.v2.json"}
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
	s1 := fixtureSource(t, "0.1.0", nil)
	d1, n1 := fileDigest(t, s1)
	app := testApp("0.1.0", srcURL, d1, n1)
	in := &Installer{Home: home, CheckModel: haveModel}
	rq := Request{App: &app, Release: &app.Releases[0], From: s1}

	rec, changed, err := in.Install(ctx, rq)
	if err != nil || !changed || !rec.Current() {
		t.Fatalf("install: %v", err)
	}
	if info, _ := os.Stat(filepath.Join(rec.Dir, "nexus.yaml")); info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("release file left writable: %v", info.Mode())
	}
	// Exact reinstall is a no-op.
	if _, changed, err = in.Install(ctx, rq); err != nil || changed {
		t.Fatalf("reinstall: changed=%v %v", changed, err)
	}
	// ...but a corrupt copy of the same version is still reported.
	short := filepath.Join(t.TempDir(), "short.tar.gz")
	full, _ := os.ReadFile(s1)
	os.WriteFile(short, full[:len(full)/2], 0o644)
	bad := rq
	bad.From = short
	if _, _, err = in.Install(ctx, bad); err == nil {
		t.Fatal("corrupt copy of an installed version accepted")
	}

	// A failed update must leave the active version alone.
	s2 := fixtureSource(t, "0.2.0", nil)
	d2, n2 := fileDigest(t, s2)
	tampered := filepath.Join(t.TempDir(), "t.tar.gz")
	raw, _ := os.ReadFile(s2)
	raw[len(raw)/2] ^= 0xff
	os.WriteFile(tampered, raw, 0o644)
	app2 := testApp("0.2.0", srcURL, d2, n2)
	if _, _, err := in.Install(ctx, Request{App: &app2, Release: &app2.Releases[0], From: tampered}); err == nil {
		t.Fatal("tampered source accepted")
	}
	if cur, _ := Get(home, app.ID); cur == nil || cur.Version != "0.1.0" {
		t.Fatalf("active version changed after failure: %+v", cur)
	}

	// A source whose unit is not the one the catalog names.
	wrong := testApp("0.2.0", srcURL, d1, n1)
	if _, _, err := in.Install(ctx, Request{App: &wrong, Release: &wrong.Releases[0], From: s1}); err == nil || !strings.Contains(err.Error(), "does not match the signed catalog") {
		t.Fatalf("mismatched unit: %v", err)
	}

	// A good update switches and keeps the old version for rollback.
	rec2, changed, err := in.Install(ctx, Request{App: &app2, Release: &app2.Releases[0], From: s2})
	if err != nil || !changed || rec2.Version != "0.2.0" {
		t.Fatalf("update: %v", err)
	}
	if rec2.Previous == nil || rec2.Previous.Version != "0.1.0" || rec2.Previous.Verify() != nil {
		t.Fatalf("previous version not kept: %+v", rec2.Previous)
	}
	if err := rec2.Verify(); err != nil {
		t.Fatal(err)
	}

	// Rollback restores it, and can itself be undone.
	back, err := Rollback(home, app.ID)
	if err != nil || back.Version != "0.1.0" || back.Previous == nil || back.Previous.Version != "0.2.0" {
		t.Fatalf("rollback: %+v %v", back, err)
	}
	if fwd, err := Rollback(home, app.ID); err != nil || fwd.Version != "0.2.0" {
		t.Fatalf("roll forward: %+v %v", fwd, err)
	}

	// A file changed after install is noticed.
	unitFile := filepath.Join(rec2.Dir, "nexus.yaml")
	_ = os.Chmod(unitFile, 0o644)
	if err := os.WriteFile(unitFile, []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rec2.Verify(); err == nil {
		t.Fatal("tampered file not noticed")
	}
	// Reinstalling the same version repairs it instead of reporting it
	// installed.
	if r, changed, err := in.Install(ctx, Request{App: &app2, Release: &app2.Releases[0], From: s2}); err != nil || !changed || r.Verify() != nil {
		t.Fatalf("repair: changed=%v err=%v", changed, err)
	}
	_ = rec

	// Same version, different digest: refused.
	s3 := fixtureSource(t, "0.2.0", map[string]string{"README.md": "x"})
	d3, n3 := fileDigest(t, s3)
	app3 := testApp("0.2.0", srcURL, d3, n3)
	if _, _, err := in.Install(ctx, Request{App: &app3, Release: &app3.Releases[0], From: s3}); err == nil || !strings.Contains(err.Error(), "must never change") {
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

// An install made by NexusRun v0.2.0 (a bundle, no source) is replaced by
// the same version's source rather than reported as installed.
func TestOlderBundleInstallIsReplaced(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(appDir(home, "nexusrun/log-inspector"), "0.1.0")
	os.MkdirAll(filepath.Join(dir, "bin"), 0o755)
	os.WriteFile(filepath.Join(dir, "bin", "nexus"), []byte("x"), 0o555)
	writeJSON(filepath.Join(filepath.Dir(dir), "installed.json"), map[string]any{
		"id": "nexusrun/log-inspector", "version": "0.1.0", "bundleDigest": "sha256:" + strings.Repeat("3", 64), "dir": dir})
	old, err := Get(home, "nexusrun/log-inspector")
	if err != nil || old == nil || old.Current() {
		t.Fatalf("old record: %+v %v", old, err)
	}
	src := fixtureSource(t, "0.1.0", nil)
	d, n := fileDigest(t, src)
	app := testApp("0.1.0", srcURL, d, n)
	rec, changed, err := (&Installer{Home: home, CheckModel: haveModel}).Install(context.Background(), Request{App: &app, Release: &app.Releases[0], From: src})
	if err != nil || !changed || !rec.Current() {
		t.Fatalf("replace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "bin")); !os.IsNotExist(err) {
		t.Fatal("old bundle files left behind")
	}
}

func TestInstallDownloadChecksSizeDigestAndRedirects(t *testing.T) {
	allowHTTP = true
	defer func() { allowHTTP = false }()
	s1 := fixtureSource(t, "0.1.0", nil)
	d1, n1 := fileDigest(t, s1)
	raw, _ := os.ReadFile(s1)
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
		app := testApp("0.1.0", srv.URL+"/"+name, d1, n1)
		_, _, err := (&Installer{Home: t.TempDir(), CheckModel: haveModel}).Install(ctx, Request{App: &app, Release: &app.Releases[0]})
		return err
	}
	if err := try("good.tar.gz"); err != nil {
		t.Fatalf("good download: %v", err)
	}
	// Progress names the release's file, not the temporary download.
	var logged []string
	app := testApp("0.1.0", srv.URL+"/good.tar.gz", d1, n1)
	in := &Installer{Home: t.TempDir(), CheckModel: haveModel, Logf: func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }}
	if _, _, err := in.Install(ctx, Request{App: &app, Release: &app.Releases[0]}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(logged, "verifying and unpacking good.tar.gz") {
		t.Fatalf("log = %q", logged)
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

func TestInstallNeedsTheModel(t *testing.T) {
	src := fixtureSource(t, "0.1.0", nil)
	d, n := fileDigest(t, src)
	app := testApp("0.1.0", srcURL, d, n)
	t.Setenv("OLLAMA_MODELS", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	_, _, err := (&Installer{Home: t.TempDir()}).Install(context.Background(), Request{App: &app, Release: &app.Releases[0], From: src})
	if err == nil || !strings.Contains(err.Error(), "ollama pull test:1b") {
		t.Fatalf("missing model: %v", err)
	}
}

func TestCheckSourceRefusesWhatHubAppsMayNotDo(t *testing.T) {
	cases := map[string]string{
		"other model":         strings.Replace(unitYAML("0.1.0", ""), "ollama:test:1b", "ollama:other:1b", 1),
		"no pin":              strings.Replace(unitYAML("0.1.0", ""), "    sha256: "+strings.TrimPrefix(modelDigest, "sha256:")+"\n", "", 1),
		"weights":             strings.Replace(unitYAML("0.1.0", ""), "ollama:test:1b", "./model.gguf", 1),
		"script":              strings.Replace(unitYAML("0.1.0", ""), "type: chat", "type: script\n  command: [./run.sh]", 1),
		"secrets":             unitYAML("0.1.0", "secrets:\n  - name: API_KEY\n"),
		"unlisted capability": unitYAML("0.1.0", "capabilities: [documents]\n"),
	}
	for name, yaml := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			os.WriteFile(filepath.Join(dir, "nexus.yaml"), []byte(yaml), 0o644)
			os.WriteFile(filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\n"), 0o755)
			app := someApp("0.1.0")
			if err := CheckSource(dir, &app.Releases[0]); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "nexus.yaml"), []byte(unitYAML("0.1.0", "")), 0o644)
	app := someApp("0.1.0")
	if err := CheckSource(dir, &app.Releases[0]); err != nil {
		t.Fatalf("good source: %v", err)
	}
	// A capability the catalog lists, and the source declares, is fine;
	// the catalog listing one the source lacks is a mismatch too.
	dir = t.TempDir()
	os.WriteFile(filepath.Join(dir, "nexus.yaml"), []byte(unitYAML("0.1.0", "capabilities: [documents]\n")), 0o644)
	app.Releases[0].Capabilities = []string{"documents"}
	if err := CheckSource(dir, &app.Releases[0]); err == nil || !strings.Contains(err.Error(), "collection input") {
		t.Fatalf("documents app without a collection form: %v", err)
	}
	os.WriteFile(filepath.Join(dir, "app-ui.yaml"), []byte(docsAppUI), 0o644)
	if err := CheckSource(dir, &app.Releases[0]); err != nil {
		t.Fatalf("listed capability: %v", err)
	}
	dir = t.TempDir()
	os.WriteFile(filepath.Join(dir, "nexus.yaml"), []byte(unitYAML("0.1.0", "")), 0o644)
	if err := CheckSource(dir, &app.Releases[0]); err == nil || !strings.Contains(err.Error(), "capabilities") {
		t.Fatalf("catalog lists more: %v", err)
	}
}

const docsAppUI = `schemaVersion: 1
kind: application-ui
layout: form
title: Docs
inputs:
  - {id: collection, type: collection, label: Documents, bind: collection}
  - {id: question, type: textarea, label: Question, bind: prompt, required: true}
submit: {label: Ask, action: run}
outputs:
  - {id: answer, type: answer, label: Answer}
`
