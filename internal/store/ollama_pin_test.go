package store

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakeOllama writes a one-model Ollama store and points OLLAMA_MODELS at it.
func fakeOllama(t *testing.T, name, tag string, weights []byte) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("OLLAMA_MODELS", root)
	t.Setenv("HOME", t.TempDir())
	sum := sha256.Sum256(weights)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	blobs := filepath.Join(root, "blobs")
	man := filepath.Join(root, "manifests", "registry.ollama.ai", "library", name)
	for _, d := range []string{blobs, man} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(blobs, strings.Replace(digest, ":", "-", 1)), weights, 0o644); err != nil {
		t.Fatal(err)
	}
	m := `{"config":{"digest":""},"layers":[{"mediaType":"application/vnd.ollama.image.model","digest":"` + digest + `","size":` + strconv.Itoa(len(weights)) + `}]}`
	if err := os.WriteFile(filepath.Join(man, tag), []byte(m), 0o644); err != nil {
		t.Fatal(err)
	}
	return digest
}

func TestOllamaPin(t *testing.T) {
	digest := fakeOllama(t, "tiny", "1b", []byte("GGUF weights"))
	s, err := OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if m, err := s.Resolve("ollama:tiny:1b", digest, nil); err != nil || m.Digest != digest || !m.Shared {
		t.Fatalf("pinned match: %+v %v", m, err)
	}
	if _, err := s.Resolve("ollama:tiny:1b", "", nil); err != nil {
		t.Fatalf("unpinned: %v", err)
	}
	other := "sha256:" + strings.Repeat("c", 64)
	if _, err := s.Resolve("ollama:tiny:1b", other, nil); err == nil || !strings.Contains(err.Error(), "different version") {
		t.Fatalf("mismatch accepted: %v", err)
	}
	if _, ok := s.Cached("ollama:tiny:1b", other); ok {
		t.Fatal("Cached accepted a mismatched pin")
	}
	if _, err := s.Resolve("ollama:absent:2b", "", nil); err == nil || !strings.Contains(err.Error(), "ollama pull absent:2b") {
		t.Fatalf("missing model: %v", err)
	}
}
