package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/verdictlayer/nexusrun/internal/fleet"
	"github.com/verdictlayer/nexusrun/internal/store"
	"github.com/verdictlayer/nexusrun/internal/unit"
)

func fleetAdmin(repository string) (*fleet.Client, error) {
	c, err := fleet.NewClient(repository, "")
	if err != nil {
		return nil, err
	}
	host := strings.SplitN(repository, "/", 2)[0]
	c.Token = unit.RegistryToken(host)
	if c.Token == "" {
		return nil, errors.New("sign in with nexus login before managing the fleet")
	}
	return c, nil
}

func newFleetCmd() *cobra.Command {
	c := &cobra.Command{Use: "fleet", Short: "Enroll hosts and manage test-gated agent releases"}
	c.AddCommand(newFleetJoinCmd(), newFleetSyncCmd(false), newFleetSyncCmd(true), newFleetRunCmd(), newFleetStatusCmd(), newFleetListCmd(), newFleetReleaseCmd(false), newFleetReleaseCmd(true), newFleetPauseCmd(), newFleetRemoveCmd(), newFleetServeCmd(), newFleetKeyCmd(), newFleetRecordCmd(), newFleetVerifyCmd())
	return c
}

func newFleetJoinCmd() *cobra.Command {
	var name, channel string
	c := &cobra.Command{Use: "join <registry/org/repository>", Short: "Enroll this Linux amd64 host for one repository and release channel", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if !fleet.ValidName(name) || !fleet.ValidChannel(channel) {
			return errors.New("a valid --name and --channel are required")
		}
		hw := fleet.HostHardware()
		if hw.OS != "linux" || hw.Arch != "amd64" {
			return errors.New("fleet enrollment requires Linux amd64")
		}
		s, err := store.Open()
		if err != nil {
			return err
		}
		unlock, err := fleet.Lock(s.Root)
		if err != nil {
			return err
		}
		defer unlock()
		if _, err = fleet.LoadEnrollment(s.Root); !errors.Is(err, os.ErrNotExist) {
			return errors.New("this NexusRun home is already enrolled or has invalid enrollment state")
		}
		client, err := fleetAdmin(args[0])
		if err != nil {
			return err
		}
		key, err := fleet.NewHostKey()
		if err != nil {
			return err
		}
		publicKey := fleet.EncodePublicKey(key.Public().(ed25519.PublicKey))
		var enrolled struct {
			HostID string `json:"hostID"`
			Token  string `json:"token"`
		}
		if err = client.Admin(cmd.Context(), "POST", "enroll", map[string]any{"name": name, "repository": client.Repository, "channel": channel, "hardware": hw, "publicKey": publicKey}, &enrolled); err != nil {
			return err
		}
		if err = fleet.SaveHostKey(s.Root, key); err != nil {
			return fmt.Errorf("host enrolled but its signing key could not be saved; remove host %s in Cloud before retrying", enrolled.HostID)
		}
		if err = fleet.SaveEnrollment(s.Root, fleet.Enrollment{HostID: enrolled.HostID, Name: name, Repository: args[0], Channel: channel, Token: enrolled.Token}); err != nil {
			return fmt.Errorf("host enrolled but local credentials could not be saved; remove host %s in Cloud before retrying", enrolled.HostID)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Enrolled %s (%s) in %s\nHost key %s\nNext: nexus fleet serve, or nexus fleet sync\n", name, enrolled.HostID, channel, fleet.Fingerprint(publicKey))
		return nil
	}}
	c.Flags().StringVar(&name, "name", "", "unique host label, without paths or personal information")
	c.Flags().StringVar(&channel, "channel", "production", "release channel")
	_ = c.MarkFlagRequired("name")
	return c
}

func newFleetSyncCmd(watch bool) *cobra.Command {
	name := "sync"
	description := "Check for an update, test it locally, then atomically activate it"
	if watch {
		name = "watch"
		description = "Poll outbound for fleet updates until interrupted"
	}
	var interval, timeout time.Duration
	c := &cobra.Command{Use: name, Short: description, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if timeout < time.Second || timeout > time.Hour || interval < 5*time.Second {
			return errors.New("timeout must be 1s-1h and interval at least 5s")
		}
		s, err := store.Open()
		if err != nil {
			return err
		}
		e, err := fleet.LoadEnrollment(s.Root)
		if err != nil {
			return errors.New("enroll this host with nexus fleet join first")
		}
		client, err := fleet.NewClient(e.Repository, e.Token)
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		for {
			op, cancel := context.WithTimeout(ctx, timeout)
			result, syncErr := fleet.Sync(op, s.Root, fleet.HostHardware(), client, fleet.NativePrepare(s.Root))
			cancel()
			if err = json.NewEncoder(cmd.OutOrStdout()).Encode(result); err != nil {
				return err
			}
			if !watch {
				return syncErr
			}
			if syncErr != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), syncErr)
			}
			timer := time.NewTimer(interval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-timer.C:
			}
		}
	}}
	c.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "maximum time to download and test a release, including every candidate model")
	c.Flags().DurationVar(&interval, "interval", 30*time.Second, "poll interval for watch")
	return c
}

