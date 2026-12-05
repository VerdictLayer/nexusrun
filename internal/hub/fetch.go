package hub

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// DefaultCatalogURL is the official catalog.
	DefaultCatalogURL = "https://nexusrun.dev/hub/catalog.v3.json"
	// CatalogEnv overrides the catalog location (a URL or a local file).
	CatalogEnv = "NEXUSRUN_HUB_CATALOG"

	maxSignatureBytes = 64 << 10
)

// Root is the Hub's directory inside the NexusRun home.
func Root(home string) string { return filepath.Join(home, "hub") }

// Source says where a catalog comes from.
type Source struct {
	Home     string
	Location string // URL or file path; empty means CatalogEnv, then the default
	Offline  bool   // use only the verified local copy
	Client   *http.Client
}

// Loaded is a verified catalog.
type Loaded struct {
	*Catalog
	Location  string
	KeyID     string
	Fetched   time.Time
	FromCache bool
	// Stale is set when the catalog could not be refreshed and the last
	// verified copy was used instead. Revocations published since then
	// are not known.
	Stale    bool
	StaleErr error
}

type cacheMeta struct {
	Location string    `json:"location"`
	ETag     string    `json:"etag,omitempty"`
	Fetched  time.Time `json:"fetched"`
	Sequence int64     `json:"sequence"`
	KeyID    string    `json:"keyId"`
}

func (s Source) location() string {
	if s.Location != "" {
		return s.Location
	}
	if v := os.Getenv(CatalogEnv); v != "" {
		return v
	}
	return DefaultCatalogURL
}

func isURL(loc string) bool {
	return strings.HasPrefix(loc, "https://") || strings.HasPrefix(loc, "http://")
}

// cacheDir keeps each catalog location separately, so a private catalog's
// sequence numbers never mix with the official one's.
func (s Source) cacheDir(loc string) string {
	if !isURL(loc) {
		if abs, err := filepath.Abs(loc); err == nil {
			loc = abs
		}
	}
	sum := sha256.Sum256([]byte(loc))
	return filepath.Join(Root(s.Home), "catalogs", hex.EncodeToString(sum[:8]))
}

// Load returns a verified catalog, refreshing it unless Offline is set.
func (s Source) Load(ctx context.Context) (*Loaded, error) {
	keys, err := TrustedKeys()
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, ErrNoTrustedKeys
	}
	loc := s.location()
	dir := s.cacheDir(loc)
	cached, meta, cacheErr := readCache(dir, keys)

	if s.Offline {
		if cached == nil {
			return nil, fmt.Errorf("no verified catalog is stored on this computer (%v); run the command once while online, or pass --catalog with a catalog file and its .sig", cacheErr)
		}
		return cached, nil
	}

	var data, sig []byte
	var etag string
	if isURL(loc) {
		var notModified bool
		data, sig, etag, notModified, err = s.fetchURL(ctx, loc, meta)
		if err == nil && notModified && cached != nil {
			meta.Fetched = time.Now().UTC()
			_ = writeJSON(filepath.Join(dir, "meta.json"), meta)
			cached.Fetched, cached.FromCache = meta.Fetched, false
			return cached, nil
		}
		if err == nil && notModified {
			err = errors.New("server reported no change, but no verified copy is stored")
		}
	} else {
		data, sig, err = readLocal(loc)
	}
	if err != nil {
		if cached != nil && isURL(loc) {
			cached.Stale, cached.StaleErr = true, err
			return cached, nil
		}
		return nil, fmt.Errorf("load catalog %s: %w", loc, err)
	}

	keyID, err := Verify(data, sig, keys)
	if err != nil {
		return nil, fmt.Errorf("catalog %s: %w", loc, err)
	}
	c, err := Parse(data)
	if err != nil {
		return nil, err
	}
	if cached != nil {
		if c.Sequence < cached.Sequence {
			return nil, fmt.Errorf("catalog %s has sequence %d, older than the %d already verified on this computer; refusing a rollback", loc, c.Sequence, cached.Sequence)
		}
		if c.Sequence == cached.Sequence {
			old, _ := os.ReadFile(filepath.Join(dir, "catalog.json"))
			if !bytes.Equal(old, data) {
				return nil, fmt.Errorf("catalog %s changed without a new sequence number; refusing it", loc)
			}
		}
	}
	now := time.Now().UTC()
	if err := writeCache(dir, data, sig, cacheMeta{Location: loc, ETag: etag, Fetched: now, Sequence: c.Sequence, KeyID: keyID}); err != nil {
		return nil, err
	}
	return &Loaded{Catalog: c, Location: loc, KeyID: keyID, Fetched: now}, nil
}

