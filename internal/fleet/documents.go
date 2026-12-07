package fleet

// A release that answers from documents ships them in its own source; the
// host indexes their text once per release and answers every question from
// that collection, through the same retrieval and citation checks as
// `nexus docs ask`. Its acceptance tests run on the same path.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/verdictlayer/nexusrun/internal/agent"
	"github.com/verdictlayer/nexusrun/internal/docs"
	"github.com/verdictlayer/nexusrun/internal/engine"
	"github.com/verdictlayer/nexusrun/internal/eval"
	"github.com/verdictlayer/nexusrun/internal/manifest"
)

// answersFromDocuments reports whether a release answers from documents.
func answersFromDocuments(m *manifest.Manifest) bool {
	return slices.Contains(m.Capabilities, "documents")
}

// documentsIndex records the collection built for a release, so later runs
// reuse it rather than reading every document again.
type documentsIndex struct {
	Collection string `json:"collection"`
	Documents  int    `json:"documents"`
}

func documentsRoot(home string, r Release) string {
	return filepath.Join(ReleaseHome(home, r), "documents")
}

// releaseDocuments opens the collection of a release's own documents,
// building it from the unpacked release in dir the first time. A collection
// that is missing or incomplete (an interrupted build) is rebuilt from
// scratch. A release whose suite brings its own documents and that ships
// none has no collection, and answers nothing until it ships some.
func releaseDocuments(home string, r Release, m *manifest.Manifest, dir string) (*docs.Snapshot, error) {
	if m.Documents == nil {
		return nil, nil
	}
	root := documentsRoot(home, r)
	marker := filepath.Join(root, "release.json")
	var idx documentsIndex
	if err := readPrivate(marker, &idx); err == nil {
		if snap, err := docs.NewStore(root).Snapshot(idx.Collection); err == nil && snap.Meta.Documents == idx.Documents {
			return snap, nil
		}
	}
	if err := os.RemoveAll(root); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	files, err := docs.ReadSources(dir, m.Documents.Sources)
	if err != nil {
		return nil, err
	}
	snap, err := docs.BuildCollection(docs.NewStore(root), m.Ref(), files)
	if err != nil {
		return nil, err
	}
	if snap.Meta.Documents != len(files) {
		// Two shipped files with the same bytes are indexed once.
		return nil, errors.New("documents: the release ships the same document twice")
	}
	if err := writePrivate(marker, documentsIndex{Collection: snap.Meta.ID, Documents: snap.Meta.Documents}); err != nil {
		return nil, err
	}
	return snap, nil
}

// docsGenerator runs one grounded-answer turn on the release's model,
// adding the tokens it generates to *tokens.
func (a *Agent) docsGenerator(tokens *int) docs.Generator {
	return func(ctx context.Context, system, user string, maxTokens int, schema string) (string, error) {
		res, err := a.backend.Generate(ctx, engine.Request{
			ModelPath: a.model, ModelRef: a.source, System: system, Prompt: user,
			MaxTokens: maxTokens, Temperature: a.docsTemperature(), Context: a.context,
			Device: "cpu", Chat: true, JSONSchema: schema,
		})
		if err != nil {
			return "", err
		}
		*tokens += res.TokensOut
		return res.Text, nil
	}
}

// docsTemperature is the release model's temperature, 0 unless it sets one:
// a grounded answer should not vary between hosts.
func (a *Agent) docsTemperature() float64 {
	if t := a.Manifest.Models[0].Temperature; t != nil {
		return *t
	}
	return 0
}

// ask answers the conversation's last user message from the release's
// documents.
func (a *Agent) ask(ctx context.Context, msgs []engine.Message, stream func(string)) (*agent.Result, error) {
	if a.docs == nil {
		return nil, failure("artifact", errors.New("this release ships no documents to answer from (documents.sources in nexus.yaml)"))
	}
	var tokens int
	res, err := askDocuments(ctx, a.docs, msgs, a.docsGenerator(&tokens), docs.AskOptions{
		ContextTokens: a.context,
		Guidance:      a.Manifest.Entrypoint.SystemPrompt,
	})
	if err != nil {
		return nil, err
	}
	res.Backend, res.Device, res.TokensOut = a.backend.Name(), "cpu", tokens
	if stream != nil {
		stream(res.Text)
	}
	return res, nil
}

// askDocuments answers the last user message in msgs from snap. Earlier turns
// and a caller's system messages are not used: each answer stands on the
// documents alone, under the release's own guidance.
func askDocuments(ctx context.Context, snap *docs.Snapshot, msgs []engine.Message, gen docs.Generator, o docs.AskOptions) (*agent.Result, error) {
	question := ""
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == engine.RoleUser {
			question = msgs[i].Content
			break
		}
	}
	if len(question) > docs.MaxQuestionBytes {
		return nil, fmt.Errorf("a question is limited to %d bytes", docs.MaxQuestionBytes)
	}
	ans, err := docs.Ask(ctx, snap, question, gen, o)
	if err != nil {
		return nil, err
	}
	text := docs.FormatAnswer(ans)
	return &agent.Result{
		Text:     text,
		Messages: []engine.Message{{Role: engine.RoleAssistant, Content: text}},
		Turns:    ans.ModelCalls,
	}, nil
}

// docsEvalGenerator scores the acceptance suite on the answering path: over
// the suite's own documents when it lists any, otherwise over the release's
// collection, the one the host will answer from.
func (a *Agent) docsEvalGenerator(suite *eval.Suite) (func(context.Context, engine.Backend, engine.Request) (*engine.Result, error), func(), error) {
	if len(suite.DocumentFiles()) > 0 {
		return docs.EvalGenerator(suite, a.Manifest, a.dir)
	}
	if a.docs == nil {
		return nil, nil, errors.New("the acceptance suite lists no documents and the release ships none")
	}
	return docs.SnapshotGenerator(a.docs, a.Manifest.Entrypoint.SystemPrompt), func() {}, nil
}
