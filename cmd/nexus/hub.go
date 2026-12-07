package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/verdictlayer/nexusrun/internal/engine"
	"github.com/verdictlayer/nexusrun/internal/hardware"
	"github.com/verdictlayer/nexusrun/internal/hub"
	installer "github.com/verdictlayer/nexusrun/internal/install"
	"github.com/verdictlayer/nexusrun/internal/manifest"
	"github.com/verdictlayer/nexusrun/internal/store"
)

func newHubCmd() *cobra.Command {
	var catalog string
	var offline bool
	cmd := &cobra.Command{
		Use:   "hub",
		Short: "Find, install, test and run applications from the NexusRun Hub",
		Long: `The Hub lists ready-made applications. Each one is a unit source: a nexus.yaml
with its prompts and acceptance tests, the same on every operating system. Its
model is pinned by digest and downloaded from Hugging Face into the NexusRun
store, or comes from Ollama. The catalog is signed, and every source is checked
against it before anything is unpacked or run. No account is needed.

NexusRun Studio (nexus studio) does the same from a window: browse, install
with the inference engine and model, test, and use each app through its form.`,
	}
	cmd.PersistentFlags().StringVar(&catalog, "catalog", "", "catalog URL or file (default: the official catalog, or $"+hub.CatalogEnv+")")
	cmd.PersistentFlags().BoolVar(&offline, "offline", false, "use only the catalog already verified on this computer")
	load := func(cmd *cobra.Command) (*hub.Loaded, string, error) {
		s, err := store.Open()
		if err != nil {
			return nil, "", err
		}
		l, err := hub.Source{Home: s.Root, Location: catalog, Offline: offline}.Load(cmd.Context())
		if err != nil {
			return nil, "", err
		}
		if l.Stale {
			logf("note: could not refresh the catalog (%v); using the copy verified %s", l.StaleErr, l.Fetched.Local().Format("2006-01-02 15:04"))
		}
		return l, s.Root, nil
	}
	cmd.AddCommand(
		newHubSearchCmd(load),
		newHubInfoCmd(load),
		newHubInstallCmd(load),
		newHubUpdateCmd(load),
		newHubListCmd(),
		newHubRemoveCmd(),
		newHubRunCmd(),
		newHubTestCmd(),
		newHubRollbackCmd(),
	)
	return cmd
}

type hubLoader func(*cobra.Command) (*hub.Loaded, string, error)

