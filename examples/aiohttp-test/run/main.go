// run/main.go — drives the async wasi:http smoke test particle
// without going through the keyring-using CLI. Builds the
// Particlefile.py in the parent dir, instantiates it under the
// python runtime with ephemeral in-memory credential + kv stores
// (no keyring / dbus required), and calls the requested tool.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/mpoindexter/gotime"
	"github.com/partite-ai/particles/credentials"
	credmem "github.com/partite-ai/particles/credentials/memory"
	"github.com/partite-ai/particles/internal/build"
	kvmem "github.com/partite-ai/particles/kv/memory"
	"github.com/partite-ai/particles/runtime"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("FAIL: %v", err)
	}
}

func run() error {
	ctx := context.Background()

	srcDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	if _, err := os.Stat(filepath.Join(srcDir, "Particlefile.py")); err != nil {
		return fmt.Errorf("no Particlefile.py in %s", srcDir)
	}

	res, err := build.Build(ctx, build.Options{
		Source:      os.DirFS(srcDir),
		NoTypeCheck: true,
	})
	if err != nil {
		return fmt.Errorf("build: %w", err)
	}
	fmt.Println("build: ok")

	engine, err := gotime.NewEngine()
	if err != nil {
		return fmt.Errorf("engine: %w", err)
	}
	rt, err := runtime.New(runtime.Config{
		Engine:      engine,
		Credentials: credentials.NewManager(credentials.ManagerConfig{}),
	})
	if err != nil {
		return fmt.Errorf("runtime.New: %w", err)
	}
	defer rt.Close()

	credStore := credmem.New().Scoped("aiohttp-test")
	kvStore := kvmem.New().Scoped("aiohttp-test")
	p, err := rt.NewParticle(ctx, res.Particle, credStore, kvStore, nil)
	if err != nil {
		return fmt.Errorf("NewParticle: %w", err)
	}
	defer p.Close(ctx)

	tool := "one"
	args := `{}`
	if len(os.Args) >= 2 {
		tool = os.Args[1]
	}
	if len(os.Args) >= 3 {
		args = os.Args[2]
	}
	fmt.Printf("calling: %s %s\n", tool, args)
	out, err := p.CallTool(ctx, tool, []byte(args))
	if err != nil {
		return fmt.Errorf("CallTool %s: %w", tool, err)
	}
	fmt.Printf("%s: %s\n", tool, out)
	return nil
}
