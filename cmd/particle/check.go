package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/partite-ai/particles/internal/build"
)

func newCheckCmd() *cobra.Command {
	var (
		component   string
		runtimeSpec string
		verbose     bool
	)
	cmd := &cobra.Command{
		Use:   "check",
		Short: "Check that a particle builds, without registering it",
		Long: `Check the particle in the current directory.

Runs every step of ` + "`particle build`" + ` — dependency resolution,
type-check (TypeScript), bundling, and manifest validation — then
stops. Nothing is registered, no archive is written, and the state DB
is never opened.

It never prompts: permissions are not approved and credentials are not
set up, so it is safe to run from CI or an agent without a terminal.
Exits non-zero when the particle doesn't build.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCheck(cmd, component, runtimeSpec, verbose)
		},
	}
	cmd.Flags().StringVar(&component, "component", "", "Check an already-built wasi:p2 component (.wasm) instead of source")
	cmd.Flags().StringVar(&runtimeSpec, "runtime", "", "Check against this language runtime, as python/3.14 (default: the newest available)")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Emit a timestamped log line per phase event instead of the spinner UI")
	return cmd
}

func runCheck(cmd *cobra.Command, component, runtimeSpec string, verbose bool) error {
	res, err := buildCWD(cmd, build.Options{Component: component, Runtime: runtimeSpec}, verbose)
	if err != nil {
		return err
	}
	name, version, err := manifestNameVersion(res.Particle)
	if err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "ok %s@%s\n", name, version)
	return nil
}
