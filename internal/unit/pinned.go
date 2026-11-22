package unit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/verdictlayer/nexusrun/internal/manifest"
	"github.com/verdictlayer/nexusrun/internal/store"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/oci"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/retry"
)

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// PullPinned imports exactly one digest using a repository-scoped host credential.
// It does not read or change the user's global registry login or mutable tags.
func PullPinned(ctx context.Context, s *store.Store, repository, wanted, token string) error {
	return PullPinnedSelect(ctx, s, repository, wanted, token, nil)
}

// ChooseModels is shown a unit's manifest before any weights are downloaded,
// and returns the digests of the model layers to fetch.
type ChooseModels func(m *manifest.Manifest, om ocispec.Manifest) (map[string]bool, error)

// PullPinnedSelect is PullPinned that downloads only the model layers choose
// keeps. The manifest, config and every other layer are always fetched. With a
// nil choose, every layer is.
func PullPinnedSelect(ctx context.Context, s *store.Store, repository, wanted, token string, choose ChooseModels) error {
	d, err := digest.Parse(wanted)
	if err != nil || d.Algorithm() != digest.SHA256 || d.Validate() != nil {
		return errors.New("a valid SHA-256 artifact digest is required")
	}
	repo, err := pinnedRepository(repository, token)
	if err != nil {
		return err
	}
	dst, err := oci.New(s.UnitsDir())
	if err != nil {
		return err
	}
	root, err := repo.Resolve(ctx, wanted)
	if err != nil {
		return errors.New("fleet artifact download failed")
	}
	if root.Digest != d {
		return errors.New("fleet artifact digest mismatch")
	}
	raw, cfg, om, m, err := fetchUnitManifest(ctx, repo, root)
	if err != nil {
		return err
	}
	var keep map[string]bool
	if choose != nil {
		if keep, err = choose(m, om); err != nil {
			return err
		}
	}
	// Each blob is copied on its own rather than as one graph: a graph copy
	// stops at a manifest already present, so a retried release whose
	// unselected weights were deleted would never fetch what it now needs.
	if ok, err := dst.Exists(ctx, om.Config); err != nil || !ok {
		if err = dst.Push(ctx, om.Config, bytes.NewReader(cfg)); err != nil {
			return errors.New("fleet artifact could not be stored")
		}
	}
	for _, l := range om.Layers {
		if l.MediaType == MediaTypeModelGGUF && keep != nil && !keep[l.Digest.String()] {
			continue
		}
		if ok, err := dst.Exists(ctx, l); err == nil && ok {
			continue
		}
		if err = oras.CopyGraph(ctx, repo, dst, l, oras.DefaultCopyGraphOptions); err != nil {
			return errors.New("fleet artifact download failed")
		}
	}
	if ok, err := dst.Exists(ctx, root); err != nil || !ok {
		if err = dst.Push(ctx, root, bytes.NewReader(raw)); err != nil {
			return errors.New("fleet artifact could not be stored")
		}
	}
	return nil
}

func pinnedRepository(repository, token string) (*remote.Repository, error) {
	repo, err := remote.NewRepository(repository)
	if err != nil {
		return nil, errors.New("invalid fleet repository")
	}
	repo.PlainHTTP = isLocalRegistry(repo.Reference.Registry)
	repo.Client = &auth.Client{Client: retry.DefaultClient, Cache: auth.NewCache(), Credential: auth.StaticCredential(repo.Reference.Registry, auth.Credential{Username: "fleet", Password: token})}
	return repo, nil
}

// InspectPinned reads one pushed digest's OCI manifest and unit config,
// verified as they are read, without downloading any layer.
func InspectPinned(ctx context.Context, repository, wanted, token string) (*manifest.Manifest, ocispec.Manifest, error) {
	d, err := digest.Parse(wanted)
	if err != nil || d.Algorithm() != digest.SHA256 || d.Validate() != nil {
		return nil, ocispec.Manifest{}, errors.New("a valid SHA-256 artifact digest is required")
	}
	repo, err := pinnedRepository(repository, token)
	if err != nil {
		return nil, ocispec.Manifest{}, err
	}
	root, err := repo.Resolve(ctx, wanted)
	if err != nil || root.Digest != d {
		return nil, ocispec.Manifest{}, errors.New("artifact not found in the registry")
	}
	_, _, om, m, err := fetchUnitManifest(ctx, repo, root)
	return m, om, err
}

