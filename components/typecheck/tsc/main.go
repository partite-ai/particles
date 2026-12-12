// particle's tsc: TypeScript's command-line compiler, without the
// language server (--lsp) and API (--api) modes TypeScript's own wasm
// build also carries. Particle's build only runs `tsc -p`, and leaving
// the server out drops about a third of the compiled code.
//
// The Makefile's typecheck target builds this file in place of
// cmd/tsc/main.go in TypeScript's source, beside that directory's
// system files (sys.go, platform*.go, isprocessalive*.go), with
// `-tags particle_tsc`: the tag keeps this repo's own `go build ./...`
// from compiling it, as its imports exist only in TypeScript's tree.
//
// Adapted from cmd/tsc/main.go in TypeScript 7.1
// (github.com/microsoft/TypeScript, tsc module), Copyright (c)
// Microsoft Corporation, Apache-2.0. Changed: the --lsp and --api
// modes are removed.

//go:build particle_tsc

package main

import (
	"context"
	"os"
	"syscall"

	"github.com/microsoft/TypeScript/tsc/internal/core"
	"github.com/microsoft/TypeScript/tsc/internal/execute"
	"github.com/microsoft/TypeScript/tsc/internal/osutil"
	"github.com/microsoft/TypeScript/tsc/internal/pprof"
)

func main() {
	os.Exit(runMain())
}

func runMain() int {
	core.ApplyDebugStackLimit()
	return runWithSignals(run)
}

// The first signal requests cancellation and waits for the command's cleanup,
// including profile flushing. A second signal terminates without waiting.
func runWithSignals(run func(context.Context) int) int {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signals := make(chan os.Signal, 2)
	stopSignals := notifySignals(signals, syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	done := make(chan int, 1)
	go func() {
		done <- run(ctx)
	}()

	var interrupted os.Signal
	for {
		select {
		case sig := <-signals:
			if interrupted != nil {
				osutil.ExitWithSignal(sig)
			}
			interrupted = sig
			cancel()
		case status := <-done:
			cancel()
			stopSignals()
			if interrupted == nil {
				// Account for a signal queued as the command finished.
				select {
				case sig := <-signals:
					interrupted = sig
				default:
					return status
				}
			}
			osutil.ExitWithSignal(interrupted)
			return status
		}
	}
}

func run(ctx context.Context) int {
	args := osutil.Args()[1:]
	pprof.DisableMemProfiling()
	result := execute.CommandLine(ctx, newSystem(), args, nil)
	return int(result.Status)
}
