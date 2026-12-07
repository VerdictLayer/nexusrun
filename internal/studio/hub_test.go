package studio

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/verdictlayer/nexusrun/internal/hub"
)

// newHubEnv is a Studio with a Hub catalog signed by a key trusted only in
// this test. The catalog lists one app whose source is never served.
func newHubEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	keys := filepath.Join(t.TempDir(), "keys")
	os.WriteFile(keys, []byte(hub.EncodePublicKey(pub)+"\n"), 0o644)
	t.Setenv(hub.TrustedKeysEnv, keys)
	app := hub.App{
		ID: "nexusrun/log-inspector", Name: "Log Inspector", Summary: "Reads a log.",
		Categories: []string{"devops"}, Publisher: "nexusrun", License: "Apache-2.0",
		SourceURL: "https://github.com/verdictlayer/nexusrun",
		Releases: []hub.Release{{
			Version: "0.2.0", Status: hub.StatusPublished, Published: "2026-12-04",
			UnitRef:             "log-inspector:0.2.0",
			Source:              &hub.AppSource{URL: "https://nexusrun.dev/hub/src/x.tar.gz", Digest: "sha256:" + strings.Repeat("a", 64), Bytes: 10},
			Model:               &hub.Model{Name: "test", Source: "ollama:test:1b", Digest: "sha256:" + strings.Repeat("b", 64), License: "Apache-2.0"},
			RecommendedRAMBytes: 1 << 30,
			Capabilities:        []string{}, Secrets: []string{},
		}},
	}
	b, _ := json.Marshal(hub.Catalog{SchemaVersion: hub.SchemaVersion, Sequence: 7, Apps: []hub.App{app}})
	sig, err := hub.Sign(priv, b)
	if err != nil {
		t.Fatal(err)
	}
	cat := filepath.Join(t.TempDir(), "catalog.v4.json")
	os.WriteFile(cat, b, 0o644)
	os.WriteFile(cat+".sig", sig, 0o644)
	ctx, cancel := context.WithCancel(context.Background())
	e.p.hub = newHubState(ctx, e.p.store.Root, cat, "test")
	t.Cleanup(func() { cancel(); e.p.hub.shutdown() })
	return e
}

func TestHubCatalogAndPlan(t *testing.T) {
	e := newHubEnv(t)
	code, body := e.do("GET", "/api/hub/catalog?refresh=1", nil)
	if code != http.StatusOK || !strings.Contains(string(body), "Log Inspector") {
		t.Fatalf("catalog: %d %s", code, body)
	}
	if code, _ := e.do("POST", "/api/hub/plan", map[string]string{"app": "nexusrun/nope"}); code != http.StatusNotFound {
		t.Fatalf("unknown app: %d", code)
	}
	if code, _ := e.do("POST", "/api/hub/plan", map[string]string{"app": "nexusrun/log-inspector", "version": "9.9.9"}); code != http.StatusNotFound {
		t.Fatalf("unknown version: %d", code)
	}
	if code, _ := e.do("POST", "/api/hub/plan", map[string]any{"app": "nexusrun/log-inspector", "evil": true}); code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d", code)
	}
	code, body = e.do("POST", "/api/hub/plan", map[string]string{"app": "nexusrun/log-inspector"})
	if code != http.StatusOK {
		t.Fatalf("plan: %d %s", code, body)
	}
	var pl struct {
		Plan     string   `json:"plan"`
		Blockers []string `json:"blockers"`
		Steps    []any    `json:"steps"`
	}
	json.Unmarshal(body, &pl)
	if pl.Plan == "" || len(pl.Steps) == 0 {
		t.Fatalf("plan: %s", body)
	}

	// A plan is used once, and an expired one is refused.
	if code, _ := e.do("POST", "/api/hub/install", map[string]string{"plan": "not-a-plan"}); code != http.StatusGone {
		t.Fatalf("unknown plan: %d", code)
	}
	e.p.hub.mu.Lock()
	e.p.hub.plans[pl.Plan].expires = time.Now().Add(-time.Second)
	e.p.hub.mu.Unlock()
	if code, _ := e.do("POST", "/api/hub/install", map[string]string{"plan": pl.Plan}); code != http.StatusGone {
		t.Fatalf("expired plan: %d", code)
	}
	if code, _ := e.do("POST", "/api/hub/install", map[string]string{"plan": pl.Plan}); code != http.StatusGone {
		t.Fatalf("reused plan: %d", code)
	}
}