func (s Source) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (s Source) fetchURL(ctx context.Context, loc string, meta *cacheMeta) (data, sig []byte, etag string, notModified bool, err error) {
	if strings.HasPrefix(loc, "http://") && !allowHTTP {
		return nil, nil, "", false, errors.New("catalog URLs must use https")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
	if err != nil {
		return nil, nil, "", false, err
	}
	if meta != nil && meta.ETag != "" && meta.Location == loc {
		req.Header.Set("If-None-Match", meta.ETag)
	}
	resp, err := s.client().Do(req)
	if err != nil {
		return nil, nil, "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return nil, nil, "", true, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, "", false, fmt.Errorf("server answered %s", resp.Status)
	}
	if data, err = readCapped(resp.Body, MaxCatalogBytes); err != nil {
		return nil, nil, "", false, err
	}
	etag = resp.Header.Get("ETag")
	sreq, err := http.NewRequestWithContext(ctx, http.MethodGet, loc+".sig", nil)
	if err != nil {
		return nil, nil, "", false, err
	}
	sresp, err := s.client().Do(sreq)
	if err != nil {
		return nil, nil, "", false, err
	}
	defer sresp.Body.Close()
	if sresp.StatusCode != http.StatusOK {
		return nil, nil, "", false, fmt.Errorf("catalog signature: server answered %s", sresp.Status)
	}
	if sig, err = readCapped(sresp.Body, maxSignatureBytes); err != nil {
		return nil, nil, "", false, err
	}
	return data, sig, etag, false, nil
}

func readLocal(path string) ([]byte, []byte, error) {
	data, err := readFileCapped(path, MaxCatalogBytes)
	if err != nil {
		return nil, nil, err
	}
	sig, err := readFileCapped(path+".sig", maxSignatureBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("catalog signature: %w", err)
	}
	return data, sig, nil
}

func readFileCapped(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readCapped(f, max)
}

func readCapped(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("response is larger than %d bytes", max)
	}
	return b, nil
}

// readCache re-verifies the stored copy every time; a cache is not a
// trust decision.
func readCache(dir string, keys map[string]ed25519.PublicKey) (*Loaded, *cacheMeta, error) {
	var meta cacheMeta
	mb, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, nil, err
	}
	if err := json.Unmarshal(mb, &meta); err != nil {
		return nil, nil, err
	}
	data, sig, err := readLocal(filepath.Join(dir, "catalog.json"))
	if err != nil {
		return nil, &meta, err
	}
	keyID, err := Verify(data, sig, keys)
	if err != nil {
		return nil, &meta, err
	}
	c, err := Parse(data)
	if err != nil {
		return nil, &meta, err
	}
	return &Loaded{Catalog: c, Location: meta.Location, KeyID: keyID, Fetched: meta.Fetched, FromCache: true}, &meta, nil
}

func writeCache(dir string, data, sig []byte, meta cacheMeta) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// The signature is written before the catalog so an interrupted write
	// leaves a pair that fails verification rather than one that passes
	// with the wrong contents.
	if err := atomicWrite(filepath.Join(dir, "catalog.json.sig"), sig, 0o600); err != nil {
		return err
	}
	if err := atomicWrite(filepath.Join(dir, "catalog.json"), data, 0o600); err != nil {
		return err
	}
	return writeJSON(filepath.Join(dir, "meta.json"), meta)
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(path, append(b, '\n'), 0o600)
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(name, mode)
	}
	if err != nil {
		return err
	}
	return os.Rename(name, path)
}
