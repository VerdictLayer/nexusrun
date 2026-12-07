// Command nexus is the NexusRun CLI: build, run, and share portable AI units.
package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

// Version is stamped at build time via -ldflags.
var (
	Version = "dev"
	Commit  = "none"
)

// binName is the single place the CLI's name appears, so rebranding the
// project is a one-line change.
const binName = "nexus"

func main() {
	configureDocs()
	if err := newRootCmd().Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", binName, err)
		os.Exit(1)
	}
}

// newRootCmd assembles the command tree. It is separate from main so a
// test can build it: cobra panics on a duplicated flag shorthand, which
// would otherwise be a crash on every invocation rather than a test failure.
func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   binName,
		Short: "Portable AI units — build once, run on any hardware",
		Long: `NexusRun packages an AI agent — its models, tools, prompts, and config —
into a portable OCI artifact that runs on laptops, servers, and edge devices
without containers, and picks the fastest accelerator available on each host.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       fmt.Sprintf("%s (%s)", Version, Commit),
	}

	root.AddCommand(
		newInitCmd(),
		newInstallCmd(),
		newHubCmd(),
		newDocsCmd(),
		newRuntimeCmd(),
		newBundleCmd(),
		newBuildCmd(),
		newRunCmd(),
		newComposeCmd(),
		newListCmd(),
		newInspectCmd(),
		newLoginCmd(),
		newLogoutCmd(),
		newWhoamiCmd(),
		newUsageCmd(),
		newFleetCmd(),
		newStudioCmd(),
		newPushCmd(),
		newPullCmd(),
		newExportCmd(),
		newImportCmd(),
		newBenchCmd(),
		newEvalCmd(),
		newDoctorCmd(),
		newModelsCmd(),
		newLogsCmd(),
		newServeCmd(),
		newSecretCmd(),
		newSessionCmd(),
		newCheckpointCmd(),
		newToolsCmd(),
		newSandboxExecCmd(),
		newDocsExtractChildCmd(),
	)
	return root
}
