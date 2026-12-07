// Package appui reads an application's UI descriptor: a small, versioned
// description of the form Studio shows for an app, so a Hub app gets a real
// interface without shipping any interface code.
//
// The descriptor is data, never code. It names inputs from a fixed set of
// types, says which one is the attached input and which make up the prompt,
// and names how the answer is shown. It cannot carry markup, scripts, styles,
// URLs, commands, file paths outside the app, or permissions. It lives in the
// app's source as app-ui.yaml, so the source digest in the signed catalog
// covers it.
//
// Inputs reach the model the same way `nexus run` sends them: one input is
// attached exactly like `--input` (numbered, size-limited, redacted), and the
// prompt is built from the other inputs by a fixed rule (see Bind). The page
// never assembles a prompt.
package appui

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// FileName is the descriptor's name in an app source.
const FileName = "app-ui.yaml"

// SchemaVersion is the descriptor format this version reads.
const SchemaVersion = 1

// Kind is the descriptor's kind.
const Kind = "application-ui"

const (
	maxDescriptorBytes = 64 << 10
	// MaxInputBytes bounds an attached input. The run itself sends at most
	// the input's maxBytes, keeping the end.
	MaxInputBytes   = 256 << 10
	maxPromptBytes  = 16 << 10
	maxInputs       = 12
	maxOptions      = 50
	maxSamples      = 5
	defaultMaxBytes = 8 << 10
	maxTokensLimit  = 4096
)

// Input types.
const (
	TypeText     = "text"
	TypeTextarea = "textarea"
	TypeSelect   = "select"
	TypeCheckbox = "checkbox"
	TypeNumber   = "number"
	TypeFile     = "file"
	// TypeCollection picks one of the person's document collections, for
	// an app that declares the documents capability.
	TypeCollection = "collection"
)

// Bindings: where an input's value goes.
const (
	// BindInput attaches the value like `nexus run --input`.
	BindInput = "input"
	// BindPrompt makes the value part of the prompt.
	BindPrompt = "prompt"
	// BindCollection names the collection a documents app answers from.
	BindCollection = "collection"
)

// Output types.
const (
	OutText     = "text"
	OutMarkdown = "markdown"
	// OutAnswer is a cited answer from documents: claims, each with the
	// passages it quotes, shown with their sources.
	OutAnswer = "answer"
)

// Descriptor is a parsed, validated app-ui.yaml.
type Descriptor struct {
	SchemaVersion int         `yaml:"schemaVersion" json:"schemaVersion"`
	Kind          string      `yaml:"kind" json:"kind"`
	Layout        string      `yaml:"layout" json:"layout"`
	Title         string      `yaml:"title" json:"title"`
	Description   string      `yaml:"description,omitempty" json:"description,omitempty"`
	Notice        string      `yaml:"notice,omitempty" json:"notice,omitempty"`
	Inputs        []Input     `yaml:"inputs" json:"inputs"`
	Validation    *Validation `yaml:"validation,omitempty" json:"validation,omitempty"`
	Submit        Submit      `yaml:"submit" json:"submit"`
	Outputs       []Output    `yaml:"outputs" json:"outputs"`
	Samples       []Sample    `yaml:"samples,omitempty" json:"samples,omitempty"`
	MaxTokens     int         `yaml:"maxTokens,omitempty" json:"maxTokens,omitempty"`
}

// Input is one form field.
type Input struct {
	ID          string   `yaml:"id" json:"id"`
	Type        string   `yaml:"type" json:"type"`
	Label       string   `yaml:"label" json:"label"`
	Placeholder string   `yaml:"placeholder,omitempty" json:"placeholder,omitempty"`
	Help        string   `yaml:"help,omitempty" json:"help,omitempty"`
	Bind        string   `yaml:"bind" json:"bind"`
	Required    bool     `yaml:"required,omitempty" json:"required,omitempty"`
	MaxBytes    int      `yaml:"maxBytes,omitempty" json:"maxBytes,omitempty"`
	Accept      []string `yaml:"accept,omitempty" json:"accept,omitempty"`
	Options     []Option `yaml:"options,omitempty" json:"options,omitempty"`
	Min         *float64 `yaml:"min,omitempty" json:"min,omitempty"`
	Max         *float64 `yaml:"max,omitempty" json:"max,omitempty"`
	Default     string   `yaml:"default,omitempty" json:"default,omitempty"`
	// SampleDocuments, on a collection input, is a folder inside the app
	// of documents to try the app with before using one's own.
	SampleDocuments string `yaml:"sampleDocuments,omitempty" json:"sampleDocuments,omitempty"`
}

