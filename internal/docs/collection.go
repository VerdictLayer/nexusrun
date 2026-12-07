package docs

import (
	"bytes"
	"crypto/rand"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A collection lives in its own directory under the store root:
//
//	<root>/<collection id>/CURRENT            names the active generation
//	<root>/<collection id>/gen-000007/        one immutable generation
//	    snapshot.gob                          documents, chunks and index
//	    meta.json                             small summary for listing
//	<root>/<collection id>/.staging-*         a generation being written
//
// Every change writes a complete new generation into a staging directory,
// syncs it, renames it into place and only then switches CURRENT with an
// atomic rename. A crash at any point leaves the previous generation active
// and complete; staging leftovers are removed the next time the collection is
// changed. Readers load the generation CURRENT names, so they always see one
// consistent snapshot. Only extracted text is kept, never the original files.

// FormatVersion is the on-disk snapshot layout.
const FormatVersion = 1

// CollectionLimits bounds one collection.
type CollectionLimits struct {
	Documents      int
	ExtractedBytes int64
}

// DefaultCollectionLimits come from the PRD (section 5.1), with total
// extracted text in place of retained source bytes because originals are not
// kept.
var DefaultCollectionLimits = CollectionLimits{Documents: 100, ExtractedBytes: 200 << 20}

// Meta summarizes a collection.
type Meta struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Created    time.Time `json:"created"`
	Updated    time.Time `json:"updated"`
	Generation int       `json:"generation"`
	Documents  int       `json:"documents"`
	Chunks     int       `json:"chunks"`
}

// DocRecord is a stored document: its identity, status and extracted text.
type DocRecord struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Title         string    `json:"title,omitempty"` // first line of text, for telling documents apart
	Format        Format    `json:"format"`
	Digest        string    `json:"digest"`
	Bytes         int64     `json:"bytes"`
	ParserVersion int       `json:"parserVersion"`
	Pages         int       `json:"pages,omitempty"` // PDF
	Lines         int       `json:"lines,omitempty"` // text and Markdown
	EmptyPages    []int     `json:"emptyPages,omitempty"`
	Warnings      []string  `json:"warnings,omitempty"`
	Added         time.Time `json:"added"`
	Units         []Unit    `json:"-"`
}

// StoredChunk is a chunk bound to the document it came from.
type StoredChunk struct {
	Doc   string // DocRecord.ID
	Chunk Chunk
}

// Snapshot is one immutable generation of a collection.
type Snapshot struct {
	FormatVersion  int
	ChunkerVersion int
	Meta           Meta
	Docs           []DocRecord
	Chunks         []StoredChunk
	Index          *Index
}

// Store holds collections under Root.
type Store struct {
	Root   string
	Limits CollectionLimits
	now    func() time.Time
}

// NewStore returns a store rooted at root with the default limits.
func NewStore(root string) *Store {
	return &Store{Root: root, Limits: DefaultCollectionLimits, now: time.Now}
}

var idPattern = regexp.MustCompile(`^(col|doc)_[0-9a-f]{16}$`)

// ErrNotFound is returned for an unknown collection or document. It never
// says whether an ID exists elsewhere.
var ErrNotFound = errors.New("not found")

func newID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand does not fail on supported systems
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

// dir returns a collection's directory, refusing anything that is not a
// well-formed collection ID so an ID can never name a path elsewhere.
func (s *Store) dir(id string) (string, error) {
	if !idPattern.MatchString(id) || !strings.HasPrefix(id, "col_") {
		return "", fmt.Errorf("collection %q: %w", id, ErrNotFound)
	}
	return filepath.Join(s.Root, id), nil
}

