// hub-catalog builds, signs and checks the NexusRun Hub catalog.
//
//	go run ./scripts/hub-catalog keygen -o /secure/path/hub-signing.key
//	go run ./scripts/hub-catalog validate hub/apps
//	go run ./scripts/hub-catalog measure dist/log-inspector-linux-amd64.tar.gz
//	go run ./scripts/hub-catalog build -apps hub/apps -o dist/hub/catalog.v1.json
//	go run ./scripts/hub-catalog sign -key /secure/path/hub-signing.key dist/hub/catalog.v1.json
//
// The signing key is a base64 Ed25519 seed. Keep it out of this repository;
// in CI pass it through an environment variable with -key-env.
package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/verdictlayer/nexusrun/internal/bundle"
	"github.com/verdictlayer/nexusrun/internal/hub"
	"github.com/verdictlayer/nexusrun/internal/runtimepkg"
	"github.com/verdictlayer/nexusrun/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "keygen":
		err = keygen(os.Args[2:])
	case "validate":
		err = validate(os.Args[2:])
	case "build":
		err = build(os.Args[2:])
	case "sign":
		err = sign(os.Args[2:])
	case "measure":
		err = measure(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "hub-catalog:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: hub-catalog keygen|validate|build|sign|measure ...")
	os.Exit(2)
}

func keygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	out := fs.String("o", "", "where to write the private key (must not exist)")
	fs.Parse(args)
	if *out == "" {
		return errors.New("-o is required")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(*out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintln(f, base64.StdEncoding.EncodeToString(priv.Seed())); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	fmt.Printf("private key: %s (keep it secret; never commit it)\n", *out)
	fmt.Printf("key id:      %s\n", hub.KeyID(pub))
	fmt.Printf("public key:  %s\n", hub.EncodePublicKey(pub))
	fmt.Println("Add the public key to officialKeys in internal/hub/sign.go to trust it.")
	return nil
}

// loadApps reads every hub/apps/<publisher>/<slug>/metadata.json.
func loadApps(dir string) ([]hub.App, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*", "*", "metadata.json"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no */*/metadata.json under %s", dir)
	}
	sort.Strings(files)
	var apps []hub.App
	var errs []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		a, err := hub.ParseApp(b)
		if err != nil {
			errs = append(errs, f+": "+err.Error())
			continue
		}
		rel, _ := filepath.Rel(dir, filepath.Dir(f))
		if filepath.ToSlash(rel) != a.ID {
			errs = append(errs, fmt.Sprintf("%s: id %s does not match its directory %s", f, a.ID, rel))
			continue
		}
		apps = append(apps, *a)
	}
	if len(errs) > 0 {
		return nil, errors.New(strings.Join(errs, "\n"))
	}
	return apps, nil
}

func validate(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: validate <apps-dir>")
	}
	apps, err := loadApps(args[0])
	if err != nil {
		return err
	}
	for _, a := range apps {
		pub := 0
		for _, r := range a.Releases {
			if r.Status != hub.StatusDraft {
				pub++
			}
		}
		fmt.Printf("ok  %s  (%d release(s), %d public)\n", a.ID, len(a.Releases), pub)
	}
	return nil
}

