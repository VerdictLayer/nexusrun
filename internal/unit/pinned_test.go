package unit

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/verdictlayer/nexusrun/internal/manifest"
	"github.com/verdictlayer/nexusrun/internal/store"
)

func TestFleetVerifyDetectsLocalLayerCorruption(t *testing.T) {
	s, err := store.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	write(t, filepath.Join(src, "nexus.yaml"), `apiVersion: nexusrun.dev/v1
name: verification-test
version: 0.1.0
models:
  - id: main
    source: ./model.gguf
entrypoint:
  type: chat
`)
	write(t, filepath.Join(src, "model.gguf"), "dummy weights for a byte-integrity test")
	t.Chdir(src)
	built, err := Build(context.Background(), s, src, BuildOptions{Seal: true})
	if err != nil {
		t.Fatal(err)
	}
	if err = Verify(context.Background(), s, built.Ref); err != nil {
		t.Fatal(err)
	}
	_, manifest, err := Resolve(context.Background(), s, built.Ref)
	if err != nil {
		t.Fatal(err)
	}
	layer := manifest.Layers[len(manifest.Layers)-1]
	path := filepath.Join(s.UnitsDir(), "blobs", "sha256", strings.TrimPrefix(layer.Digest.String(), "sha256:"))
	if err = os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("corrupted"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = Verify(context.Background(), s, built.Ref); err == nil {
		t.Fatal("accepted corrupted local OCI content")
	}
}

// serveRegistry serves a local store's OCI content read-only, the way a
// registry would, and records every blob a client downloads.
func serveRegistry(t *testing.T, s *store.Store) (string, *[]string) {
	t.Helper()
	var fetched []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			return
		}
		parts := strings.Split(r.URL.Path, "/")
		if len(parts) < 4 {
			http.NotFound(w, r)
			return
		}
		kind, ref := parts[len(parts)-2], parts[len(parts)-1]
		b, err := os.ReadFile(filepath.Join(s.UnitsDir(), "blobs", "sha256", strings.TrimPrefix(ref, "sha256:")))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if kind == "manifests" {
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		} else if r.Method == http.MethodGet {
			mu.Lock()
			fetched = append(fetched, ref)
			mu.Unlock()
		}
		w.Header().Set("Docker-Content-Digest", ref)
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), &fetched
}

func TestPullPinnedSelectDownloadsOnlyChosenModels(t *testing.T) {
	ctx := context.Background()
	s, err := store.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	write(t, filepath.Join(src, "nexus.yaml"), `apiVersion: nexusrun.dev/v1
name: selective-pull
version: 0.1.0
models:
  - id: main
    candidates:
      - source: ./small.gguf
      - source: ./large.gguf
entrypoint:
  type: chat
`)
	write(t, filepath.Join(src, "small.gguf"), "small candidate weights")
	write(t, filepath.Join(src, "large.gguf"), "large candidate weights, which no host here should download")
	t.Chdir(src)
	built, err := Build(ctx, s, src, BuildOptions{Seal: true})
	if err != nil {
		t.Fatal(err)
	}
	host, fetched := serveRegistry(t, s)
	repo := host + "/acme/agent"

	layers := map[string]string{}
	choose := func(want string) ChooseModels {
		return func(m *manifest.Manifest, om ocispec.Manifest) (map[string]bool, error) {
			if len(m.Models) != 1 || len(m.Models[0].Candidates) != 2 {
				t.Fatalf("choose was not shown the unit config: %+v", m.Models)
			}
			for _, l := range om.Layers {
				if l.MediaType == MediaTypeModelGGUF {
					layers[l.Annotations[AnnotationModelID]] = l.Digest.String()
				}
			}
			return map[string]bool{layers[want]: true}, nil
		}
	}
	dst, err := store.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = PullPinnedSelect(ctx, dst, repo, built.Digest, "token", choose("main.0")); err != nil {
		t.Fatal(err)
	}
	got := false
	for _, f := range *fetched {
		if f == layers["main.1"] {
			t.Fatal("downloaded a model layer that was not chosen")
		}
		got = got || f == layers["main.0"]
	}
	if !got {
		t.Fatal("the chosen model layer was not downloaded")
	}
	if err = VerifyModels(ctx, dst, built.Digest, []string{layers["main.0"]}); err != nil {
		t.Fatalf("chosen model does not verify: %v", err)
	}
	if err = Verify(ctx, dst, built.Digest); err == nil {
		t.Fatal("full verification accepted an artifact missing a model layer")
	}
	if err = VerifyModels(ctx, dst, built.Digest, []string{"sha256:" + strings.Repeat("0", 64)}); err == nil {
		t.Fatal("accepted a model layer the manifest does not declare")
	}

	// A retry after the first choice's weights were deleted must still fetch
	// the new choice, although the manifest is already present.
	if err = os.Remove(LayerPath(dst, digest.Digest(layers["main.0"]))); err != nil {
		t.Fatal(err)
	}
	if err = PullPinnedSelect(ctx, dst, repo, built.Digest, "token", choose("main.1")); err != nil {
		t.Fatal(err)
	}
	if err = VerifyModels(ctx, dst, built.Digest, []string{layers["main.1"]}); err != nil {
		t.Fatalf("second choice was not fetched: %v", err)
	}

	refused := errors.New("refused")
	if err = PullPinnedSelect(ctx, dst, repo, built.Digest, "token", func(*manifest.Manifest, ocispec.Manifest) (map[string]bool, error) { return nil, refused }); !errors.Is(err, refused) {
		t.Fatalf("choose error not returned as is: %v", err)
	}
}
