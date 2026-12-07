package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/verdictlayer/nexusrun/internal/docs"
	"github.com/verdictlayer/nexusrun/internal/engine"
	"github.com/verdictlayer/nexusrun/internal/eval"
	"github.com/verdictlayer/nexusrun/internal/hardware"
	"github.com/verdictlayer/nexusrun/internal/manifest"
	"github.com/verdictlayer/nexusrun/internal/store"
	"github.com/verdictlayer/nexusrun/internal/unit"
)

// docsChildCommand is the hidden subcommand this binary re-executes to read a
// PDF in a confined, bounded child process.
const docsChildCommand = "docs-extract-pdf"

// configureDocs routes PDF extraction through a child copy of this binary,
// so a hostile file can only crash, hang or exhaust that child.
func configureDocs() {
	self, err := os.Executable()
	if err != nil {
		return // extraction stays in process, still under recover()
	}
	docs.UseIsolation(docs.Isolation{Exe: self, Args: []string{docsChildCommand}})
}

func newDocsExtractChildCmd() *cobra.Command {
	return &cobra.Command{
		Use:    docsChildCommand,
		Short:  "internal: extract one PDF from stdin in a confined process",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return docs.ServeChild(os.Stdin, os.Stdout)
		},
	}
}

// docsStore opens the local document collections under NexusRun's own state
// directory, separate from models and units.
func docsStore() (*docs.Store, error) {
	s, err := store.Open()
	if err != nil {
		return nil, err
	}
	return docs.NewStore(filepath.Join(s.Root, "docs")), nil
}

func newDocsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "docs",
		Short: "Index documents on this computer and search them with citations",
		Long: `Docs keeps local collections of PDF, text and Markdown files and finds the
passages that answer a question, each cited to its page or lines.

Only the extracted text and its index are kept, under NexusRun's own state
directory; the original files are never copied or changed. Nothing is sent
anywhere. A PDF without a text layer (a scan) is reported, not indexed.`,
		Example: `  nexus docs create "Manuals"
  nexus docs add col_1234abcd5678ef90 guide.pdf sop.md
  nexus docs search col_1234abcd5678ef90 "What is the lockout code?"`,
	}
	cmd.AddCommand(newDocsCreateCmd(), newDocsListCmd(), newDocsAddCmd(), newDocsFilesCmd(),
		newDocsRemoveCmd(), newDocsSearchCmd(), newDocsAskCmd(), newDocsReindexCmd(), newDocsDeleteCmd())
	return cmd
}

func newDocsCreateCmd() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create an empty collection",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ds, err := docsStore()
			if err != nil {
				return err
			}
			m, err := ds.Create(args[0])
			if err != nil {
				return err
			}
			if jsonOut {
				return printJSON(m)
			}
			fmt.Printf("Created %s (%s)\n", m.Name, m.ID)
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON")
	return cmd
}

func newDocsListCmd() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List collections",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ds, err := docsStore()
			if err != nil {
				return err
			}
			list, err := ds.List()
			if err != nil {
				return err
			}
			if jsonOut {
				if list == nil {
					list = []docs.Meta{}
				}
				return printJSON(list)
			}
			if len(list) == 0 {
				fmt.Printf("No collections. Create one with `%s docs create <name>`.\n", binName)
				return nil
			}
			for _, m := range list {
				fmt.Printf("%-22s  %-24s  %3d documents  %5d passages\n", m.ID, m.Name, m.Documents, m.Chunks)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON")
	return cmd
}

