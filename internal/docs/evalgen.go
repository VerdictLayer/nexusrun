package docs

import (
	"context"
	"fmt"
	"os"

	"github.com/verdictlayer/nexusrun/internal/engine"
	"github.com/verdictlayer/nexusrun/internal/eval"
	"github.com/verdictlayer/nexusrun/internal/manifest"
)

// EvalGenerator scores a documents app's eval suite on its real path: the
// suite's documents, or when it lists none the unit's own shipped documents
// (manifest documents.sources, read from dir), are indexed into a throwaway
// collection, and each case's prompt is asked of it through the same
// retrieval, prompt and citation checks as `nexus docs ask`. `nexus eval`,
// `nexus install`, `nexus hub install` and Studio's install all use it, so an
// app is accepted on the path its users run. cleanup removes the collection.
func EvalGenerator(suite *eval.Suite, m *manifest.Manifest, dir string) (func(context.Context, engine.Backend, engine.Request) (*engine.Result, error), func(), error) {
	var files []SourceFile
	for _, f := range suite.DocumentFiles() {
		files = append(files, SourceFile{Path: f.Path, Data: f.Data})
	}
	if len(files) == 0 && m.Documents != nil {
		var err error
		if files, err = ReadSources(dir, m.Documents.Sources); err != nil {
			return nil, nil, err
		}
	}
	if len(files) == 0 {
		return nil, nil, fmt.Errorf("%s answers from documents, so its eval suite must list documents: to index, or the unit must ship some (documents.sources)", m.Ref())
	}
	tmp, err := os.MkdirTemp("", "nexus-docs-eval-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { os.RemoveAll(tmp) }
	snap, err := BuildCollection(NewStore(tmp), "evaluation", files)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return SnapshotGenerator(snap, m.Entrypoint.SystemPrompt), cleanup, nil
}

// SnapshotGenerator answers each eval case's prompt as a question of snap,
// on the backend and model the eval runs, and returns RenderAnswer's text,
// which suite assertions check. guidance is the unit's system prompt.
func SnapshotGenerator(snap *Snapshot, guidance string) func(context.Context, engine.Backend, engine.Request) (*engine.Result, error) {
	return func(ctx context.Context, b engine.Backend, req engine.Request) (*engine.Result, error) {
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
		ans, err := Ask(ctx, snap, req.Prompt, gen, AskOptions{
			ContextTokens: req.Context,
			Guidance:      guidance,
		})
		if err != nil {
			return nil, err
		}
		out := &engine.Result{Text: RenderAnswer(ans), Backend: b.Name(), Device: req.Device}
		if last != nil {
			out.Backend, out.Device, out.EvalTPS = last.Backend, last.Device, last.EvalTPS
		}
		out.TokensOut = tokens
		return out, nil
	}
}