// Option is one choice of a select.
type Option struct {
	Value string `yaml:"value" json:"value"`
	Label string `yaml:"label" json:"label"`
}

// Validation holds cross-field rules.
type Validation struct {
	// OneOfRequired names inputs of which exactly one must be filled in.
	OneOfRequired []string `yaml:"oneOfRequired,omitempty" json:"oneOfRequired,omitempty"`
}

// Submit is the run button.
type Submit struct {
	Label  string `yaml:"label" json:"label"`
	Action string `yaml:"action" json:"action"`
}

// Output is how the answer is shown.
type Output struct {
	ID    string `yaml:"id" json:"id"`
	Type  string `yaml:"type" json:"type"`
	Label string `yaml:"label" json:"label"`
}

// Sample is example input shipped with the app, so it can be tried without
// real data.
type Sample struct {
	Label string `yaml:"label" json:"label"`
	Input string `yaml:"input" json:"input"` // the input it fills
	File  string `yaml:"file" json:"-"`      // relative path inside the app source
}

var (
	idRE        = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	extensionRE = regexp.MustCompile(`^\.[a-z0-9]{1,10}$`)
)

// Load reads and validates dir/app-ui.yaml. It returns (nil, nil) when the
// app has none.
func Load(dir string) (*Descriptor, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(FileName)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxDescriptorBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDescriptorBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", FileName, maxDescriptorBytes)
	}
	d, err := Parse(data)
	if err != nil {
		return nil, err
	}
	for _, s := range d.Samples {
		if _, err := d.ReadSample(dir, s.Label); err != nil {
			return nil, err
		}
	}
	return d, nil
}

// Parse decodes and validates descriptor bytes.
func Parse(data []byte) (*Descriptor, error) {
	var probe struct {
		SchemaVersion int `yaml:"schemaVersion"`
	}
	if err := yaml.Unmarshal(data, &probe); err != nil {
		return nil, fmt.Errorf("%s: %w", FileName, err)
	}
	if probe.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("%s has schemaVersion %d; this version of NexusRun reads %d, so update NexusRun to use this app", FileName, probe.SchemaVersion, SchemaVersion)
	}
	var d Descriptor
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&d); err != nil {
		return nil, fmt.Errorf("%s: %w", FileName, err)
	}
	if err := d.Validate(); err != nil {
		return nil, err
	}
	d.applyDefaults()
	return &d, nil
}

func (d *Descriptor) applyDefaults() {
	for i := range d.Inputs {
		in := &d.Inputs[i]
		if (in.Type == TypeTextarea || in.Type == TypeFile || in.Type == TypeText) && in.MaxBytes == 0 {
			in.MaxBytes = defaultMaxBytes
		}
	}
}

func plain(s string, max int) bool {
	if s != strings.TrimSpace(s) || len(s) > max || !utf8.ValidString(s) {
		return false
	}
	return !strings.ContainsAny(s, "<>\x00")
}

