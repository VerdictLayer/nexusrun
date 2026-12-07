// hub-catalog builds, signs and checks the NexusRun Hub catalog.
//
//	go run ./scripts/hub-catalog keygen -o /secure/path/hub-signing.key
//	go run ./scripts/hub-catalog validate hub/apps
//	go run ./scripts/hub-catalog pack -url https://nexusrun.dev/hub/src/log-inspector-0.1.0.tar.gz \
//	    -o dist/log-inspector-0.1.0.tar.gz examples/hub/log-inspector
//	go run ./scripts/hub-catalog build -apps hub/apps -o dist/hub/catalog.v4.json
//	go run ./scripts/hub-catalog sign -key /secure/path/hub-signing.key dist/hub/catalog.v4.json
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
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/verdictlayer/nexusrun/internal/eval"
	"github.com/verdictlayer/nexusrun/internal/hub"
	"github.com/verdictlayer/nexusrun/internal/manifest"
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
	case "pack":
		err = pack(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "hub-catalog:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: hub-catalog keygen|validate|build|sign|pack ...")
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
			if pr.Source != nil && (nr.Source == nil || nr.Source.Digest != pr.Source.Digest || nr.UnitRef != pr.UnitRef) {
				return fmt.Errorf("%s@%s changed its source; published versions are immutable, publish a new version", pa.ID, pr.Version)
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

// pack writes a unit directory as a reproducible source archive (sorted
// entries, fixed times and owners), checks it the way `nexus hub install`
// will, and prints the release fields to copy into the app's metadata.
func pack(args []string) error {
	fs := flag.NewFlagSet("pack", flag.ExitOnError)
	out := fs.String("o", "", "archive to write")
	url := fs.String("url", "", "https URL the archive will be served from")
	fs.Parse(args)
	if *out == "" || *url == "" || fs.NArg() != 1 {
		return errors.New("usage: pack -url <https URL> -o <archive.tar.gz> <unit dir>")
	}
	dir := fs.Arg(0)
	m, err := manifest.Load(dir)
	if err != nil {
		return err
	}
	if len(m.Models) != 1 {
		return fmt.Errorf("a Hub app declares exactly one model; %s declares %d", m.Ref(), len(m.Models))
	}
	mod := m.Models[0]
	if !(strings.HasPrefix(mod.Source, "ollama:") || strings.HasPrefix(mod.Source, "hf:")) || mod.SHA256 == "" {
		return errors.New("a Hub app's model is an ollama: or hf: source pinned with sha256; Hub apps never carry weights")
	}
	if strings.HasPrefix(mod.Source, "hf:") && mod.SizeBytes <= 0 {
		return errors.New("a Hugging Face model needs size_bytes in nexus.yaml, so installs can check free space first")
	}
	digest := mod.SHA256
	if !strings.HasPrefix(digest, "sha256:") {
		digest = "sha256:" + digest
	}
	var files []string
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if rel == "." {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || !(d.IsDir() || d.Type().IsRegular()) {
			return fmt.Errorf("%s is a link or special file; a source archive holds only files and folders", rel)
		}
		if !d.IsDir() {
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(files)
	f, err := os.OpenFile(*out, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	gz, _ := gzip.NewWriterLevel(f, gzip.BestCompression)
	tw := tar.NewWriter(gz)
	epoch := time.Unix(0, 0).UTC()
	dirs := map[string]bool{}
	for _, name := range files {
		for d := filepath.ToSlash(filepath.Dir(name)); d != "." && !dirs[d]; d = filepath.ToSlash(filepath.Dir(d)) {
			dirs[d] = true
		}
	}
	var dirList []string
	for d := range dirs {
		dirList = append(dirList, d)
	}
	sort.Strings(dirList)
	for _, d := range dirList {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d + "/", Mode: 0o755, ModTime: epoch, Format: tar.FormatUSTAR}); err != nil {
			return err
		}
	}
	for _, name := range files {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(data)), ModTime: epoch, Format: tar.FormatUSTAR}); err != nil {
			return err
		}
		if _, err := tw.Write(data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	data, err := os.ReadFile(*out)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	rel := hub.Release{
		UnitRef: m.Ref(),
		Source:  &hub.AppSource{URL: *url, Digest: "sha256:" + hex.EncodeToString(sum[:]), Bytes: int64(len(data))},
		Model:   &hub.Model{Source: mod.Source, Digest: digest, Bytes: mod.SizeBytes},
		// The release lists what the source declares; CheckSource requires
		// the two to agree.
		Capabilities: append([]string{}, m.Capabilities...),
	}
	// Check the archive exactly as a client will.
	tmp, err := os.MkdirTemp("", "hub-pack-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := hub.Extract(*out, tmp, hub.MaxSourceBytes); err != nil {
		return err
	}
	if err := hub.CheckSource(tmp, &rel); err != nil {
		return err
	}
	if rel.Model.IsOllama() {
		if rm, err := store.ResolvePinnedOllama(rel.Model.OllamaRef(), digest); err == nil {
			rel.Model.Bytes = rm.Size
		} else {
			fmt.Fprintf(os.Stderr, "model size unknown (%v); pull it and pack again\n", err)
		}
	}
	out2 := map[string]any{"unitRef": rel.UnitRef, "source": rel.Source, "model": rel.Model, "capabilities": rel.Capabilities, "files": files}
	// The acceptance gate goes into the release's evaluation, so it can be
	// shown before installing; it must match the suite in the source.
	if path, err := eval.Discover(tmp); err == nil {
		suite, err := eval.Load(path)
		if err != nil {
			return err
		}
		g := suite.EffectiveGate()
		out2["gate"] = map[string]any{"minPassed": g.MinPassed, "required": g.Required, "total": len(suite.Cases)}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out2)
}