// Create makes an empty collection.
func (s *Store) Create(name string) (*Meta, error) {
	name = strings.TrimSpace(DisplayName(name))
	if name == "" || name == "document" {
		return nil, errors.New("a collection needs a name")
	}
	if err := os.MkdirAll(s.Root, 0o700); err != nil {
		return nil, err
	}
	id := newID("col")
	dir, _ := s.dir(id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	now := s.now().UTC()
	snap := &Snapshot{FormatVersion: FormatVersion, ChunkerVersion: ChunkerVersion,
		Meta: Meta{ID: id, Name: name, Created: now, Updated: now}, Index: BuildIndex(nil)}
	if err := s.commit(dir, snap); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return &snap.Meta, nil
}

// List returns every collection, by name.
func (s *Store) List() ([]Meta, error) {
	entries, err := os.ReadDir(s.Root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Meta
	for _, e := range entries {
		dir, err := s.dir(e.Name())
		if err != nil || !e.IsDir() {
			continue
		}
		gen, err := readCurrent(dir)
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, gen, "meta.json"))
		if err != nil {
			continue
		}
		var m Meta
		if json.Unmarshal(b, &m) == nil && m.ID == e.Name() {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Snapshot loads a collection's active generation.
func (s *Store) Snapshot(id string) (*Snapshot, error) {
	dir, err := s.dir(id)
	if err != nil {
		return nil, err
	}
	// A writer may remove an old generation between reading CURRENT and
	// opening it; reading CURRENT again then finds the newer one.
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		gen, err := readCurrent(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("collection %s: %w", id, ErrNotFound)
			}
			return nil, err
		}
		snap, err := loadSnapshot(filepath.Join(dir, gen))
		if err == nil {
			if snap.Meta.ID != id {
				return nil, fmt.Errorf("collection %s: stored data belongs to another collection", id)
			}
			return snap, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// Delete removes a collection and all of its extracted text and index.
func (s *Store) Delete(id string) error {
	dir, err := s.dir(id)
	if err != nil {
		return err
	}
	unlock, err := lockDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("collection %s: %w", id, ErrNotFound)
		}
		return err
	}
	defer unlock()
	// Rename first so a concurrent reader sees the collection vanish whole,
	// never half-deleted.
	trash := filepath.Join(s.Root, ".deleted-"+id+"-"+strconv.FormatInt(s.now().UnixNano(), 36))
	if err := os.Rename(dir, trash); err != nil {
		return err
	}
	return os.RemoveAll(trash)
}

// ImportResult reports what one import did, document by document.
type ImportResult struct {
	Added      []DocRecord `json:"added"`
	Duplicates []string    `json:"duplicates,omitempty"` // display names already in the collection
	Meta       Meta        `json:"collection"`
}

// Import adds parsed documents in one atomic change: either all of them
// become searchable together, or none do and the collection is unchanged.
// A document whose bytes are already in this collection is skipped and
// reported, not added twice.
func (s *Store) Import(id string, docs []*Document) (*ImportResult, error) {
	res := &ImportResult{}
	err := s.change(id, func(snap *Snapshot) error {
		have := map[string]bool{}
		var extracted int64
		for _, d := range snap.Docs {
			have[d.Digest] = true
			extracted += unitBytes(d.Units)
		}
		now := s.now().UTC()
		for _, doc := range docs {
			if have[doc.Digest] {
				res.Duplicates = append(res.Duplicates, doc.Name)
				continue
			}
			have[doc.Digest] = true
			if len(snap.Docs)+1 > s.Limits.Documents {
				return errf(CodeLimitExceeded, "a collection holds at most %d documents", s.Limits.Documents)
			}
			extracted += unitBytes(doc.Units)
			if extracted > s.Limits.ExtractedBytes {
				return errf(CodeLimitExceeded, "a collection holds at most %s of text; %s does not fit", humanBytes(s.Limits.ExtractedBytes), doc.Name)
			}
			rec := DocRecord{
				ID: newID("doc"), Name: doc.Name, Title: docTitle(doc.Units), Format: doc.Format, Digest: doc.Digest,
				Bytes: doc.Bytes, ParserVersion: doc.ParserVersion, Warnings: doc.Warnings,
				Added: now, Units: doc.Units,
			}
			for _, u := range doc.Units {
				if u.Locator.Page > 0 {
					rec.Pages++
					if len(u.Flags) > 0 && u.Flags[0] == "empty" {
						rec.EmptyPages = append(rec.EmptyPages, u.Locator.Page)
					}
				} else if u.Locator.EndLine > rec.Lines {
					rec.Lines = u.Locator.EndLine
				}
			}
			snap.Docs = append(snap.Docs, rec)
			res.Added = append(res.Added, rec)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	snap, err := s.Snapshot(id)
	if err != nil {
		return nil, err
	}
	res.Meta = snap.Meta
	return res, nil
}

// Remove deletes one document's text and index entries from a collection.
func (s *Store) Remove(id, docID string) error {
	return s.change(id, func(snap *Snapshot) error {
		for i, d := range snap.Docs {
			if d.ID == docID {
				snap.Docs = append(snap.Docs[:i], snap.Docs[i+1:]...)
				return nil
			}
		}
		return fmt.Errorf("document %q: %w", docID, ErrNotFound)
	})
}

// Reindex rebuilds chunks and the index from the stored text, for example
// after a chunker or index version change. It does not need the originals.
func (s *Store) Reindex(id string) error {
	return s.change(id, func(*Snapshot) error { return nil })
}

// change applies fn to a copy of the active generation under the collection
// lock, rebuilds chunks and index, and commits the result as a new
// generation.
func (s *Store) change(id string, fn func(*Snapshot) error) error {
	dir, err := s.dir(id)
	if err != nil {
		return err
	}
	unlock, err := lockDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("collection %s: %w", id, ErrNotFound)
		}
		return err
	}
	defer unlock()
	cleanStaging(dir)
	snap, err := s.Snapshot(id)
	if err != nil {
		return err
	}
	if err := fn(snap); err != nil {
		return err
	}
	rebuild(snap)
	snap.Meta.Updated = s.now().UTC()
	return s.commit(dir, snap)
}

// rebuild recomputes chunks and the index from the documents' units.
func rebuild(snap *Snapshot) {
	snap.Chunks = snap.Chunks[:0]
	var texts []string
	for _, d := range snap.Docs {
		doc := &Document{Digest: d.Digest, Units: d.Units}
		for _, c := range ChunkDocument(doc, DefaultChunkOptions) {
			snap.Chunks = append(snap.Chunks, StoredChunk{Doc: d.ID, Chunk: c})
			// The document title and section heading are indexed with
			// each chunk (not shown), so a PDF table page is known to
			// belong to the "HX-200 ... Manual" even when the page never
			// names the product.
			header := d.Title
			if c.Locator.Heading != "" {
				header += " › " + c.Locator.Heading
			}
			texts = append(texts, header+"\n"+c.Text)
		}
	}
	snap.Index = BuildIndex(texts)
	snap.ChunkerVersion = ChunkerVersion
	snap.FormatVersion = FormatVersion
	snap.Meta.Documents = len(snap.Docs)
	snap.Meta.Chunks = len(snap.Chunks)
}

// commit writes snap as the next generation and makes it current.
func (s *Store) commit(dir string, snap *Snapshot) error {
	prev, _ := readCurrent(dir)
	snap.Meta.Generation++
	gen := fmt.Sprintf("gen-%06d", snap.Meta.Generation)
	staging, err := os.MkdirTemp(dir, ".staging-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging) // no-op once renamed
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(snap); err != nil {
		return err
	}
	if err := writeSynced(filepath.Join(staging, "snapshot.gob"), buf.Bytes()); err != nil {
		return err
	}
	meta, _ := json.MarshalIndent(snap.Meta, "", "  ")
	if err := writeSynced(filepath.Join(staging, "meta.json"), append(meta, '\n')); err != nil {
		return err
	}
	if err := syncDir(staging); err != nil {
		return err
	}
	if err := os.Rename(staging, filepath.Join(dir, gen)); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(dir, "CURRENT"), []byte(gen+"\n")); err != nil {
		return err
	}
	// Keep the previous generation for readers that opened it a moment ago;
	// remove anything older.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, "gen-") && n != gen && n != prev {
			os.RemoveAll(filepath.Join(dir, n))
		}
	}
	return nil
}

func readCurrent(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, "CURRENT"))
	if err != nil {
		return "", err
	}
	gen := strings.TrimSpace(string(b))
	if !regexp.MustCompile(`^gen-[0-9]{6,}$`).MatchString(gen) {
		return "", fmt.Errorf("%s: CURRENT is damaged", dir)
	}
	return gen, nil
}

