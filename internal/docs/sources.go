package docs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// SourceFile is one document a unit ships, read from its source directory.
type SourceFile struct {
	Path string // relative to the unit directory, with forward slashes
	Data []byte
}

// sourceExts are the formats a collection reads.
var sourceExts = map[string]bool{".pdf": true, ".md": true, ".markdown": true, ".txt": true}

// ReadSources reads the documents a unit ships: each source is a file, or a
// folder whose PDF, Markdown and text files are all taken, recursively. Every
// path stays inside dir (links and special files are refused), dotfiles are
// skipped, and any other file under a listed folder is an error, so a release
// never ships a document that silently goes unread. Names must be unique,
// since a citation names the file and not its folder.
func ReadSources(dir string, sources []string) ([]SourceFile, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var paths []string
	seen := map[string]bool{}
	add := func(p string) error {
		if seen[p] {
			return nil
		}
		if !sourceExts[strings.ToLower(path.Ext(p))] {
			return fmt.Errorf("documents: %s is not a PDF, Markdown or text file", p)
		}
		seen[p] = true
		paths = append(paths, p)
		return nil
	}
	for _, src := range sources {
		rel := path.Clean(filepath.ToSlash(src))
		info, err := root.Lstat(filepath.FromSlash(rel))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("documents: %s does not exist in the unit", src)
			}
			return nil, fmt.Errorf("documents: %s: %w", src, err)
		}
		switch {
		case info.Mode().IsRegular():
			if err := add(rel); err != nil {
				return nil, err
			}
		case info.IsDir():
			sub, err := root.OpenRoot(filepath.FromSlash(rel))
			if err != nil {
				return nil, err
			}
			err = fs.WalkDir(sub.FS(), ".", func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if p != "." && strings.HasPrefix(d.Name(), ".") {
					if d.IsDir() {
						return fs.SkipDir
					}
					return nil
				}
				full := path.Join(rel, p)
				switch {
				case d.IsDir():
					return nil
				case !d.Type().IsRegular():
					return fmt.Errorf("documents: %s is a link or special file", full)
				}
				return add(full)
			})
			sub.Close()
			if err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("documents: %s is a link or special file", src)
		}
	}
	if len(paths) == 0 {
		return nil, errors.New("documents: the listed sources hold no PDF, Markdown or text files")
	}
	if len(paths) > DefaultCollectionLimits.Documents {
		return nil, fmt.Errorf("documents: %d files listed; a collection holds at most %d", len(paths), DefaultCollectionLimits.Documents)
	}
	sort.Strings(paths)
	names := map[string]string{}
	for _, p := range paths {
		n := DisplayName(p)
		if other, dup := names[strings.ToLower(n)]; dup {
			return nil, fmt.Errorf("documents: %s and %s have the same name; citations name the file, so rename one", other, p)
		}
		names[strings.ToLower(n)] = p
	}
	files := make([]SourceFile, 0, len(paths))
	for _, p := range paths {
		f, err := root.Open(filepath.FromSlash(p))
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(f, DefaultLimits.PDFBytes+1))
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("documents: %s: %w", p, err)
		}
		if int64(len(data)) > DefaultLimits.PDFBytes {
			return nil, fmt.Errorf("documents: %s is larger than %s", p, humanBytes(DefaultLimits.PDFBytes))
		}
		files = append(files, SourceFile{Path: p, Data: data})
	}
	return files, nil
}

// BuildCollection indexes files into a new collection named name in s and
// returns its snapshot. Parsing is all-or-nothing: a file that cannot be read
// fails the build, naming it.
func BuildCollection(s *Store, name string, files []SourceFile) (*Snapshot, error) {
	parsed := make([]*Document, 0, len(files))
	for _, f := range files {
		d, err := ParseBytes(f.Path, f.Data, DefaultLimits)
		if err != nil {
			return nil, fmt.Errorf("documents: %s: %w", f.Path, err)
		}
		parsed = append(parsed, d)
	}
	col, err := s.Create(name)
	if err != nil {
		return nil, err
	}
	if _, err := s.Import(col.ID, parsed); err != nil {
		_ = s.Delete(col.ID)
		return nil, err
	}
	return s.Snapshot(col.ID)
}