// docsFileResult is one file's outcome in `docs add`.
type docsFileResult struct {
	File     string   `json:"file"`
	Status   string   `json:"status"` // added, duplicate, failed
	Document string   `json:"documentId,omitempty"`
	Pages    int      `json:"pages,omitempty"`
	Lines    int      `json:"lines,omitempty"`
	Code     string   `json:"code,omitempty"`
	Error    string   `json:"error,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

func newDocsAddCmd() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "add <collection> <file>...",
		Short: "Add PDF, text or Markdown files to a collection",
		Long: `Add reads each file, extracts its text with page or line locations, and makes
all files that read cleanly searchable together in one step. A file that
cannot be read is reported and does not block the others. A file already in
the collection (same bytes) is skipped.`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ds, err := docsStore()
			if err != nil {
				return err
			}
			if _, err := ds.Snapshot(args[0]); err != nil {
				return err
			}
			var results []docsFileResult
			var parsed []*docs.Document
			index := map[*docs.Document]int{}
			for _, path := range args[1:] {
				r := docsFileResult{File: docs.DisplayName(path)}
				if !jsonOut {
					logf("reading %s", r.File)
				}
				doc, err := readDocument(path)
				if err != nil {
					r.Status, r.Code, r.Error = "failed", docs.CodeOf(err), err.Error()
				} else {
					index[doc] = len(results)
					parsed = append(parsed, doc)
					r.Warnings = doc.Warnings
				}
				results = append(results, r)
			}
			var failed int
			for _, r := range results {
				if r.Status == "failed" {
					failed++
				}
			}
			if len(parsed) > 0 {
				res, err := ds.Import(args[0], parsed)
				if err != nil {
					return err
				}
				byName := map[string][]docs.DocRecord{}
				for _, rec := range res.Added {
					byName[rec.Name] = append(byName[rec.Name], rec)
				}
				dups := map[string]int{}
				for _, n := range res.Duplicates {
					dups[n]++
				}
				for _, doc := range parsed {
					r := &results[index[doc]]
					if recs := byName[doc.Name]; len(recs) > 0 {
						r.Status, r.Document, r.Pages, r.Lines = "added", recs[0].ID, recs[0].Pages, recs[0].Lines
						byName[doc.Name] = recs[1:]
					} else if dups[doc.Name] > 0 {
						r.Status = "duplicate"
						dups[doc.Name]--
					}
				}
			}
			if jsonOut {
				if err := printJSON(results); err != nil {
					return err
				}
			} else {
				for _, r := range results {
					switch r.Status {
					case "added":
						size := fmt.Sprintf("%d lines", r.Lines)
						if r.Pages > 0 {
							size = fmt.Sprintf("%d pages", r.Pages)
						}
						fmt.Printf("added      %s (%s) %s\n", r.File, size, r.Document)
					case "duplicate":
						fmt.Printf("skipped    %s: already in this collection\n", r.File)
					default:
						fmt.Printf("failed     %s: %s\n", r.File, r.Error)
					}
					for _, w := range r.Warnings {
						fmt.Printf("           note: %s\n", w)
					}
				}
			}
			if failed > 0 {
				return fmt.Errorf("%d of %d files could not be added", failed, len(results))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON")
	return cmd
}

// readDocument opens a regular file without following a final symlink,
// checks that what was opened is the file that was checked, and parses it
// from that handle.
func readDocument(path string) (*docs.Document, error) {
	name := docs.DisplayName(path)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	f, err := openNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("%s changed while it was being opened", name)
	}
	return docs.Parse(path, f, docs.DefaultLimits)
}

func newDocsFilesCmd() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "files <collection>",
		Short: "List the documents in a collection",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ds, err := docsStore()
			if err != nil {
				return err
			}
			snap, err := ds.Snapshot(args[0])
			if err != nil {
				return err
			}
			if jsonOut {
				out := snap.Docs
				if out == nil {
					out = []docs.DocRecord{}
				}
				return printJSON(map[string]any{"collection": snap.Meta, "documents": out})
			}
			fmt.Printf("%s (%s): %d documents\n", snap.Meta.Name, snap.Meta.ID, len(snap.Docs))
			for _, d := range snap.Docs {
				size := fmt.Sprintf("%d lines", d.Lines)
				if d.Format == docs.FormatPDF {
					size = fmt.Sprintf("%d pages", d.Pages)
				}
				fmt.Printf("  %-22s  %-32s  %s\n", d.ID, d.Name, size)
				for _, w := range d.Warnings {
					fmt.Printf("  %-22s  note: %s\n", "", w)
				}
			}
			if snap.NeedsReindex() {
				fmt.Printf("\nThis collection was indexed by an older NexusRun; run `%s docs reindex %s`.\n", binName, snap.Meta.ID)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON")
	return cmd
}

func newDocsRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <collection> <document-id>",
		Short: "Remove a document's text and index entries from a collection",
		Long:  "Remove deletes NexusRun's extracted text and index entries for the document. The original file is not touched.",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ds, err := docsStore()
			if err != nil {
				return err
			}
			if err := ds.Remove(args[0], args[1]); err != nil {
				return err
			}
			fmt.Printf("Removed %s\n", args[1])
			return nil
		},
	}
}

func newDocsReindexCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "reindex <collection>",
		Short: "Rebuild a collection's passages and index from its stored text",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ds, err := docsStore()
			if err != nil {
				return err
			}
			if err := ds.Reindex(args[0]); err != nil {
				return err
			}
			fmt.Printf("Reindexed %s\n", args[0])
			return nil
		},
	}
}

func newDocsDeleteCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "delete <collection>",
		Short: "Delete a collection's extracted text and index",
		Long:  "Delete removes everything NexusRun stored for the collection. Original files and any answers you exported are not touched.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ds, err := docsStore()
			if err != nil {
				return err
			}
			snap, err := ds.Snapshot(args[0])
			if err != nil {
				return err
			}
			if !yes {
				ok, err := confirm(cmd, fmt.Sprintf("Delete %s (%d documents)?", snap.Meta.Name, len(snap.Docs)))
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("not deleted")
				}
			}
			if err := ds.Delete(args[0]); err != nil {
				return err
			}
			fmt.Printf("Deleted %s\n", snap.Meta.Name)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	return cmd
}

func newDocsSearchCmd() *cobra.Command {
	var jsonOut bool
	var max int
	cmd := &cobra.Command{
		Use:   "search <collection> <question | ->",
		Short: "Find the passages that answer a question, with citations",
		Long: `Search ranks the collection's passages against the question and prints the
best ones with their source page or lines. It uses no model. Give - as the
question to read it from standard input, which keeps it out of the process
list and shell history.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			question := args[1]
			if question == "-" {
				b, err := docs.ReadBounded(os.Stdin, docs.MaxQuestionBytes, "question")
				if err != nil {
					return fmt.Errorf("questions are limited to %d bytes", docs.MaxQuestionBytes)
				}
				question = strings.TrimSpace(string(b))
			}
			if strings.TrimSpace(question) == "" {
				return fmt.Errorf("the question is empty")
			}
			ds, err := docsStore()
			if err != nil {
				return err
			}
			snap, err := ds.Snapshot(args[0])
			if err != nil {
				return err
			}
			opts := docs.DefaultSearchOptions
			if max > 0 {
				opts.Max = max
			}
			res, err := snap.Search(question, opts)
			if err != nil {
				return err
			}
			if jsonOut {
				return printJSON(res)
			}
			if len(res.Evidence) == 0 {
				fmt.Println("No passage in this collection matches the question.")
				return nil
			}
			for _, e := range res.Evidence {
				fmt.Printf("[%s] %s\n", e.ID, e.Cite)
				for _, l := range strings.Split(e.Text, "\n") {
					fmt.Printf("    %s\n", l)
				}
				fmt.Println()
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON")
	cmd.Flags().IntVar(&max, "max", 0, "most passages to show (default 8)")
	return cmd
}

// unitGenerator loads a chat unit that declares the documents capability and
// returns a Generator that runs its model, with the unit's context size and
// guidance. The model is resolved from the local store by its pinned digest;
// nothing is downloaded here that `nexus run` would not download.
func unitGenerator(ctx context.Context, ref string) (docs.Generator, *manifest.Manifest, error) {
	s, err := store.Open()
	if err != nil {
		return nil, nil, err
	}
	var m *manifest.Manifest
	if info, statErr := os.Stat(ref); statErr == nil && info.IsDir() {
		m, err = manifest.Load(ref)
	} else {
		m, _, err = unit.Resolve(ctx, s, ref)
	}
	if err != nil {
		return nil, nil, err
	}
	if m.Entrypoint.Type != "chat" || !slices.Contains(m.Capabilities, "documents") {
		return nil, nil, fmt.Errorf("%s is not a documents app: it must be a chat unit that declares the documents capability", m.Ref())
	}
	if len(m.Models) == 0 || m.Models[0].Auto() {
		return nil, nil, fmt.Errorf("%s must name one model", m.Ref())
	}
	mod := m.Models[0]
	resolved, err := s.Resolve(mod.Source, mod.SHA256, nil)
	if err != nil {
		return nil, nil, err
	}
	b, device, err := engine.Select(hardware.Detect(), m.Hardware.Prefer)
	if err != nil {
		return nil, nil, err
	}
	temp := 0.0
	if mod.Temperature != nil {
		temp = *mod.Temperature
	}
	gen := func(ctx context.Context, system, user string, maxTokens int, schema string) (string, error) {
		res, err := b.Generate(ctx, engine.Request{
			ModelPath: resolved.Path, ModelRef: mod.Source, System: system, Prompt: user,
			MaxTokens: maxTokens, Temperature: temp, Context: mod.Context, Device: device, Chat: true,
			JSONSchema: schema,
		})
		if err != nil {
			return "", err
		}
		return res.Text, nil
	}
	return gen, m, nil
}

func newDocsAskCmd() *cobra.Command {
	var jsonOut bool
	var unitRef string
	cmd := &cobra.Command{
		Use:   "ask <collection> <question | -> --app <unit>",
		Short: "Answer a question from a collection, citing the passages it used",
		Long: `Ask finds the passages that match the question and has the app's model answer
from them alone. Every quoted passage is checked word for word against the
retrieved text, and citations are built from NexusRun's own records, never
from what the model writes. If nothing matches, the answer says so without
running the model. If the model's reply cannot be verified after one retry,
the matching passages are shown instead of an answer.

Give - as the question to read it from standard input.`,
		Example: `  nexus docs ask col_1234abcd5678ef90 "What is the lockout code?" --app examples/hub/private-docs`,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if unitRef == "" {
				return fmt.Errorf("--app names the documents app whose model answers")
			}
			question := args[1]
			if question == "-" {
				b, err := docs.ReadBounded(os.Stdin, docs.MaxQuestionBytes, "question")
				if err != nil {
					return fmt.Errorf("questions are limited to %d bytes", docs.MaxQuestionBytes)
				}
				question = string(b)
			}
			ds, err := docsStore()
			if err != nil {
				return err
			}
			snap, err := ds.Snapshot(args[0])
			if err != nil {
				return err
			}
			gen, m, err := unitGenerator(cmd.Context(), unitRef)
			if err != nil {
				return err
			}
			ans, err := docs.Ask(cmd.Context(), snap, question, gen, docs.AskOptions{
				ContextTokens: m.Models[0].Context,
				Guidance:      m.Entrypoint.SystemPrompt,
			})
			if err != nil {
				return err
			}
			if jsonOut {
				return printJSON(ans)
			}
			printAnswer(ans)
			return nil
		},
	}
	cmd.Flags().StringVar(&unitRef, "app", "", "documents app (directory or unit reference) whose model answers")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON")
	return cmd
}