func build(args []string) error {
	fs := flag.NewFlagSet("build", flag.ExitOnError)
	dir := fs.String("apps", "hub/apps", "app metadata directory")
	out := fs.String("o", "", "catalog output path")
	seq := fs.Int64("sequence", 0, "catalog sequence (default: current Unix time)")
	prev := fs.String("previous", "", "the currently published catalog; the new one must not drop or change its releases")
	fs.Parse(args)
	if *out == "" {
		return errors.New("-o is required")
	}
	apps, err := loadApps(*dir)
	if err != nil {
		return err
	}
	// Drafts are work in progress and never published. An app with only
	// drafts is left out entirely.
	var public []hub.App
	for _, a := range apps {
		var rels []hub.Release
		for _, r := range a.Releases {
			if r.Status != hub.StatusDraft {
				rels = append(rels, r)
			}
		}
		if len(rels) > 0 {
			a.Releases = rels
			public = append(public, a)
		}
	}
	now := time.Now().UTC()
	c := hub.Catalog{SchemaVersion: hub.SchemaVersion, Sequence: *seq, Generated: now.Format(time.RFC3339), Apps: public}
	if c.Sequence == 0 {
		c.Sequence = now.Unix()
	}
	if c.Apps == nil {
		c.Apps = []hub.App{}
	}
	if err := c.Validate(); err != nil {
		return err
	}
	if *prev != "" {
		if err := checkImmutable(*prev, &c); err != nil {
			return err
		}
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(*out, append(b, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("wrote %s: %d app(s), sequence %d (unsigned; run sign next)\n", *out, len(c.Apps), c.Sequence)
	return nil
}

// checkImmutable fails when a published release's bundle changed or
// disappeared, or the sequence did not increase.
func checkImmutable(prevPath string, next *hub.Catalog) error {
	b, err := os.ReadFile(prevPath)
	if err != nil {
		return err
	}
	prev, err := hub.Parse(b)
	if err != nil {
		return fmt.Errorf("previous catalog: %w", err)
	}
	if next.Sequence <= prev.Sequence {
		return fmt.Errorf("sequence %d must be greater than the previous %d", next.Sequence, prev.Sequence)
	}
	for _, pa := range prev.Apps {
		na, err := next.Find(pa.ID)
		if err != nil {
			return fmt.Errorf("%s was published and cannot be dropped; mark its releases revoked instead", pa.ID)
		}
		for _, pr := range pa.Releases {
			nr, err := na.Release(pr.Version)
			if err != nil {
				return fmt.Errorf("%s@%s was published and cannot be dropped; mark it revoked instead", pa.ID, pr.Version)
			}
			for _, pt := range pr.Targets {
				nt, err := nr.Target(pt.OS, pt.Arch, pt.Accelerator)
				if err != nil || nt.BundleDigest != pt.BundleDigest || nr.UnitDigest != pr.UnitDigest {
					return fmt.Errorf("%s@%s %s changed its bundle; published versions are immutable, publish a new version", pa.ID, pr.Version, pt.Platform())
				}
			}
		}
	}
	return nil
}

func sign(args []string) error {
	fs := flag.NewFlagSet("sign", flag.ExitOnError)
	keyPath := fs.String("key", "", "private key file")
	keyEnv := fs.String("key-env", "", "environment variable holding the private key")
	fs.Parse(args)
	if fs.NArg() != 1 || (*keyPath == "") == (*keyEnv == "") {
		return errors.New("usage: sign -key FILE | -key-env NAME <catalog.json>")
	}
	var raw string
	if *keyPath != "" {
		b, err := os.ReadFile(*keyPath)
		if err != nil {
			return err
		}
		raw = string(b)
	} else {
		raw = os.Getenv(*keyEnv)
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil || len(seed) != ed25519.SeedSize {
		return errors.New("private key is not a base64 Ed25519 seed")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	path := fs.Arg(0)
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	// Never sign something this client would refuse.
	if _, err := hub.Parse(data); err != nil {
		return err
	}
	sig, err := hub.Sign(priv, data)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".sig", append(sig, '\n'), 0o644); err != nil {
		return err
	}
	keys := map[string]ed25519.PublicKey{hub.KeyID(priv.Public().(ed25519.PublicKey)): priv.Public().(ed25519.PublicKey)}
	if _, err := hub.Verify(data, sig, keys); err != nil {
		return err
	}
	fmt.Printf("signed %s with key %s\n", path, hub.KeyID(priv.Public().(ed25519.PublicKey)))
	return nil
}

// measure prints the target fields for a real bundle archive: its digest
// and size, and what bundle.json inside it says about the unit and runtime.
func measure(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: measure <bundle.tar.gz>")
	}
	f, err := os.Open(args[0])
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	var extracted, agentBytes int64
	var bm bundle.Manifest
	var rm runtimepkg.Metadata
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if hdr.Typeflag == tar.TypeReg {
			extracted += hdr.Size
			if strings.HasPrefix(name, "agent/") {
				agentBytes += hdr.Size
			}
		}
		switch name {
		case "bundle.json":
			if err := json.NewDecoder(tr).Decode(&bm); err != nil {
				return err
			}
		case "runtime/runtime.json":
			if err := json.NewDecoder(tr).Decode(&rm); err != nil {
				return err
			}
		}
	}
	parts := strings.SplitN(bm.Target, "/", 2)
	if bm.Schema != bundle.Schema || len(parts) != 2 {
		return errors.New("not a NexusRun deployment bundle")
	}
	if len(bm.Models) != 1 {
		return errors.New("Hub bundles carry no model weights: build the unit from a pinned ollama: source without --seal")
	}
	// On first run the launcher imports the agent into the bundle's state
	// directory (units/ and blobs/), so the agent's layers are stored twice
	// more beside the extracted bundle. The model stays in Ollama's store and
	// is counted separately. Confirm with du -sb on the installed app after a
	// real run before publishing.
	model := hub.Model{Source: bm.Models[0].Source, Digest: bm.Models[0].Digest}
	if m, err := store.ResolvePinnedOllama(model.OllamaRef(), model.Digest); err == nil {
		model.Bytes = m.Size
	} else {
		fmt.Fprintf(os.Stderr, "model size unknown (%v); pull it and measure again\n", err)
	}
	out := map[string]any{
		"model":      model,
		"unitRef":    bm.Unit,
		"unitDigest": bm.UnitDigest,
		"target": hub.Target{
			OS: parts[0], Arch: parts[1], Accelerator: rm.Accelerator,
			BundleDigest: "sha256:" + hex.EncodeToString(h.Sum(nil)), DownloadBytes: size,
			RequiredDiskBytes: extracted + 2*agentBytes,
			RuntimeID:         bm.RuntimeID, RuntimeDigest: "sha256:" + strings.TrimPrefix(bm.RuntimeDigest, "sha256:"),
			Libc: rm.Libc, CPUFeatures: rm.CPUFeatures,
		},
		"extractedBytes": extracted,
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}