func newHubSearchCmd(load hubLoader) *cobra.Command {
	var category string
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "search [text]",
		Short: "Search the catalog",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			l, _, err := load(cmd)
			if err != nil {
				return err
			}
			q := ""
			if len(args) == 1 {
				q = args[0]
			}
			apps := l.Search(q, category)
			if jsonOut {
				return printJSON(apps)
			}
			if len(apps) == 0 {
				fmt.Println("No applications match.")
				return nil
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tVERSION\tMODEL\tSUMMARY")
			for _, a := range apps {
				r := a.Latest()
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", a.ID, r.Version, modelState(r), a.Summary)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&category, "category", "", "only apps in this category")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON")
	return cmd
}

// modelState says whether this computer already has a release's model.
func modelState(r *hub.Release) string {
	if r.Model == nil {
		return ""
	}
	if hub.LocalModel(r.Model) != nil {
		if !r.Model.IsOllama() {
			return "downloads " + hub.Human(r.Model.Bytes)
		}
		return "needs: " + r.Model.PullCommand()
	}
	if !r.Model.IsOllama() {
		return "model ready"
	}
	return r.Model.OllamaRef() + " ready"
}

func newHubInfoCmd(load hubLoader) *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "info <publisher/app>",
		Short: "Show an application's requirements, permissions and releases",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			l, home, err := load(cmd)
			if err != nil {
				return err
			}
			id, _ := hub.SplitRef(args[0])
			a, err := l.Find(id)
			if err != nil {
				return err
			}
			if jsonOut {
				return printJSON(a)
			}
			fmt.Printf("%s  (%s)\n%s\n\n", a.Name, a.ID, a.Summary)
			if a.Description != "" {
				fmt.Printf("%s\n\n", a.Description)
			}
			fmt.Printf("Publisher:  %s\nLicense:    %s\nSource:     %s\n", a.Publisher, a.License, a.SourceURL)
			if a.SupportURL != "" {
				fmt.Printf("Support:    %s\n", a.SupportURL)
			}
			if r := a.Latest(); r != nil {
				fmt.Println()
				printRelease(r)
			}
			if len(a.Limitations) > 0 {
				fmt.Println("\nLimits:")
				for _, s := range a.Limitations {
					fmt.Printf("  - %s\n", s)
				}
			}
			fmt.Println("\nReleases:")
			for _, r := range a.Releases {
				line := fmt.Sprintf("  %-10s %-11s %s", r.Version, r.Status, r.Published)
				if r.Status == hub.StatusRevoked && r.RevokedReason != "" {
					line += "  " + r.RevokedReason
				}
				fmt.Println(line)
			}
			if rec, _ := hub.Get(home, a.ID); rec != nil && rec.Current() {
				fmt.Printf("\nInstalled: %s in %s\n", rec.Version, rec.Dir)
			} else if a.Latest() != nil {
				fmt.Printf("\nInstall:   %s hub install %s\n", binName, a.ID)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON")
	return cmd
}

func modelSize(m *hub.Model) string {
	if m.Bytes > 0 {
		return " (" + hub.Human(m.Bytes) + ")"
	}
	return ""
}

func printRelease(r *hub.Release) {
	fmt.Printf("Version:    %s (published %s)\n", r.Version, r.Published)
	if r.Model != nil {
		fmt.Printf("Model:      %s, license %s\n", r.Model.Name, r.Model.License)
		if r.Model.IsOllama() {
			fmt.Printf("            get it with: %s%s\n", r.Model.PullCommand(), modelSize(r.Model))
		} else {
			fmt.Printf("            downloaded from Hugging Face during install%s\n", modelSize(r.Model))
		}
	}
	if r.RecommendedRAMBytes > 0 {
		fmt.Printf("Memory:     %s recommended\n", hub.Human(r.RecommendedRAMBytes))
	}
	fmt.Printf("Needs:      %s\n", permissions(r))
	if r.Evaluation != nil {
		e := r.Evaluation
		host := ""
		if e.Host != "" {
			host = " on " + e.Host
		}
		fmt.Printf("Tests:      %d/%d cases of %q passed with %s/%s%s (run them here with `%s hub test`)\n", e.Passed, e.Total, e.Suite, e.Backend, e.Device, host, binName)
		if e.MinPassed > 0 {
			gate := fmt.Sprintf("%d of %d", e.MinPassed, e.Total)
			if len(e.Required) > 0 {
				gate += ", including " + strings.Join(e.Required, ", ")
			}
			fmt.Printf("Gate:       %s must pass\n", gate)
		}
	}
	if r.Changelog != "" {
		fmt.Printf("Changes:    %s\n", r.Changelog)
	}
}

func permissions(r *hub.Release) string {
	var parts []string
	if len(r.Capabilities) == 0 {
		parts = append(parts, "no tools; reads only the input you give it and runs on this computer's own inference engine")
	} else {
		parts = append(parts, "access: "+strings.Join(r.Capabilities, ", "))
	}
	if len(r.Secrets) > 0 {
		parts = append(parts, "secrets: "+strings.Join(r.Secrets, ", "))
	}
	return strings.Join(parts, "; ")
}

func newHubInstallCmd(load hubLoader) *cobra.Command {
	var from string
	var yes bool
	cmd := &cobra.Command{
		Use:   "install <publisher/app>[@version]",
		Short: "Download, verify and install an application",
		Long: `Install resolves the app to an exact version and source digest from the signed
catalog, downloads the source (or reads it from --from) and verifies it, then
does what an install in Studio does: gets an inference engine if this computer
has none and the model the app pins (a Hugging Face file into the NexusRun
store, or an Ollama model through ollama pull), after asking or with --yes;
runs the app's acceptance tests here; and makes the version active only when
they meet the release's gate. A failed, refused or interrupted install leaves
any previously installed version active; the version it replaces is kept,
and ` + "`nexus hub rollback`" + ` restores it.

For a computer without internet access, copy the source archive and the catalog
files (catalog.v4.json and catalog.v4.json.sig) to it, with the model already in
its NexusRun store or Ollama, and run:

  nexus hub install --catalog ./catalog.v4.json --from ./app.tar.gz publisher/app`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			l, home, err := load(cmd)
			if err != nil {
				return err
			}
			id, version := hub.SplitRef(args[0])
			return hubInstall(cmd, l, home, id, version, from, yes)
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "install from a source archive already on this computer")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "accept the model download and the permissions the app declares")
	return cmd
}

