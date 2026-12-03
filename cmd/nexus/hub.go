package main

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/verdictlayer/nexusrun/internal/hardware"
	"github.com/verdictlayer/nexusrun/internal/hub"
	"github.com/verdictlayer/nexusrun/internal/store"
)

// hubAccelerator is the only accelerator Hub bundles are produced for.
const hubAccelerator = "cpu"

func newHubCmd() *cobra.Command {
	var catalog string
	var offline bool
	cmd := &cobra.Command{
		Use:   "hub",
		Short: "Find, install and run complete applications from the NexusRun Hub",
		Long: `The Hub lists complete applications: an agent, its model weights, a pinned
inference runtime and a launcher in one bundle. The catalog is signed, and every
bundle is checked against it before anything is unpacked or run. No account is
needed.`,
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
			fmt.Fprintln(tw, "ID\tVERSION\tTHIS COMPUTER\tSUMMARY")
			for _, a := range apps {
				r := a.Latest()
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", a.ID, r.Version, hostFit(r), a.Summary)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&category, "category", "", "only apps in this category")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON")
	return cmd
}

// hostFit says whether a release has a bundle for this computer.
func hostFit(r *hub.Release) string {
	if _, err := r.Target(runtime.GOOS, runtime.GOARCH, hubAccelerator); err != nil {
		return "no bundle"
	}
	return "bundle available"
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
			if rec, _ := hub.Get(home, a.ID); rec != nil {
				fmt.Printf("\nInstalled: %s  (run it with `%s hub run %s -- --help`)\n", rec.Version, binName, a.ID)
			} else if r := a.Latest(); r != nil {
				if _, err := r.Target(runtime.GOOS, runtime.GOARCH, hubAccelerator); err == nil {
					fmt.Printf("\nInstall:   %s hub install %s\n", binName, a.ID)
				}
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
		fmt.Printf("            get it with: %s%s\n", r.Model.PullCommand(), modelSize(r.Model))
	}
	fmt.Printf("Needs:      %s\n", permissions(r))
	if r.Evaluation != nil {
		e := r.Evaluation
		fmt.Printf("Tests:      %d/%d cases of %q passed on %s/%s\n", e.Passed, e.Total, e.Suite, e.Backend, e.Device)
	}
	for _, t := range r.Targets {
		fmt.Printf("Bundle:     %s  download %s, disk %s, memory %s recommended\n",
			t.Platform(), hub.Human(t.DownloadBytes), hub.Human(t.RequiredDiskBytes), hub.Human(t.RecommendedRAMBytes))
		if len(t.CPUFeatures) > 0 || t.Libc != "" {
			fmt.Printf("            CPU features %s; %s\n", strings.Join(t.CPUFeatures, ", "), t.Libc)
		}
	}
	if r.Changelog != "" {
		fmt.Printf("Changes:    %s\n", r.Changelog)
	}
}

func permissions(r *hub.Release) string {
	var parts []string
	if len(r.Capabilities) == 0 {
		parts = append(parts, "no tools; reads only the input you give it and connects only to its own inference engine on this computer")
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
		Short: "Download, verify and install an application bundle",
		Long: `Install resolves the app to an exact version and bundle digest from the signed
catalog, checks this computer against its requirements, downloads the bundle
(or reads it from --from), verifies it, and only then makes it active. A failed
or interrupted install leaves any previously installed version untouched.

For a computer without internet access, copy the bundle and the catalog files
(catalog.v1.json and catalog.v1.json.sig) to it and run:

  nexus hub install --catalog ./catalog.v1.json --from ./bundle.tar.gz publisher/app`,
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
	cmd.Flags().StringVar(&from, "from", "", "install from a bundle file already on this computer")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "accept the permissions the app declares")
	return cmd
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
	t, err := r.Target(runtime.GOOS, runtime.GOARCH, hubAccelerator)
	if err != nil {
		return err
	}
	hw := hardware.Detect()
	if missing := missingFeatures(hw.CPUFeatures, t.CPUFeatures); len(missing) > 0 {
		return fmt.Errorf("this CPU lacks %s, which the %s bundle's runtime needs; it would stop with \"Illegal instruction\"", strings.Join(missing, ", "), t.Platform())
	}
	fmt.Printf("%s %s for %s\n", a.Name, r.Version, t.Platform())
	fmt.Printf("  License:    %s", a.License)
	if r.Model != nil {
		fmt.Printf("; model %s (%s)", r.Model.Name, r.Model.License)
	}
	fmt.Printf("\n  Download:   %s   Disk: %s   Memory: %s recommended\n", hub.Human(t.DownloadBytes), hub.Human(t.RequiredDiskBytes), hub.Human(t.RecommendedRAMBytes))
	if r.Model != nil {
		fmt.Printf("  Model:      %s from Ollama%s\n", r.Model.OllamaRef(), modelSize(r.Model))
	}
	fmt.Printf("  Digest:     %s\n", t.BundleDigest)
	fmt.Printf("  Needs:      %s\n", permissions(r))
	if hw.TotalRAMMB > 0 && hw.TotalRAMMB<<20 < t.RecommendedRAMBytes {
		logf("warning: this computer has %s of memory, less than the %s recommended; it may run slowly or fail to load the model", hub.Human(hw.TotalRAMMB<<20), hub.Human(t.RecommendedRAMBytes))
	}
	if (len(r.Capabilities) > 0 || len(r.Secrets) > 0) && !yes {
		return fmt.Errorf("%s asks for the access listed above; rerun with --yes to accept it", a.ID)
	}
	in := &hub.Installer{Home: home, Logf: logf, Progress: func(done, total int64) {
		fmt.Fprintf(os.Stderr, "\r  %s / %s", hub.Human(done), hub.Human(total))
		if done == total {
			fmt.Fprintln(os.Stderr)
		}
	}}
	rec, changed, err := in.Install(cmd.Context(), hub.Request{App: a, Release: r, Target: t, KeyID: l.KeyID, Catalog: l.Location, From: from})
	if err != nil {
		return err
	}
	if !changed {
		fmt.Printf("%s@%s is already installed.\n", a.ID, rec.Version)
	} else {
		fmt.Printf("Installed %s@%s in %s\n", a.ID, rec.Version, rec.Dir)
	}
	fmt.Printf("Run it:  %s hub run %s -- -p \"your question\"\n", binName, a.ID)
	return nil
}

func missingFeatures(have, need []string) []string {
	set := map[string]bool{}
	for _, f := range have {
		set[strings.ToLower(f)] = true
	}
	var missing []string
	for _, f := range need {
		if !set[strings.ToLower(f)] {
			missing = append(missing, f)
		}
	}
	return missing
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
			fmt.Fprintln(tw, "ID\tVERSION\tPLATFORM\tINSTALLED")
			for _, r := range list {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.ID, r.Version, r.Platform, r.InstalledAt.Local().Format("2006-01-02 15:04"))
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
		Short: "Remove an installed application and its run history",
		Long: `Remove deletes the application's bundle and the run history stored beside it.
It never touches files you passed to the app, other apps, or the rest of the
NexusRun store.`,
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

func newHubRunCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "run <publisher/app> [-- run flags]",
		Short: "Run an installed application",
		Long: `Run starts the installed bundle's own launcher, with its pinned NexusRun and
inference runtime. Everything after -- is passed to it; it accepts the flags of
` + "`nexus run`" + `, for example:

  nexus hub run nexusrun/log-inspector -- --input ./app.log`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := store.Open()
			if err != nil {
				return err
			}
			id, _ := hub.SplitRef(args[0])
			rec, err := hub.Get(s.Root, id)
			if err != nil {
				return err
			}
			if rec == nil {
				return fmt.Errorf("%s is not installed; use `%s hub install %s`", id, binName, id)
			}
			// A revocation already known on this computer stops the app.
			// One published since the catalog was last refreshed cannot be
			// known offline; `nexus hub update` refreshes it.
			if l, err := (hub.Source{Home: s.Root, Location: rec.Catalog, Offline: true}).Load(cmd.Context()); err == nil {
				if a, err := l.Find(id); err == nil {
					if r, err := a.Release(rec.Version); err == nil && r.Status == hub.StatusRevoked {
						msg := fmt.Sprintf("%s@%s has been revoked by its publisher", id, rec.Version)
						if r.RevokedReason != "" {
							msg += ": " + r.RevokedReason
						}
						return fmt.Errorf("%s; run `%s hub update %s`", msg, binName, id)
					}
				}
			}
			return execLauncher(rec.Launcher(), args[1:])
		},
	}
}

// launcherEnv drops variables the bundle sets for itself, so the bundle
// uses its own state directory and runtime rather than the caller's.
func launcherEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == "NEXUSRUN_HOME" || strings.HasPrefix(k, "NEXUSRUN_LLAMA_") || k == "LD_LIBRARY_PATH" {
			continue
		}
		env = append(env, kv)
	}
	return env
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
