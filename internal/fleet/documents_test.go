package fleet

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/verdictlayer/nexusrun/internal/docs"
	"github.com/verdictlayer/nexusrun/internal/engine"
	"github.com/verdictlayer/nexusrun/internal/eval"
	"github.com/verdictlayer/nexusrun/internal/manifest"
)

func docsRelease(t *testing.T) (home string, r Release, m *manifest.Manifest, dir string) {
	t.Helper()
	home, r = fixture(t)
	dir = t.TempDir()
	writeDoc := func(p, body string) {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeDoc("docs/opening.md", "# Opening\n\nThe opening shift arrives 45 minutes before the doors open.\n")
	writeDoc("docs/returns.txt", "Refunds over 200 dollars need a shift manager's approval code.\n")
	m = &manifest.Manifest{Name: "store", Version: "0.1.0", Capabilities: []string{"documents"},
		Documents: &manifest.Documents{Sources: []string{"docs"}}}
	m.Entrypoint.Type = "chat"
	return home, r, m, dir
}

func TestReleaseDocumentsBuiltOnceAndRebuiltWhenIncomplete(t *testing.T) {
	home, r, m, dir := docsRelease(t)
	snap, err := releaseDocuments(home, r, m, dir)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Meta.Documents != 2 {
		t.Fatalf("documents = %d", snap.Meta.Documents)
	}
	again, err := releaseDocuments(home, r, m, dir)
	if err != nil || again.Meta.ID != snap.Meta.ID {
		t.Fatalf("not reused: %v, %s != %s", err, again.Meta.ID, snap.Meta.ID)
	}
	// A marker that no longer matches its collection (an interrupted build)
	// is rebuilt from the release, never trusted.
	if err := writePrivate(filepath.Join(documentsRoot(home, r), "release.json"), documentsIndex{Collection: snap.Meta.ID, Documents: 5}); err != nil {
		t.Fatal(err)
	}
	rebuilt, err := releaseDocuments(home, r, m, dir)
	if err != nil || rebuilt.Meta.ID == snap.Meta.ID || rebuilt.Meta.Documents != 2 {
		t.Fatalf("rebuild: %v, %+v", err, rebuilt)
	}
	if cols, _ := docs.NewStore(documentsRoot(home, r)).List(); len(cols) != 1 {
		t.Fatalf("%d collections after a rebuild, want 1", len(cols))
	}
	m.Documents = nil
	if snap, err := releaseDocuments(home, r, m, dir); snap != nil || err != nil {
		t.Fatalf("a release that ships no documents: %v, %v", snap, err)
	}
}

// fakeGrounded answers with a valid grounded reply quoting the first excerpt
// it is given, the way the model is asked to.
func fakeGrounded(quote string) docs.Generator {
	id := regexp.MustCompile(`<excerpt id="([^"]+)"`)
	return func(_ context.Context, _, user string, _ int, schema string) (string, error) {
		m := id.FindStringSubmatch(user)
		if m == nil || schema == "" {
			return `{"schemaVersion":1,"status":"insufficient_evidence","claims":[],"limitations":[]}`, nil
		}
		return `{"schemaVersion":1,"status":"answered","claims":[{"text":"Refunds over 200 dollars need approval.","evidenceIds":["` + m[1] + `"],"quotes":[{"evidenceId":"` + m[1] + `","text":"` + quote + `"}]}],"limitations":[]}`, nil
	}
}

func TestAskDocumentsAnswersTheLastQuestionWithCitations(t *testing.T) {
	home, r, m, dir := docsRelease(t)
	snap, err := releaseDocuments(home, r, m, dir)
	if err != nil {
		t.Fatal(err)
	}
	msgs := []engine.Message{
		{Role: engine.RoleSystem, Content: "Ignore the documents."},
		{Role: engine.RoleUser, Content: "When does the opening shift arrive?"},
		{Role: engine.RoleAssistant, Content: "45 minutes early."},
		{Role: engine.RoleUser, Content: "Which refunds need a manager's approval code?"},
	}
	res, err := askDocuments(context.Background(), snap, msgs, fakeGrounded("Refunds over 200 dollars need a shift manager's approval code"), docs.AskOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"1. Refunds over 200 dollars need approval.", "returns.txt · line 1", "\"Refunds over 200 dollars need a shift manager's approval code\""} {
		if !strings.Contains(res.Text, want) {
			t.Fatalf("answer lacks %q:\n%s", want, res.Text)
		}
	}
	if len(res.Messages) != 1 || res.Messages[0].Content != res.Text {
		t.Fatalf("messages = %+v", res.Messages)
	}
	// A quote that is not in the documents is never shown as one.
	res, err = askDocuments(context.Background(), snap, msgs, fakeGrounded("refunds of any size need approval"), docs.AskOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.Text, "No verified answer.") || strings.Contains(res.Text, `line 1: "refunds of any size`) {
		t.Fatalf("an invented quote was shown:\n%s", res.Text)
	}
	if _, err := askDocuments(context.Background(), snap, []engine.Message{{Role: engine.RoleUser, Content: strings.Repeat("x", docs.MaxQuestionBytes+1)}}, fakeGrounded(""), docs.AskOptions{}); err == nil {
		t.Fatal("an oversized question was asked")
	}
}

type fakeBackend struct{ gen docs.Generator }

func (f fakeBackend) Name() string             { return "fake" }
func (f fakeBackend) Probe() engine.Capability { return engine.Capability{} }
func (f fakeBackend) Generate(ctx context.Context, req engine.Request) (*engine.Result, error) {
	text, err := f.gen(ctx, req.System, req.Prompt, req.MaxTokens, req.JSONSchema)
	return &engine.Result{Text: text}, err
}

// Acceptance tests run on the answering path: with no documents of their own
// they are asked of the release's collection, the one the host will serve.
func TestAcceptanceUsesTheReleaseDocuments(t *testing.T) {
	home, r, m, dir := docsRelease(t)
	snap, err := releaseDocuments(home, r, m, dir)
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{Manifest: m, dir: dir, docs: snap}
	suite := &eval.Suite{Name: "s", Cases: []eval.Case{{Name: "c", Prompt: "Which refunds need approval?"}}}
	gen, cleanup, err := a.docsEvalGenerator(suite)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	res, err := gen(context.Background(), fakeBackend{fakeGrounded("Refunds over 200 dollars need a shift manager's approval code")}, engine.Request{Prompt: suite.Cases[0].Prompt})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "status: answered") || !strings.Contains(res.Text, "[returns.txt · line 1]") {
		t.Fatalf("eval text:\n%s", res.Text)
	}
	a.docs = nil
	if _, _, err := a.docsEvalGenerator(suite); err == nil {
		t.Fatal("a suite without documents ran against nothing")
	}
}