// confirm asks a yes/no question on the terminal.
// engineReady reports whether an inference engine that runs a model file
// directly is available, as Studio checks before an install.
func engineReady() bool { return runtimeName() != "" }

func runtimeName() string {
	for _, c := range engine.ProbeAll() {
		if c.Available && c.AcceptsModelPath {
			return c.Backend
		}
	}
	return ""
}

func confirm(cmd *cobra.Command, question string) (bool, error) {
	fmt.Fprintf(cmd.OutOrStdout(), "%s [y/N] ", question)
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "y" || line == "yes", nil
}

func hubInstall(cmd *cobra.Command, l *hub.Loaded, home, id, version, from string, yes bool) error {
	a, err := l.Find(id)
	if err != nil {
		return err
	}
	r, err := a.Release(version)
	if err != nil {
		return err
	}
	if !r.Installable() {
		msg := fmt.Sprintf("%s@%s is %s and cannot be installed", a.ID, r.Version, r.Status)
		if r.RevokedReason != "" {
			msg += ": " + r.RevokedReason
		}
		return fmt.Errorf("%s", msg)
	}
	if r.Source == nil || r.Model == nil {
		return fmt.Errorf("%s@%s has no source or model in the catalog", a.ID, r.Version)
	}
	fmt.Printf("%s %s\n", a.Name, r.Version)
	fmt.Printf("  License:    %s; model %s (%s)\n", a.License, r.Model.Name, r.Model.License)
	fmt.Printf("  Model:      %s from %s%s\n", strings.TrimPrefix(r.Model.Source, "ollama:"), r.Model.Origin(), modelSize(r.Model))
	fmt.Printf("  Source:     %s, %s\n", hub.Human(r.Source.Bytes), r.Source.Digest)
	fmt.Printf("  Needs:      %s\n", permissions(r))
	hw := hardware.Detect()
	if hw.TotalRAMMB > 0 && r.RecommendedRAMBytes > 0 && hw.TotalRAMMB<<20 < r.RecommendedRAMBytes {
		logf("warning: this computer has %s of memory, less than the %s recommended; it may run slowly or fail to load the model", hub.Human(hw.TotalRAMMB<<20), hub.Human(r.RecommendedRAMBytes))
	}
	if (len(r.Capabilities) > 0 || len(r.Secrets) > 0) && !yes {
		return fmt.Errorf("%s asks for the access listed above; rerun with --yes to accept it", a.ID)
	}
	// The same steps as an install in Studio: stage the verified source, get
	// the engine and model, run the app's acceptance tests here, and make the
	// version active only when its gate passes.
	needEngine := !engineReady()
	var downloads []string
	if needEngine {
		downloads = append(downloads, "an inference engine (llama.cpp, into NexusRun's own folder)")
	}
	if r.Model.IsOllama() && hub.ModelPresent(home, r.Model) != nil {
		downloads = append(downloads, fmt.Sprintf("%s through %s", r.Model.Name, r.Model.PullCommand()))
	} else if !r.Model.IsOllama() && hub.ModelPresent(home, r.Model) != nil {
		downloads = append(downloads, fmt.Sprintf("%s (%s) from %s", r.Model.Name, hub.Human(r.Model.Bytes), r.Model.Origin()))
		if free := hub.FreeBytes(home); free >= 0 && free < r.Model.Bytes+r.Source.Bytes {
			return fmt.Errorf("the model needs %s and %s is free in %s", hub.Human(r.Model.Bytes), hub.Human(free), home)
		}
	}
	if len(downloads) > 0 && !yes {
		ok, err := confirm(cmd, "Download "+strings.Join(downloads, " and ")+"?")
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("the app needs these downloads; rerun and accept them, or pass --yes")
		}
	}
	in := &hub.Installer{Home: home, Logf: logf, Progress: func(done, total int64) {
		fmt.Fprintf(os.Stderr, "\r  %s / %s", hub.Human(done), hub.Human(total))
		if done == total {
			fmt.Fprintln(os.Stderr)
		}
	}, CheckModel: func(*hub.Model) error { return nil }}
	st, err := in.Begin(cmd.Context(), hub.Request{App: a, Release: r, KeyID: l.KeyID, Catalog: l.Location, From: from})
	if err != nil {
		return err
	}
	activated := false
	defer func() {
		if !activated {
			st.Discard()
		}
	}()
	if st.Same != nil {
		activated = true
		st.Discard()
		fmt.Printf("%s@%s is already installed.\n", a.ID, st.Same.Version)
		fmt.Printf("Run it:    %s hub run %s -- --help\n", binName, a.ID)
		return nil
	}
	s, err := store.OpenRoot(home)
	if err != nil {
		return err
	}
	lastPct := map[string]int64{}
	req := installer.Request{Models: true, Runtime: needEngine, RunTests: true, Progress: func(kind, message string, done, total int64) {
		if done > 0 && total > 0 {
			pct := 100 * done / total
			if last, ok := lastPct[kind]; ok && last == pct {
				return
			}
			lastPct[kind] = pct
			fmt.Fprintf(os.Stderr, "[%s] %s — %d%%\n", kind, message, pct)
		} else if done == 0 {
			fmt.Fprintf(os.Stderr, "[%s] %s\n", kind, message)
		}
	}}
	result, err := installer.Apply(cmd.Context(), s, st.Dir, req)
	if err != nil {
		return err
	}
	for _, c := range result.Checks {
		if c.Status == installer.ActionRequired || c.Status == installer.Blocked {
			return fmt.Errorf("%s: %s", c.Summary, c.Detail)
		}
	}
	t := result.Tests
	if t != nil {
		fmt.Printf("Acceptance tests: %d passed, %d failed on %s/%s\n", t.Passed, t.Failed, t.Backend, t.Device)
	}
	if reason := t.GateFailure(); reason != "" {
		cur := "Nothing was activated."
		if rec, _ := hub.Get(home, a.ID); rec != nil && rec.Current() && rec.Version != r.Version {
			cur = rec.Version + " stays active."
		}
		return fmt.Errorf("%s %s did not pass its acceptance tests on this computer (%s). %s", a.Name, r.Version, reason, cur)
	}
	rec, err := in.Activate(st, t.HubEvaluation(r.Model.Digest, runtimeName()))
	if err != nil {
		return err
	}
	activated = true
	fmt.Printf("Installed %s@%s in %s\n", a.ID, rec.Version, rec.Dir)
	fmt.Printf("Run it:    %s hub run %s -- --help\n", binName, a.ID)
	fmt.Printf("Test it:   %s hub test %s\n", binName, a.ID)
	fmt.Printf("Build it:  %s build %s\n", binName, rec.Dir)
	return nil
}

