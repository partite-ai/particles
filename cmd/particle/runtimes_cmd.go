package main

import (
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/partite-ai/particles/runtime"
)

func newRuntimeCmd() *cobra.Command {
	var indexURL string
	cmd := &cobra.Command{
		Use:   "runtime",
		Short: "List, install and update language runtimes",
		Long: `Particles run on language runtimes: Python (CPython) and JS (QuickJS).
particle has the newest of each built in. Other versions, and newer
builds of a version (with fixes), are installed from the signed runtime
index; a newer build installed takes precedence over the built-in one.

Runtimes are installed in ` + "`" + `<user config dir>/particle/runtimes` + "`" + `, or
$PARTICLE_RUNTIMES_DIR.`,
	}
	cmd.PersistentFlags().StringVar(&indexURL, "index", "", "Runtime index URL (default "+runtime.DefaultRuntimeIndexURL+")")
	_ = cmd.PersistentFlags().MarkHidden("index")
	installer := func() *runtime.Installer {
		return &runtime.Installer{Dir: runtimesDir(), IndexURL: indexURL}
	}

	var available bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List the runtimes available locally (or, with --available, in the index)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			defer w.Flush()
			if available {
				entries, err := installer().Index(cmd.Context())
				if err != nil {
					return err
				}
				fmt.Fprintln(w, "RUNTIME\tBUILD\tSIZE")
				for _, e := range entries {
					fmt.Fprintf(w, "%s\t%d\t%.1f MB\n", e.Spec(), e.Build, float64(e.Size)/1e6)
				}
				return nil
			}
			builds, err := runtime.LocalRuntimes(runtimesDir())
			if err != nil {
				return err
			}
			fmt.Fprintln(w, "RUNTIME\tBUILD\tSOURCE\tDEFAULT")
			defaults := map[runtime.RuntimeKind]bool{}
			for _, b := range builds { // newest first
				source := "built in"
				if !b.Embedded {
					source = b.Path
				}
				def := ""
				if !defaults[b.Kind] {
					defaults[b.Kind] = true
					def = "*"
				}
				fmt.Fprintf(w, "%s\t%d\t%s\t%s\n", b.Spec(), b.Build, source, def)
			}
			return nil
		},
	}
	list.Flags().BoolVar(&available, "available", false, "List the runtimes the index offers")

	install := &cobra.Command{
		Use:   "install <runtime>...",
		Short: "Install a runtime, as python/3.14 (the newest build of that version), or python (the newest version)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			in := installer()
			for _, a := range args {
				spec, err := runtime.ParseRuntimeSpec(a)
				if err != nil {
					return err
				}
				r, err := in.Install(cmd.Context(), spec)
				if err != nil {
					return err
				}
				reportInstall(cmd, r)
			}
			return nil
		},
	}

	update := &cobra.Command{
		Use:   "update [runtime]...",
		Short: "Install the newest builds of the runtime versions you have (all, or those named: python, python/3.15)",
		Long: `Check the runtime index for newer builds of the runtime versions you
have, built in or installed, and install them. With no arguments, every
version; with python, every Python version; with python/3.15, just 3.15.

update never adds a version: install one with ` + "`particle runtime install`" + `.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var specs []runtime.RuntimeSpec
			for _, a := range args {
				spec, err := runtime.ParseRuntimeSpec(a)
				if err != nil {
					return err
				}
				specs = append(specs, spec)
			}
			results, err := installer().Update(cmd.Context(), specs...)
			for _, r := range results {
				reportInstall(cmd, r)
			}
			return err
		},
	}

	cmd.AddCommand(list, install, update)
	return cmd
}

func reportInstall(cmd *cobra.Command, r runtime.InstallResult) {
	switch {
	case r.Installed:
		fmt.Fprintf(cmd.OutOrStdout(), "installed %s\n", r.Build)
	case r.Build.Embedded:
		fmt.Fprintf(cmd.OutOrStdout(), "%s is up to date (built in)\n", r.Build)
	default:
		fmt.Fprintf(cmd.OutOrStdout(), "%s is up to date\n", r.Build)
	}
}