// fetchUnitManifest reads and checks a unit's OCI manifest and its config,
// returning the raw bytes of both. Both are verified against their digests
// as they are read.
func fetchUnitManifest(ctx context.Context, f content.Fetcher, desc ocispec.Descriptor) ([]byte, []byte, ocispec.Manifest, *manifest.Manifest, error) {
	var om ocispec.Manifest
	if desc.Size > 1024*1024 {
		return nil, nil, om, nil, errors.New("fleet manifest too large")
	}
	raw, err := content.FetchAll(ctx, f, desc)
	if err != nil {
		return nil, nil, om, nil, errors.New("fleet artifact download failed")
	}
	if err = json.Unmarshal(raw, &om); err != nil {
		return nil, nil, om, nil, errors.New("invalid fleet manifest")
	}
	if om.Config.MediaType != MediaTypeConfig || om.Config.Size > 1024*1024 || len(om.Layers) > 128 {
		return nil, nil, om, nil, errors.New("fleet artifact is not a unit")
	}
	b, err := content.FetchAll(ctx, f, om.Config)
	if err != nil {
		return nil, nil, om, nil, errors.New("fleet artifact download failed")
	}
	var m manifest.Manifest
	if err = json.Unmarshal(b, &m); err != nil {
		return nil, nil, om, nil, errors.New("invalid unit config")
	}
	return raw, b, om, &m, nil
}

// Verify checks the entire local artifact before a fleet candidate is unpacked.
func Verify(ctx context.Context, s *store.Store, ref string) error {
	return VerifyModels(ctx, s, ref, nil)
}

// VerifyModels is Verify for an artifact holding only some of its model
// layers: the manifest, config and every other layer are checked, and of the
// model layers exactly those listed, each of which must be one the manifest
// declares. A nil list checks every model layer.
func VerifyModels(ctx context.Context, s *store.Store, ref string, models []string) error {
	st, err := oci.New(s.UnitsDir())
	if err != nil {
		return err
	}
	desc, err := st.Resolve(ctx, ref)
	if err != nil {
		return err
	}
	if desc.Size > 1024*1024 {
		return errors.New("fleet manifest too large")
	}
	verify := func(d ocispec.Descriptor) error {
		if d.Digest.Validate() != nil || d.Digest.Algorithm() != digest.SHA256 {
			return errors.New("invalid artifact descriptor")
		}
		r, err := st.Fetch(ctx, d)
		if err != nil {
			return err
		}
		defer r.Close()
		v := d.Digest.Verifier()
		n, err := io.Copy(v, contextReader{ctx, r})
		if err != nil {
			return err
		}
		if n != d.Size || !v.Verified() {
			return errors.New("artifact integrity check failed")
		}
		return nil
	}
	if err = verify(desc); err != nil {
		return err
	}
	r, err := st.Fetch(ctx, desc)
	if err != nil {
		return err
	}
	defer r.Close()
	var m ocispec.Manifest
	if err = json.NewDecoder(io.LimitReader(r, 1024*1024)).Decode(&m); err != nil {
		return err
	}
	if len(m.Layers) > 128 {
		return errors.New("too many fleet artifact layers")
	}
	want := map[string]bool{}
	for _, d := range models {
		want[d] = true
	}
	for _, d := range append([]ocispec.Descriptor{m.Config}, m.Layers...) {
		if d.MediaType == MediaTypeModelGGUF && models != nil {
			if !want[d.Digest.String()] {
				continue
			}
			delete(want, d.Digest.String())
		}
		if err = verify(d); err != nil {
			return err
		}
	}
	if len(want) > 0 {
		return errors.New("selected model layer is not part of the artifact")
	}
	return nil
}

// LayerPath is where an artifact's layer is stored on disk. Fleet runs sealed
// weights from here, after verifying them, rather than from a second copy.
func LayerPath(s *store.Store, d digest.Digest) string {
	return filepath.Join(s.UnitsDir(), "blobs", d.Algorithm().String(), d.Encoded())
}