func newFleetRunCmd() *cobra.Command {
	var prompt string
	var tokens int
	c := &cobra.Command{Use: "run", Short: "Run the active local fleet release through its exact CPU runtime", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := store.Open()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		res, err := fleet.Run(ctx, s.Root, prompt, tokens)
		if err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), res.Text)
		fmt.Fprintf(cmd.ErrOrStderr(), "%s on CPU · %d tokens\n", res.Backend, res.TokensOut)
		return nil
	}}
	c.Flags().StringVarP(&prompt, "prompt", "p", "", "question to send to the active agent")
	c.Flags().IntVarP(&tokens, "max-tokens", "n", 256, "maximum output tokens")
	_ = c.MarkFlagRequired("prompt")
	return c
}

func newFleetStatusCmd() *cobra.Command {
	return &cobra.Command{Use: "status", Short: "Show local enrollment and active release without contacting Cloud", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := store.Open()
		if err != nil {
			return err
		}
		e, err := fleet.LoadEnrollment(s.Root)
		if err != nil {
			return errors.New("this NexusRun home has no readable fleet enrollment")
		}
		state, err := fleet.LoadState(s.Root)
		if err != nil {
			return err
		}
		status := map[string]any{"hostID": e.HostID, "name": e.Name, "repository": e.Repository, "channel": e.Channel, "active": state.Active, "previous": state.Previous, "lastCode": state.LastCode, "reportPending": state.Pending != nil}
		if key, err := fleet.LoadHostKey(s.Root); err == nil {
			status["hostKey"] = fleet.Fingerprint(fleet.EncodePublicKey(key.Public().(ed25519.PublicKey)))
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(status)
	}}
}

func fleetOrgClient(ref string) (*fleet.Client, error) {
	if strings.Count(ref, "/") != 1 {
		return nil, errors.New("organization must be registry/organization")
	}
	return fleetAdmin(ref + "/fleet")
}

func newFleetListCmd() *cobra.Command {
	return &cobra.Command{Use: "list <registry/org>", Short: "List enrolled hosts, release history and aggregate results", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := fleetOrgClient(args[0])
		if err != nil {
			return err
		}
		var result json.RawMessage
		if err = c.Admin(cmd.Context(), "GET", "status", nil, &result); err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), string(result))
		return nil
	}}
}

func newFleetReleaseCmd(rollback bool) *cobra.Command {
	var channel, digest, runtimeID string
	var canaries int
	verb := "release"
	description := "Publish an immutable candidate, beginning with enrolled canary hosts"
	if rollback {
		verb = "rollback"
		description = "Create a test-gated rollout of the previous active release"
	}
	c := &cobra.Command{Use: verb + " <registry/org/repository>", Short: description, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if !fleet.ValidChannel(channel) || canaries < 1 || canaries > 1000 {
			return errors.New("valid channel and 1-1000 canaries required")
		}
		if !rollback && (!fleet.ValidDigest(digest) || !fleet.ValidRuntime(runtimeID)) {
			return errors.New("an immutable --digest and Linux amd64 CPU --runtime ID are required")
		}
		client, err := fleetAdmin(args[0])
		if err != nil {
			return err
		}
		if !rollback {
			for _, w := range releaseWarnings(cmd.Context(), client, args[0], channel, digest) {
				fmt.Fprintln(cmd.ErrOrStderr(), "warning:", w)
			}
		}
		body := map[string]any{"repository": client.Repository, "channel": channel, "canaryCount": canaries}
		if !rollback {
			body["digest"] = digest
			body["runtimeID"] = runtimeID
		}
		var result json.RawMessage
		action := "releases"
		if rollback {
			action = "rollback"
		}
		if err = client.Admin(cmd.Context(), "POST", action, body, &result); err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), string(result))
		return nil
	}}
	c.Flags().StringVar(&channel, "channel", "production", "release channel")
	c.Flags().IntVar(&canaries, "canaries", 1, "number of enrolled hosts that must activate before wider rollout")
	if !rollback {
		c.Flags().StringVar(&digest, "digest", "", "exact pushed artifact SHA-256 digest")
		c.Flags().StringVar(&runtimeID, "runtime", "", "exact managed CPU runtime ID, preinstalled on the hosts")
		_ = c.MarkFlagRequired("digest")
		_ = c.MarkFlagRequired("runtime")
	}
	return c
}