// Validate checks everything a descriptor may and may not say.
func (d *Descriptor) Validate() error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	if d.Kind != Kind {
		add("kind must be %q", Kind)
	}
	if d.Layout != "form" {
		add("layout %q is not supported; this version shows form layouts", d.Layout)
	}
	if d.Title == "" || !plain(d.Title, 60) {
		add("title must be plain text of 1-60 characters")
	}
	if !plain(d.Description, 500) {
		add("description must be plain text of at most 500 characters")
	}
	if !plain(d.Notice, 500) {
		add("notice must be plain text of at most 500 characters")
	}
	if len(d.Inputs) == 0 || len(d.Inputs) > maxInputs {
		add("1-%d inputs are required", maxInputs)
	}
	ids := map[string]*Input{}
	var attached, collections []string
	for i := range d.Inputs {
		in := &d.Inputs[i]
		label := fmt.Sprintf("inputs[%d]", i)
		if !idRE.MatchString(in.ID) {
			add("%s: id %q must be lowercase letters, digits and underscores", label, in.ID)
		} else if ids[in.ID] != nil {
			add("%s: duplicate id %q", label, in.ID)
		}
		ids[in.ID] = in
		if in.Label == "" || !plain(in.Label, 80) {
			add("%s: label must be plain text of 1-80 characters", label)
		}
		if !plain(in.Placeholder, 200) || !plain(in.Help, 300) {
			add("%s: placeholder and help must be plain text", label)
		}
		switch in.Bind {
		case BindInput:
			attached = append(attached, in.ID)
			if in.Type != TypeTextarea && in.Type != TypeFile {
				add("%s: only a textarea or a file can be the attached input", label)
			}
		case BindPrompt:
			if in.Type == TypeFile {
				add("%s: a file is always the attached input (bind: input)", label)
			}
			if in.Type == TypeCollection {
				add("%s: a collection is bound to the collection (bind: collection)", label)
			}
		case BindCollection:
			collections = append(collections, in.ID)
			if in.Type != TypeCollection {
				add("%s: only a collection input can be bound to the collection", label)
			}
		default:
			add("%s: bind must be %q, %q or %q", label, BindInput, BindPrompt, BindCollection)
		}
		if in.SampleDocuments != "" && (in.Type != TypeCollection || !cleanRel(in.SampleDocuments)) {
			add("%s: sampleDocuments is a clean folder path inside the app, on a collection input", label)
		}
		switch in.Type {
		case TypeText, TypeTextarea, TypeFile:
			limit := maxPromptBytes
			if in.Bind == BindInput {
				limit = MaxInputBytes
			}
			if in.MaxBytes < 0 || in.MaxBytes > limit {
				add("%s: maxBytes must be at most %d", label, limit)
			}
		default:
			if in.MaxBytes != 0 {
				add("%s: maxBytes applies to text, textarea and file inputs", label)
			}
		}
		if in.Type == TypeFile {
			if len(in.Accept) == 0 {
				add("%s: a file input lists the extensions it accepts", label)
			}
			for _, e := range in.Accept {
				if !extensionRE.MatchString(e) {
					add("%s: accept entry %q must be an extension such as .log", label, e)
				}
			}
		} else if len(in.Accept) > 0 {
			add("%s: accept applies to file inputs", label)
		}
		if in.Type == TypeSelect {
			if len(in.Options) == 0 || len(in.Options) > maxOptions {
				add("%s: a select needs 1-%d options", label, maxOptions)
			}
			seen := map[string]bool{}
			for _, o := range in.Options {
				if o.Value == "" || !plain(o.Value, 80) || o.Label == "" || !plain(o.Label, 80) || seen[o.Value] {
					add("%s: options need distinct plain values and labels", label)
					break
				}
				seen[o.Value] = true
			}
			if in.Default != "" && !seen[in.Default] {
				add("%s: default must be one of the options", label)
			}
		} else if len(in.Options) > 0 {
			add("%s: options apply to select inputs", label)
		}
		if in.Type == TypeNumber {
			if in.Min == nil || in.Max == nil || *in.Min > *in.Max {
				add("%s: a number input needs min <= max", label)
			}
		} else if in.Min != nil || in.Max != nil {
			add("%s: min and max apply to number inputs", label)
		}
		switch in.Type {
		case TypeText, TypeTextarea, TypeSelect, TypeCheckbox, TypeNumber, TypeFile, TypeCollection:
		default:
			add("%s: type %q is not one of text, textarea, select, checkbox, number, file, collection", label, in.Type)
		}
		if in.Type == TypeCheckbox && in.Default != "" && in.Default != "true" && in.Default != "false" {
			add("%s: a checkbox default is true or false", label)
		}
		if !plain(in.Default, 200) {
			add("%s: default must be plain text", label)
		}
	}
	// A documents app answers one question from one collection: it takes
	// no attachment, and its answer is shown with its citations.
	answers := len(d.Outputs) == 1 && d.Outputs[0].Type == OutAnswer
	switch {
	case len(collections) > 1:
		add("only one input can be a collection")
	case len(collections) == 1 && len(attached) > 0:
		add("an app that answers from a collection takes no attached input")
	case len(collections) == 1 && !answers:
		add("an app that answers from a collection shows an answer output (type: answer)")
	case len(collections) == 0 && answers:
		add("an answer output needs a collection input")
	}
	if len(attached) > 1 {
		if d.Validation == nil || !sameSet(d.Validation.OneOfRequired, attached) {
			add("several inputs are bound to the attached input (%s); validation.oneOfRequired must list exactly those", strings.Join(attached, ", "))
		}
	}
	if d.Validation != nil {
		for _, id := range d.Validation.OneOfRequired {
			if ids[id] == nil {
				add("validation.oneOfRequired names %q, which is not an input", id)
			} else if ids[id].Required {
				add("validation.oneOfRequired lists %q, which is also required on its own", id)
			}
		}
		if len(d.Validation.OneOfRequired) == 1 {
			add("validation.oneOfRequired needs at least two inputs; mark a single input required instead")
		}
	}
	if d.Submit.Action != "run" {
		add("submit.action must be run")
	}
	if d.Submit.Label == "" || !plain(d.Submit.Label, 40) {
		add("submit.label must be plain text of 1-40 characters")
	}
	if len(d.Outputs) != 1 {
		add("exactly one output is required")
	}
	for _, o := range d.Outputs {
		if !idRE.MatchString(o.ID) || o.Label == "" || !plain(o.Label, 80) {
			add("outputs need an id and a plain label")
		}
		if o.Type != OutText && o.Type != OutMarkdown && o.Type != OutAnswer {
			add("output type %q is not one of text, markdown, answer", o.Type)
		}
	}
	if len(d.Samples) > maxSamples {
		add("at most %d samples", maxSamples)
	}
	for i, s := range d.Samples {
		in := ids[s.Input]
		if s.Label == "" || !plain(s.Label, 60) {
			add("samples[%d]: label must be plain text of 1-60 characters", i)
		}
		if in == nil || (in.Type != TypeTextarea && in.Type != TypeFile) {
			add("samples[%d]: input must name a textarea or file input", i)
		}
		if !cleanRel(s.File) {
			add("samples[%d]: file must be a clean path inside the app", i)
		}
	}
	if d.MaxTokens < 0 || d.MaxTokens > maxTokensLimit {
		add("maxTokens must be between 1 and %d", maxTokensLimit)
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid %s:\n  - %s", FileName, strings.Join(errs, "\n  - "))
	}
	return nil
}