func loadSnapshot(genDir string) (*Snapshot, error) {
	f, err := os.Open(filepath.Join(genDir, "snapshot.gob"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var snap Snapshot
	if err := gob.NewDecoder(f).Decode(&snap); err != nil {
		return nil, fmt.Errorf("%s: damaged snapshot: %w", genDir, err)
	}
	if snap.FormatVersion != FormatVersion {
		return nil, fmt.Errorf("collection was written by a different NexusRun (format %d); this one reads format %d", snap.FormatVersion, FormatVersion)
	}
	if snap.Index == nil {
		snap.Index = BuildIndex(nil)
	}
	return &snap, nil
}

// NeedsReindex reports whether the snapshot was built by an older chunker or
// index, so its chunks or ranking would differ from a fresh build.
func (snap *Snapshot) NeedsReindex() bool {
	return snap.ChunkerVersion != ChunkerVersion || snap.Index.Version != IndexVersion
}

// Doc returns a document by ID.
func (snap *Snapshot) Doc(id string) (*DocRecord, bool) {
	for i := range snap.Docs {
		if snap.Docs[i].ID == id {
			return &snap.Docs[i], true
		}
	}
	return nil, false
}

func cleanStaging(dir string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".staging-") {
			os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

func unitBytes(units []Unit) int64 {
	var n int64
	for _, u := range units {
		for _, l := range u.Lines {
			n += int64(len(l)) + 1
		}
	}
	return n
}

func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func writeAtomic(path string, data []byte) error {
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
	if err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	_ = d.Sync() // not supported everywhere; the rename is still atomic
	return nil
}

// docTitle is a document's first line of text with Markdown heading marks
// removed, so a model told "p. 3" can still tell which product or edition
// the page belongs to. It is display text from the document, never trusted
// as an identity.
func docTitle(units []Unit) string {
	for _, u := range units {
		for i, raw := range u.Lines {
			first := strings.TrimSpace(raw)
			if first == "" {
				continue
			}
			heading := strings.HasPrefix(first, "#")
			title := strings.TrimSpace(strings.TrimLeft(first, "#"))
			// A PDF breaks a long title across lines ("... Manual," /
			// "revision 2026"). The next line continues it when it follows
			// directly and the title ends mid-phrase, or it is a short
			// fragment that is not a sentence. A Markdown heading is one
			// line.
			if !heading && i+1 < len(u.Lines) {
				next := strings.TrimSpace(u.Lines[i+1])
				words := len(strings.Fields(next))
				midPhrase := strings.HasSuffix(title, ",") || strings.HasSuffix(title, "—") || strings.HasSuffix(title, "-") || strings.HasSuffix(title, ":")
				fragment := words > 0 && words <= 3 && !strings.HasSuffix(next, ".") && !strings.HasPrefix(next, "#")
				if next != "" && (midPhrase || fragment) {
					title += " " + next
				}
			}
			return truncRunes(title, 120)
		}
	}
	return ""
}