// releaseWarnings checks a release against the hosts enrolled in its
// channel before it is published, from the artifact's manifest and the
// memory each host last reported. It only advises: a check that cannot run
// says so and publishing goes ahead.
func releaseWarnings(ctx context.Context, client *fleet.Client, repository, channel, digest string) []string {
	m, om, err := unit.InspectPinned(ctx, repository, digest, client.Token)
	if err != nil {
		return []string{"could not check the artifact against this channel's hosts: " + err.Error()}
	}
	var status struct {
		Hosts []struct {
			Name       string `json:"name"`
			Repository string `json:"repository"`
			Channel    string `json:"channel"`
			Hardware   struct {
				RAMMB int64 `json:"ramMB"`
			} `json:"hardware"`
		} `json:"hosts"`
	}
	if err = client.Admin(ctx, "GET", "status", nil, &status); err != nil {
		return []string{"could not check the artifact against this channel's hosts: " + err.Error()}
	}
	var hosts []fleet.ChannelHost
	for _, h := range status.Hosts {
		if strings.EqualFold(h.Repository, client.Repository) && h.Channel == channel {
			hosts = append(hosts, fleet.ChannelHost{Name: h.Name, RAMMB: h.Hardware.RAMMB})
		}
	}
	return fleet.PublishWarnings(m, om, hosts)
}

func newFleetPauseCmd() *cobra.Command {
	return &cobra.Command{Use: "pause <registry/org> <release-id>", Short: "Stop further activation of a release", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := fleetOrgClient(args[0])
		if err != nil {
			return err
		}
		return c.Admin(cmd.Context(), "POST", "releases/"+args[1]+"/pause", map[string]any{}, nil)
	}}
}
func newFleetRemoveCmd() *cobra.Command {
	return &cobra.Command{Use: "remove <registry/org> <host-id>", Short: "Revoke a host's update and repository access", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := fleetOrgClient(args[0])
		if err != nil {
			return err
		}
		return c.Admin(cmd.Context(), "DELETE", "hosts/"+args[1], nil, nil)
	}}
}

func newFleetServeCmd() *cobra.Command {
	var addr string
	var interval, timeout time.Duration
	c := &cobra.Command{Use: "serve", Short: "Keep this host's release current and answer local applications with it", Long: `Serve the active release on loopback as an OpenAI-compatible endpoint
(/v1/chat/completions and /v1/models), and check for updates while it runs.

Applications use http://<addr>/v1 as their base URL and the key printed by
nexus fleet key. A new release is tested with the loaded one unloaded;
requests during that test get 503 with Retry-After. The answer comes from the
release's own system prompt, sampling settings and tools.`, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if timeout < time.Second || timeout > time.Hour || interval < 5*time.Second {
			return errors.New("timeout must be 1s-1h and interval at least 5s")
		}
		s, err := store.Open()
		if err != nil {
			return err
		}
		e, err := fleet.LoadEnrollment(s.Root)
		if err != nil {
			return errors.New("enroll this host with nexus fleet join first")
		}
		client, err := fleet.NewClient(e.Repository, e.Token)
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		logf := func(format string, args ...any) { fmt.Fprintf(cmd.ErrOrStderr(), format+"\n", args...) }
		return fleet.Serve(ctx, s.Root, fleet.ServeOptions{Addr: addr, Interval: interval, Timeout: timeout, Control: client, Logf: logf})
	}}
	c.Flags().StringVar(&addr, "addr", "127.0.0.1:7720", "listen address (loopback only)")
	c.Flags().DurationVar(&interval, "interval", 30*time.Second, "how often to check for an update")
	c.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "maximum time to download and test a release, including every candidate model")
	return c
}

func newFleetKeyCmd() *cobra.Command {
	return &cobra.Command{Use: "key", Short: "Print the API key local applications use with nexus fleet serve", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := store.Open()
		if err != nil {
			return err
		}
		if _, err = fleet.LoadEnrollment(s.Root); err != nil {
			return errors.New("enroll this host with nexus fleet join first")
		}
		key, err := fleet.APIKey(s.Root)
		if err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), key)
		return nil
	}}
}