// cleanRel reports whether p is a clean relative path inside the app.
func cleanRel(p string) bool {
	clean := path.Clean(p)
	return p != "" && clean == p && !path.IsAbs(p) && clean != "." && clean != ".." && !strings.HasPrefix(clean, "../") && !strings.Contains(p, "\\")
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// ReadSample returns a sample's text, read from inside the app source.
func (d *Descriptor) ReadSample(dir, label string) (string, error) {
	for _, s := range d.Samples {
		if s.Label != label {
			continue
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return "", err
		}
		defer root.Close()
		info, err := root.Lstat(filepath.FromSlash(s.File))
		if err != nil {
			return "", fmt.Errorf("sample %q: %w", label, err)
		}
		limit := int64(MaxInputBytes)
		for _, in := range d.Inputs {
			if in.ID == s.Input && in.MaxBytes > 0 && in.Bind == BindPrompt {
				limit = int64(in.MaxBytes)
			}
		}
		if !info.Mode().IsRegular() || info.Size() > limit {
			return "", fmt.Errorf("sample %q must be a regular file of at most %d bytes", label, limit)
		}
		b, err := root.ReadFile(filepath.FromSlash(s.File))
		if err != nil {
			return "", err
		}
		if !utf8.Valid(b) {
			return "", fmt.Errorf("sample %q is not UTF-8 text", label)
		}
		return string(b), nil
	}
	return "", fmt.Errorf("no sample %q", label)
}

// Sample documents are what a person can try a documents app with: plain
// files directly inside the folder, of the kinds documents apps read.
const (
	maxSampleDocuments     = 20
	maxSampleDocumentBytes = 16 << 20
)

var sampleDocumentExt = map[string]bool{".pdf": true, ".md": true, ".markdown": true, ".txt": true}

// SampleDocumentFiles returns the app-relative paths of the collection
// input's sample documents. Links, folders and other kinds of file are
// skipped, never followed.
func (d *Descriptor) SampleDocumentFiles(dir string) ([]string, error) {
	c := d.CollectionInput()
	if c == nil || c.SampleDocuments == "" {
		return nil, errors.New("this app has no sample documents")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(filepath.FromSlash(c.SampleDocuments))
	if err != nil {
		return nil, fmt.Errorf("sample documents: %w", err)
	}
	entries, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		return nil, fmt.Errorf("sample documents: %w", err)
	}
	var out []string
	for _, e := range entries {
		rel := path.Join(c.SampleDocuments, e.Name())
		info, err := root.Lstat(filepath.FromSlash(rel))
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxSampleDocumentBytes || !sampleDocumentExt[strings.ToLower(path.Ext(e.Name()))] {
			continue
		}
		out = append(out, rel)
		if len(out) == maxSampleDocuments {
			break
		}
	}
	if len(out) == 0 {
		return nil, errors.New("the app's sample documents folder has no documents")
	}
	sort.Strings(out)
	return out, nil
}

// Value is what the page submits for one input. Files are read by the page
// from a file the person picked and sent as text with their name; the page
// never names a path on this computer.
type Value struct {
	Text     string `json:"text,omitempty"`
	FileName string `json:"fileName,omitempty"`
	Checked  bool   `json:"checked,omitempty"`
}

// Bound is a submission turned into run arguments.
type Bound struct {
	Prompt    string
	Input     []byte // the attached input, nil when none
	InputName string // a plain file name for the attachment header
	MaxBytes  int    // the most of Input to send
	// Collection is the collection a documents app answers from; the
	// prompt is then the question.
	Collection string
}

var collectionIDRE = regexp.MustCompile(`^col_[0-9a-f]{16}$`)

// CollectionInput returns the descriptor's collection input, if any.
func (d *Descriptor) CollectionInput() *Input {
	for i := range d.Inputs {
		if d.Inputs[i].Type == TypeCollection {
			return &d.Inputs[i]
		}
	}
	return nil
}

var safeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// Bind validates a submission and turns it into a prompt and an attachment.
// The prompt is the prompt-bound inputs in declared order: a single one is
// sent as is; several are sent as "Label: value" lines. Empty optional
// inputs are left out.
func (d *Descriptor) Bind(values map[string]Value) (*Bound, error) {
	known := map[string]bool{}
	for _, in := range d.Inputs {
		known[in.ID] = true
	}
	for id := range values {
		if !known[id] {
			return nil, fmt.Errorf("unknown input %q", id)
		}
	}
	filled := func(in Input) bool {
		v := values[in.ID]
		switch in.Type {
		case TypeCheckbox:
			return true
		default:
			return strings.TrimSpace(v.Text) != ""
		}
	}
	b := &Bound{}
	var promptParts []string
	promptInputs := 0
	for _, in := range d.Inputs {
		if in.Bind == BindPrompt {
			promptInputs++
		}
	}
	if c := d.CollectionInput(); c != nil {
		// The collection is always required: there is nothing to answer
		// from without one.
		v := strings.TrimSpace(values[c.ID].Text)
		if v == "" {
			return nil, fmt.Errorf("%s: choose a collection", c.Label)
		}
		if !collectionIDRE.MatchString(v) {
			return nil, fmt.Errorf("%s: %q is not a collection ID", c.Label, v)
		}
		b.Collection = v
	}
	for _, in := range d.Inputs {
		v := values[in.ID]
		if !utf8.ValidString(v.Text) {
			return nil, fmt.Errorf("%s: the text is not valid UTF-8", in.Label)
		}
		if in.Required && !filled(in) {
			return nil, fmt.Errorf("%s is required", in.Label)
		}
		if in.Type == TypeCollection || (!filled(in) && in.Type != TypeCheckbox) {
			continue
		}
		var text string
		switch in.Type {
		case TypeText, TypeTextarea, TypeFile:
			limit := in.MaxBytes
			if in.Bind == BindInput {
				limit = MaxInputBytes
			}
			if len(v.Text) > limit {
				return nil, fmt.Errorf("%s is larger than %d bytes", in.Label, limit)
			}
			if in.Type == TypeFile {
				name := strings.ToLower(v.FileName)
				ok := false
				for _, e := range in.Accept {
					if strings.HasSuffix(name, e) {
						ok = true
					}
				}
				if !ok {
					return nil, fmt.Errorf("%s accepts %s files", in.Label, strings.Join(in.Accept, ", "))
				}
				if strings.ContainsRune(v.Text, 0) {
					return nil, fmt.Errorf("%s looks like a binary file, not text", in.Label)
				}
			}
			text = v.Text
		case TypeSelect:
			ok := false
			for _, o := range in.Options {
				if o.Value == v.Text {
					ok, text = true, o.Label
				}
			}
			if !ok {
				return nil, fmt.Errorf("%s: choose one of the listed options", in.Label)
			}
		case TypeCheckbox:
			text = "no"
			if v.Checked {
				text = "yes"
			}
		case TypeNumber:
			f, err := strconv.ParseFloat(strings.TrimSpace(v.Text), 64)
			if err != nil || f < *in.Min || f > *in.Max {
				return nil, fmt.Errorf("%s must be a number from %g to %g", in.Label, *in.Min, *in.Max)
			}
			text = strconv.FormatFloat(f, 'f', -1, 64)
		}
		if in.Bind == BindInput {
			if b.Input != nil {
				return nil, fmt.Errorf("give only one of %s", strings.Join(d.Validation.OneOfRequired, ", "))
			}
			b.Input, b.MaxBytes = []byte(text), in.MaxBytes
			b.InputName = "input.txt"
			if in.Type == TypeFile {
				if n := strings.Trim(safeName.ReplaceAllString(filepath.Base(v.FileName), "-"), "-."); n != "" {
					b.InputName = n
				}
			}
			continue
		}
		if promptInputs == 1 {
			promptParts = append(promptParts, text)
		} else {
			promptParts = append(promptParts, in.Label+": "+text)
		}
	}
	if d.Validation != nil && len(d.Validation.OneOfRequired) > 0 {
		n := 0
		var labels []string
		for _, in := range d.Inputs {
			for _, id := range d.Validation.OneOfRequired {
				if in.ID == id {
					labels = append(labels, in.Label)
					if filled(in) {
						n++
					}
				}
			}
		}
		if n != 1 {
			return nil, fmt.Errorf("fill in exactly one of: %s", strings.Join(labels, "; "))
		}
	}
	b.Prompt = strings.Join(promptParts, "\n")
	if b.Collection != "" && strings.TrimSpace(b.Prompt) == "" {
		return nil, errors.New("type a question first")
	}
	if strings.TrimSpace(b.Prompt) == "" && b.Input == nil {
		return nil, errors.New("there is nothing to send; fill in the form first")
	}
	if len(b.Prompt) > maxPromptBytes {
		return nil, fmt.Errorf("the prompt is larger than %d bytes", maxPromptBytes)
	}
	return b, nil
}

// Generic is the form for an app without a descriptor: a question, and an
// optional text file attached like `nexus run --input`.
func Generic(title string) *Descriptor {
	d := &Descriptor{
		SchemaVersion: SchemaVersion, Kind: Kind, Layout: "form", Title: title,
		Inputs: []Input{
			{ID: "prompt", Type: TypeTextarea, Label: "Prompt", Bind: BindPrompt, MaxBytes: maxPromptBytes},
			{ID: "file", Type: TypeFile, Label: "Attach a text file (optional)", Bind: BindInput, Accept: []string{".txt", ".log", ".md", ".csv", ".json"}, MaxBytes: defaultMaxBytes},
		},
		Submit:  Submit{Label: "Run", Action: "run"},
		Outputs: []Output{{ID: "result", Type: OutText, Label: "Answer"}},
	}
	return d
}
