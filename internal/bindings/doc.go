// Package bindings holds the Go bindings gotime's witgen generates from
// particle's WIT: the host capabilities particles import
// (particle:host/*, wasi:logging), the runtime contract they export
// (particle:runtime/*), and the build-time components' exports
// (particle:build/*). Each interface is a package under this directory,
// at its WIT name.
//
// To regenerate after a WIT change, run `go generate ./internal/bindings/`.
package bindings

//go:generate go run github.com/mpoindexter/gotime/cmd/witgen -wit ../host/wit -out . -pkg github.com/partite-ai/particles/internal/bindings
//go:generate go run github.com/mpoindexter/gotime/cmd/witgen -wit ../../wit/runtime.wit -out . -pkg github.com/partite-ai/particles/internal/bindings
//go:generate go run github.com/mpoindexter/gotime/cmd/witgen -wit ../../components/deno-npm/wit/world.wit -out . -pkg github.com/partite-ai/particles/internal/bindings
//go:generate go run github.com/mpoindexter/gotime/cmd/witgen -wit ../../components/pip-resolve/wit/world.wit -out . -pkg github.com/partite-ai/particles/internal/bindings
//go:generate go run github.com/mpoindexter/gotime/cmd/witgen -wit ../../components/typecheck/wit/typecheck.wit -out . -pkg github.com/partite-ai/particles/internal/bindings