func newFleetRecordCmd() *cobra.Command {
	var out string
	c := &cobra.Command{Use: "record <registry/org> <release-id>", Short: "Download a release's signed host results and verify them", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := fleetOrgClient(args[0])
		if err != nil {
			return err
		}
		var rec fleet.Record
		if err = c.Admin(cmd.Context(), "GET", "releases/"+args[1]+"/record", nil, &rec); err != nil {
			return err
		}
		if out != "" {
			b, err := json.MarshalIndent(rec, "", "  ")
			if err != nil {
				return err
			}
			if err = os.WriteFile(out, append(b, '\n'), 0o600); err != nil {
				return err
			}
		}
		return printRecord(cmd, rec)
	}}
	c.Flags().StringVarP(&out, "output", "o", "", "also save the record to this file, for nexus fleet verify")
	return c
}

func newFleetVerifyCmd() *cobra.Command {
	return &cobra.Command{Use: "verify <record.json>", Short: "Verify a saved release record offline", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		b, err := os.ReadFile(args[0])
		if err != nil {
			return err
		}
		var rec fleet.Record
		if err = json.Unmarshal(b, &rec); err != nil {
			return errors.New("not a fleet release record")
		}
		return printRecord(cmd, rec)
	}}
}

// printRecord shows each host's verdict and fails unless every report is
// signed and valid.
func printRecord(cmd *cobra.Command, rec fleet.Record) error {
	w := cmd.OutOrStdout()
	r := rec.Release
	fmt.Fprintf(w, "Release %s\n  %s %s\n  artifact %s\n  runtime  %s\n\n", r.ID, r.Repository, r.Channel, r.Digest, r.RuntimeID)
	checks := rec.Verify()
	bad := 0
	for _, c := range checks {
		verdict := "verified"
		if !c.Valid {
			verdict, bad = "NOT VERIFIED: "+c.Problem, bad+1
		}
		fmt.Fprintf(w, "  %-20s %s\n", c.HostName, verdict)
		if c.Statement != nil {
			passed := 0
			if c.Statement.Suite != nil {
				for _, k := range c.Statement.Suite.Cases {
					if k.Passed {
						passed++
					}
				}
			}
			if c.Statement.Code == fleet.CodeHardware {
				fmt.Fprintf(w, "  %-20s skipped · no candidate model fits this host's memory · signed %s\n", "", c.Statement.Time)
			} else {
				fmt.Fprintf(w, "  %-20s %s · %d/%d tests · signed %s\n", "", c.Statement.Status, c.Statement.Passed, c.Statement.Total, c.Statement.Time)
			}
			if c.Statement.Suite != nil {
				fmt.Fprintf(w, "  %-20s suite %s (%d/%d cases)\n", "", c.Statement.Suite.Digest, passed, len(c.Statement.Suite.Cases))
			}
			if sel := c.Statement.Selection; sel != nil {
				printSelection(w, sel)
			}
		}
		if c.Fingerprint != "" {
			fmt.Fprintf(w, "  %-20s key %s\n", "", c.Fingerprint)
		}
	}
	if len(checks) == 0 {
		fmt.Fprintln(w, "  no host has reported on this release")
	}
	fmt.Fprintln(w, "\nCompare each key with `nexus fleet status` on that host to confirm it is the host's own.")
	if bad > 0 {
		return fmt.Errorf("%d of %d report(s) could not be verified", bad, len(checks))
	}
	return nil
}

// printSelection shows how a host chose among a release's candidate models.
func printSelection(w io.Writer, sel *fleet.Selection) {
	chosen := sel.Model
	if chosen == "" {
		chosen = "none selected"
	}
	fmt.Fprintf(w, "  %-20s model %s (%s)\n", "", chosen, sel.Strategy)
	for _, c := range sel.Candidates {
		note := c.Status
		if c.Reason != "" {
			note += ": " + c.Reason
		}
		score, speed := "", ""
		if c.Total > 0 {
			score = fmt.Sprintf("%d/%d", c.Passed, c.Total)
		}
		if c.TokPerSec > 0 {
			speed = fmt.Sprintf("%.1f tok/s", c.TokPerSec)
		}
		fmt.Fprintf(w, "  %-20s   %-32s %7d MB  %5s  %11s  %s\n", "", c.Source, c.SizeMB, score, speed, note)
	}
}
