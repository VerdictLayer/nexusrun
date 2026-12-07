package docs

import (
	"context"
	"fmt"
	"os"

	"github.com/verdictlayer/nexusrun/internal/engine"
	"github.com/verdictlayer/nexusrun/internal/eval"
)

// EvalGenerator scores a documents app's eval suite on its real path: the
// suite's documents are indexed into a throwaway collection, and each case's
// prompt is asked of it through the same retrieval, prompt and citation
// checks as `nexus docs ask`. The returned text is RenderAnswer's, which the
// suite's assertions check. `nexus eval`, `nexus hub install` and Studio's
// install all use it, so an app is accepted on the path its users run.
// cleanup removes the collection.
func EvalGenerator(suite *eval.Suite, unitRef, guidance string) (func(context.Context, engine.Backend, engine.Request) (*engine.Result, error), func(), error) {
	files := suite.DocumentFiles()
	if len(files) == 0 {
		return nil, nil, fmt.Errorf("%s answers from documents, so its eval suite must list documents: to index", unitRef)
	}
	tmp, err := os.MkdirTemp("", "nexus-docs-eval-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { os.RemoveAll(tmp) }
	ds := NewStore(tmp)
	col, err := ds.Create("evaluation")
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	var parsed []*Document
	for _, f := range files {
		d, err := ParseBytes(f.Path, f.Data, DefaultLimits)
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
	return generate, cleanup, nil
}