func TestHubImportOnlyAcceptsACatalogedSource(t *testing.T) {
	e := newHubEnv(t)
	// Without a verified catalog on this computer nothing can be imported.
	imp := func(data []byte) map[string]any { return map[string]any{"name": "app.tar.gz", "data": data} }
	if code, _ := e.do("POST", "/api/hub/import", imp([]byte("x"))); code != http.StatusServiceUnavailable {
		t.Fatalf("no catalog: %d", code)
	}
	e.do("GET", "/api/hub/catalog?refresh=1", nil)
	code, body := e.do("POST", "/api/hub/import", imp([]byte("not the source")))
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("foreign file: %d %s", code, body)
	}
	if code, _ := e.do("POST", "/api/hub/import", imp(make([]byte, hub.MaxSourceBytes+1))); code != http.StatusBadRequest {
		t.Fatalf("oversized file: %d", code)
	}
	if code, _ := e.do("POST", "/api/hub/import", "x", "Content-Type", "application/octet-stream"); code != http.StatusUnsupportedMediaType {
		t.Fatalf("oversized file: %d", code)
	}
	// Refused files leave nothing behind.
	left, _ := filepath.Glob(filepath.Join(hub.Root(e.p.store.Root), ".import-*"))
	if len(left) != 0 {
		t.Fatalf("leftover imports: %v", left)
	}
}

func TestHubAppEndpointsRefuseWhatIsNotInstalled(t *testing.T) {
	e := newHubEnv(t)
	for _, c := range []struct {
		method, path string
		body         any
		want         int
	}{
		{"GET", "/api/hub/app?app=nexusrun/log-inspector", nil, http.StatusNotFound},
		{"GET", "/api/hub/app?app=../../etc", nil, http.StatusNotFound},
		{"GET", "/api/hub/app/sample?app=nexusrun/log-inspector&label=x", nil, http.StatusNotFound},
		{"GET", "/api/hub/app/report?app=nexusrun/log-inspector", nil, http.StatusNotFound},
		{"POST", "/api/hub/app/run", map[string]any{"app": "nexusrun/log-inspector", "values": map[string]any{}}, http.StatusNotFound},
		{"POST", "/api/hub/app/run", map[string]any{"app": "nexusrun/log-inspector", "command": "rm -rf /"}, http.StatusBadRequest},
		{"POST", "/api/hub/app/run", map[string]any{"app": "x", "values": map[string]any{"a": map[string]any{"text": "t", "path": "/etc/passwd"}}}, http.StatusBadRequest},
		{"POST", "/api/hub/app/save", map[string]any{"app": "nexusrun/log-inspector", "text": "hello"}, http.StatusNotFound},
		{"POST", "/api/hub/apps/test", map[string]string{"app": "nexusrun/log-inspector"}, http.StatusNotFound},
		{"POST", "/api/hub/apps/rollback", map[string]string{"app": "nexusrun/log-inspector"}, http.StatusConflict},
		{"GET", "/api/hub/jobs/does-not-exist", nil, http.StatusNotFound},
		{"POST", "/api/hub/jobs/does-not-exist/cancel", map[string]string{}, http.StatusNotFound},
	} {
		code, body := e.do(c.method, c.path, c.body)
		if code != c.want {
			t.Errorf("%s %s: %d, want %d (%s)", c.method, c.path, code, c.want, body)
		}
	}
	code, body := e.do("GET", "/api/hub/apps", nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"apps":[]`) {
		t.Fatalf("apps: %d %s", code, body)
	}
	code, body = e.do("GET", "/api/readiness", nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"status"`) {
		t.Fatalf("readiness: %d %s", code, body)
	}
}

func TestHubRoutesNeedTheToken(t *testing.T) {
	e := newHubEnv(t)
	for _, path := range []string{"/api/readiness", "/api/hub/catalog", "/api/hub/apps"} {
		if code, _ := e.do("GET", path, nil, "Authorization", ""); code != http.StatusUnauthorized && code != http.StatusForbidden {
			t.Errorf("%s without token: %d", path, code)
		}
	}
}