func printAnswer(ans *docs.Answer) {
	switch ans.Status {
	case docs.StatusInsufficient:
		fmt.Println("The documents do not answer this.")
	case docs.StatusConflicting:
		fmt.Println("The documents disagree:")
	case docs.StatusUnverified:
		fmt.Println("No verified answer. The model's reply could not be checked against the documents:")
		for _, p := range ans.Problems {
			fmt.Printf("  - %s\n", p)
		}
		fmt.Println("\nPassages that match the question:")
		for _, e := range ans.Evidence {
			fmt.Printf("\n[%s] %s\n", e.ID, e.Cite)
			for _, l := range strings.Split(e.Text, "\n") {
				fmt.Printf("    %s\n", l)
			}
		}
		return
	}
	for i, c := range ans.Claims {
		fmt.Printf("%d. %s\n", i+1, c.Text)
		for _, ct := range c.Citations {
			fmt.Printf("   %s: \"%s\"\n", ct.Cite, ct.Quote)
		}
	}
	for _, l := range ans.Limitations {
		fmt.Printf("Note: %s\n", l)
	}
	if ans.Omitted > 0 {
		fmt.Printf("Note: %d more matching passages did not fit the model's context.\n", ans.Omitted)
	}
}

// documentsEvalGenerate prepares evaluation of a documents app: the suite's
// documents are indexed into a throwaway collection, and each case's prompt
// is asked of it through the same retrieval, prompt and citation checks as
// `nexus docs ask`. The returned text is RenderAnswer's, which the suite's
// assertions check.
func documentsEvalGenerate(m *manifest.Manifest, suite *eval.Suite) (func(context.Context, engine.Backend, engine.Request) (*engine.Result, error), func(), error) {
	files := suite.DocumentFiles()
	if len(files) == 0 {
		return nil, nil, fmt.Errorf("%s answers from documents, so its eval suite must list documents: to index", m.Ref())
	}
	tmp, err := os.MkdirTemp("", "nexus-docs-eval-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { os.RemoveAll(tmp) }
	ds := docs.NewStore(tmp)
	col, err := ds.Create("evaluation")
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	var parsed []*docs.Document
	for _, f := range files {
		d, err := docs.ParseBytes(f.Path, f.Data, docs.DefaultLimits)
		if err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("documents: %w", err)
		}
		parsed = append(parsed, d)
	}
	if _, err := ds.Import(col.ID, parsed); err != nil {
		cleanup()
		return nil, nil, err
	}
	snap, err := ds.Snapshot(col.ID)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	generate := func(ctx context.Context, b engine.Backend, req engine.Request) (*engine.Result, error) {
		var last *engine.Result
		var tokens int
		gen := func(ctx context.Context, system, user string, maxTokens int, schema string) (string, error) {
			r := req
			r.System, r.Prompt, r.MaxTokens, r.Chat, r.Messages, r.Tools = system, user, maxTokens, true, nil, nil
			r.JSONSchema = schema
			res, err := b.Generate(ctx, r)
			if err != nil {
				return "", err
			}
			last = res
			tokens += res.TokensOut
			return res.Text, nil
		}
		ans, err := docs.Ask(ctx, snap, req.Prompt, gen, docs.AskOptions{
			ContextTokens: req.Context,
			Guidance:      m.Entrypoint.SystemPrompt,
		})
		if err != nil {
			return nil, err
		}
		out := &engine.Result{Text: docs.RenderAnswer(ans), Backend: b.Name(), Device: req.Device}
		if last != nil {
			out.Backend, out.Device, out.EvalTPS = last.Backend, last.Device, last.EvalTPS
		}
		out.TokensOut = tokens
		return out, nil
	}
	return generate, cleanup, nil
}