func newHubUpdateCmd(load hubLoader) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "update <publisher/app>",
		Short: "Install the newest published release of an installed application",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			l, home, err := load(cmd)
			if err != nil {
				return err
			}
			id, _ := hub.SplitRef(args[0])
			cur, err := hub.Get(home, id)
			if err != nil {
				return err
			}
			if cur == nil {
				return fmt.Errorf("%s is not installed; use `%s hub install %s`", id, binName, id)
			}
			a, err := l.Find(id)
			if err != nil {
				return err
			}
			latest := a.Latest()
			if latest == nil || hub.CompareVersions(latest.Version, cur.Version) <= 0 {
				fmt.Printf("%s@%s is the newest published release.\n", id, cur.Version)
				return nil
			}
			fmt.Printf("Updating %s from %s to %s\n", id, cur.Version, latest.Version)
			return hubInstall(cmd, l, home, id, latest.Version, "", yes)
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "accept the permissions the new release declares")
	return cmd
}

func newHubListCmd() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List installed applications",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := store.Open()
			if err != nil {
				return err
			}
			list, err := hub.List(s.Root)
			if err != nil {
				return err
			}
			if jsonOut {
				return printJSON(list)
			}
			if len(list) == 0 {
				fmt.Printf("No Hub applications installed. Find one with `%s hub search`.\n", binName)
				return nil
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tVERSION\tUNIT\tINSTALLED")
			for _, r := range list {
				unit := r.UnitRef
				if !r.Current() {
					unit = "reinstall needed"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.ID, r.Version, unit, r.InstalledAt.Local().Format("2006-01-02 15:04"))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON")
	return cmd
}

func newHubRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <publisher/app>",
		Short: "Remove an installed application",
		Long: `Remove deletes the application's installed source. It never touches files you
passed to the app, its model in Ollama, other apps, or the rest of the NexusRun
store.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := store.Open()
			if err != nil {
				return err
			}
			id, _ := hub.SplitRef(args[0])
			if err := hub.Remove(s.Root, id); err != nil {
				return err
			}
			fmt.Printf("Removed %s\n", id)
			return nil
		},
	}
}

func newHubRollbackCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rollback <publisher/app>",
		Short: "Make the previously installed version of an application active again",
		Long: `Each install keeps the version it replaced. Rollback makes that version active
again and keeps the current one, so running it twice switches back.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := store.Open()
			if err != nil {
				return err
			}
			id, _ := hub.SplitRef(args[0])
			rec, err := hub.Rollback(s.Root, id)
			if err != nil {
				return err
			}
			fmt.Printf("%s@%s is active again (%s is kept).\n", id, rec.Version, rec.Previous.Version)
			return nil
		},
	}
}

func newHubRunCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "run <publisher/app> [-- run flags]",
		Short: "Run an installed application",
		Long: `Run runs the installed app with ` + "`nexus run`" + ` on this computer's inference
engine. Everything after -- is passed to it, for example:

  nexus hub run nexusrun/log-inspector -- --input ./app.log

An app that answers from documents is asked with ` + "`nexus docs ask`" + ` instead; give
the collection and the question after --:

  nexus hub run nexusrun/private-docs -- col_1234abcd5678ef90 "What is the lockout code?"`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rec, err := hubInstalled(cmd, args[0])
			if err != nil {
				return err
			}
			if m, err := manifest.Load(rec.Dir); err == nil && slices.Contains(m.Capabilities, "documents") {
				return runSelf(append(append([]string{"docs", "ask"}, args[1:]...), "--app", rec.Dir))
			}
			return runSelf(append([]string{"run", rec.Dir}, args[1:]...))
		},
	}
}

func newHubTestCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "test <publisher/app> [-- eval flags]",
		Short: "Run an installed application's acceptance tests on this computer",
		Long: `Test runs the app's own acceptance suite with ` + "`nexus eval`" + `, on this computer's
inference engine, and saves the result like any other evaluation. Everything
after -- is passed to it, for example:

  nexus hub test nexusrun/log-inspector -- --repeat 3`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rec, err := hubInstalled(cmd, args[0])
			if err != nil {
				return err
			}
			return runSelf(append([]string{"eval", rec.Dir}, args[1:]...))
		},
	}
}

// hubInstalled returns the installed, current, unrevoked release of an app.
func hubInstalled(cmd *cobra.Command, ref string) (*hub.Installed, error) {
	s, err := store.Open()
	if err != nil {
		return nil, err
	}
	id, _ := hub.SplitRef(ref)
	rec, err := hub.Get(s.Root, id)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, fmt.Errorf("%s is not installed; use `%s hub install %s`", id, binName, id)
	}
	if !rec.Current() {
		return nil, fmt.Errorf("%s was installed by an older NexusRun; install it again with `%s hub install %s`", id, binName, id)
	}
	if err := rec.Verify(); err != nil {
		return nil, err
	}
	// A revocation already known on this computer stops the app. One
	// published since the catalog was last refreshed cannot be known
	// offline; `nexus hub update` refreshes it.
	if l, err := (hub.Source{Home: s.Root, Location: rec.Catalog, Offline: true}).Load(cmd.Context()); err == nil {
		if a, err := l.Find(id); err == nil {
			if r, err := a.Release(rec.Version); err == nil && r.Status == hub.StatusRevoked {
				msg := fmt.Sprintf("%s@%s has been revoked by its publisher", id, rec.Version)
				if r.RevokedReason != "" {
					msg += ": " + r.RevokedReason
				}
				return nil, fmt.Errorf("%s; run `%s hub update %s`", msg, binName, id)
			}
		}
	}
	return rec, nil
}

// runSelf runs this nexus binary with args, connected to the terminal, and
// exits with its status.
func runSelf(args []string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	c := exec.Command(self, args...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = c.Run()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		os.Exit(exitErr.ExitCode())
	}
	return err
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
