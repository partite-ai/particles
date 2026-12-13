package runtime

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/partite-ai/particles/internal/runtimeindex"
)

func TestParseRuntimeSpec(t *testing.T) {
	for _, tc := range []struct {
		in, kind, version string
		bad               bool
	}{
		{in: "python", kind: "python"},
		{in: "python/3.14", kind: "python", version: "3.14"},
		{in: "js", kind: "js"},
		{in: "js/1", kind: "js", version: "1"},
		{in: "wasm", kind: "wasm"},
		{in: "wasm/1", bad: true},
		{in: "python/", bad: true},
		{in: "python/3.x", bad: true},
		{in: "python/3..14", bad: true},
		{in: "ruby", bad: true},
		{in: "", bad: true},
	} {
		spec, err := ParseRuntimeSpec(tc.in)
		if tc.bad {
			if err == nil {
				t.Errorf("ParseRuntimeSpec(%q) = %q, want an error", tc.in, spec)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseRuntimeSpec(%q): %v", tc.in, err)
			continue
		}
		if string(spec.Kind()) != tc.kind || spec.Version() != tc.version {
			t.Errorf("ParseRuntimeSpec(%q) = kind %q version %q", tc.in, spec.Kind(), spec.Version())
		}
	}
}

func TestManifestRuntimeSpec(t *testing.T) {
	m := Manifest{}
	if m.ResolvedRuntimeSpec() != "js" || m.ResolvedRuntime() != RuntimeJS {
		t.Errorf("empty runtime resolves to %q", m.ResolvedRuntimeSpec())
	}
	m.Runtime = "python/3.14"
	if m.ResolvedRuntime() != RuntimePython || m.ResolvedRuntimeSpec().Version() != "3.14" {
		t.Errorf("python/3.14 resolves to %q", m.ResolvedRuntimeSpec())
	}
}

func TestSelectRuntime(t *testing.T) {
	py := func(v string, build int, embedded bool) RuntimeBuild {
		b := RuntimeBuild{Kind: RuntimePython, Version: v, Build: build, HostAPI: RuntimeHostAPI, Embedded: embedded}
		if !embedded {
			b.Path = fmt.Sprintf("python-%s-b%d", v, build)
		}
		return b
	}
	embedded := py("3.15", 1, true)
	for _, tc := range []struct {
		name   string
		builds []RuntimeBuild
		spec   RuntimeSpec
		want   RuntimeBuild
	}{
		{"embedded only", []RuntimeBuild{embedded}, "python", embedded},
		{"newest version", []RuntimeBuild{py("3.14", 3, false), embedded}, "python", embedded},
		{"pinned older version", []RuntimeBuild{py("3.14", 3, false), embedded}, "python/3.14", py("3.14", 3, false)},
		{"newer build beats embedded", []RuntimeBuild{embedded, py("3.15", 2, false)}, "python", py("3.15", 2, false)},
		{"newer build beats embedded, pinned", []RuntimeBuild{embedded, py("3.15", 2, false)}, "python/3.15", py("3.15", 2, false)},
		{"same build: embedded", []RuntimeBuild{py("3.15", 1, false), embedded}, "python", embedded},
		{"newest build of the version", []RuntimeBuild{py("3.14", 1, false), py("3.14", 2, false)}, "python/3.14", py("3.14", 2, false)},
		{"numeric versions", []RuntimeBuild{py("3.9", 1, false), py("3.10", 1, false)}, "python", py("3.10", 1, false)},
		{"other host API ignored", []RuntimeBuild{embedded, {Kind: RuntimePython, Version: "3.16", Build: 1, HostAPI: RuntimeHostAPI + 1, Path: "x"}}, "python", embedded},
	} {
		got, err := SelectRuntime(tc.builds, tc.spec)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: got %s %q, want %s %q", tc.name, got, got.Path, tc.want, tc.want.Path)
		}
	}
	_, err := SelectRuntime([]RuntimeBuild{embedded}, "python/3.13")
	var unavailable *RuntimeUnavailableError
	if !errors.As(err, &unavailable) {
		t.Errorf("python/3.13: got %v, want a RuntimeUnavailableError", err)
	}
}

func TestEmbeddedRuntimes(t *testing.T) {
	builds, err := EmbeddedRuntimes()
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[RuntimeKind]bool{}
	for _, b := range builds {
		kinds[b.Kind] = true
		if b.HostAPI != RuntimeHostAPI {
			t.Errorf("embedded %s is for host API %d, want %d", b, b.HostAPI, RuntimeHostAPI)
		}
	}
	if !kinds[RuntimePython] || !kinds[RuntimeJS] {
		t.Errorf("embedded runtimes %v, want python and js", builds)
	}
}

// testArchive makes a runtime archive holding only runtime.json.
func testArchive(t *testing.T, b RuntimeBuild) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("runtime.json")
	if err != nil {
		t.Fatal(err)
	}
	json.NewEncoder(w).Encode(b)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// indexServer serves a signed index of archives.
type indexServer struct {
	t        *testing.T
	key      *runtimeindex.PrivateKey
	serial   uint64
	archives map[string][]byte
	entries  []runtimeindex.Entry
	*httptest.Server
}

func newIndexServer(t *testing.T) *indexServer {
	k, err := runtimeindex.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	s := &indexServer{t: t, key: k, serial: 1, archives: map[string][]byte{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *indexServer) add(b RuntimeBuild, archive []byte) {
	name := RuntimeArchiveName(b)
	s.archives["/"+name] = archive
	sum := sha256.Sum256(archive)
	s.entries = append(s.entries, runtimeindex.Entry{
		Kind: string(b.Kind), Version: b.Version, Build: b.Build, HostAPI: b.HostAPI,
		URL: name, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(archive)),
	})
}

func (s *indexServer) index() []byte {
	b, _ := json.Marshal(runtimeindex.Index{Serial: s.serial, Issued: time.Unix(int64(s.serial), 0).UTC(), Runtimes: s.entries})
	return b
}

func (s *indexServer) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/index.json":
		w.Write(s.index())
	case "/index.json.sig":
		sig, err := runtimeindex.Sign(s.index(), s.key)
		if err != nil {
			s.t.Error(err)
		}
		json.NewEncoder(w).Encode(runtimeindex.Signatures{Signatures: []runtimeindex.Signature{sig}})
	default:
		if a, ok := s.archives[r.URL.Path]; ok {
			w.Write(a)
			return
		}
		http.NotFound(w, r)
	}
}

func (s *indexServer) installer(dir string) *Installer {
	return &Installer{Dir: dir, IndexURL: s.URL + "/index.json", Keys: []string{s.key.Public().String()}}
}

func TestInstaller(t *testing.T) {
	ctx := context.Background()
	srv := newIndexServer(t)
	py314 := RuntimeBuild{Kind: RuntimePython, Version: "3.14", Build: 2, HostAPI: RuntimeHostAPI}
	srv.add(py314, testArchive(t, py314))
	future := RuntimeBuild{Kind: RuntimePython, Version: "3.99", Build: 1, HostAPI: RuntimeHostAPI + 1}
	srv.add(future, testArchive(t, future))
	dir := t.TempDir()
	in := srv.installer(dir)

	entries, err := in.Index(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].RuntimeBuild != py314 {
		t.Fatalf("index entries %v, want only %s (not the other host API's)", entries, py314)
	}

	r, err := in.Install(ctx, "python/3.14")
	if err != nil {
		t.Fatal(err)
	}
	if !r.Installed || r.Build.Path != filepath.Join(dir, RuntimeArchiveName(py314)) {
		t.Fatalf("Install = %+v", r)
	}
	got, err := SelectRuntime(mustLocal(t, dir), "python/3.14")
	if err != nil || got.Path != r.Build.Path {
		t.Fatalf("after install, python/3.14 selects %v, %v", got, err)
	}
	if r, err := in.Install(ctx, "python/3.14"); err != nil || r.Installed {
		t.Fatalf("second Install = %+v, %v; want already installed", r, err)
	}

	// A newer build replaces the old one, through Update.
	py314b3 := py314
	py314b3.Build = 3
	srv.add(py314b3, testArchive(t, py314b3))
	srv.serial++
	results, err := in.Update(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var updated bool
	for _, r := range results {
		updated = updated || (r.Installed && r.Build.Build == 3)
	}
	if !updated {
		t.Fatalf("Update = %+v, want build 3 installed", results)
	}
	if _, err := os.Stat(filepath.Join(dir, RuntimeArchiveName(py314))); !os.IsNotExist(err) {
		t.Errorf("superseded build 2 still installed: %v", err)
	}

	// Updating one version touches only it; the embedded version, which
	// the index lacks, is up to date.
	py314b4 := py314
	py314b4.Build = 4
	srv.add(py314b4, testArchive(t, py314b4))
	srv.serial++
	embedded, err := SelectRuntime(mustLocal(t, ""), "python")
	if err != nil {
		t.Fatal(err)
	}
	results, err = in.Update(ctx, RuntimeSpec("python/"+embedded.Version))
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Installed || results[0].Build != embedded {
		t.Errorf("Update(python/%s) = %+v, want only the embedded build, up to date", embedded.Version, results)
	}
	if got, _ := SelectRuntime(mustLocal(t, dir), "python/3.14"); got.Build != 3 {
		t.Errorf("updating python/%s changed python/3.14 to build %d", embedded.Version, got.Build)
	}
	results, err = in.Update(ctx, "python/3.14")
	if err != nil || len(results) != 1 || !results[0].Installed || results[0].Build.Build != 4 {
		t.Errorf("Update(python/3.14) = %+v, %v; want build 4 installed", results, err)
	}

	// Update never adds a version.
	_, err = in.Update(ctx, "python/3.13")
	var notInstalled *RuntimeUnavailableError
	if !errors.As(err, &notInstalled) || notInstalled.Index {
		t.Errorf("Update(python/3.13): got %v, want not installed", err)
	}

	// Asking the index for what it lacks.
	_, err = in.Install(ctx, "python/3.13")
	var unavailable *RuntimeUnavailableError
	if !errors.As(err, &unavailable) || !unavailable.Index {
		t.Errorf("python/3.13: got %v, want not in the index", err)
	}

	// A rolled-back index is refused.
	srv.serial = 1
	if _, err := in.Index(ctx); err == nil || !strings.Contains(err.Error(), "rolled-back") {
		t.Errorf("rolled-back index: got %v", err)
	}
}

func TestInstallerRejects(t *testing.T) {
	ctx := context.Background()
	b := RuntimeBuild{Kind: RuntimePython, Version: "3.14", Build: 1, HostAPI: RuntimeHostAPI}

	t.Run("untrusted key", func(t *testing.T) {
		srv := newIndexServer(t)
		srv.add(b, testArchive(t, b))
		other, _ := runtimeindex.GenerateKey()
		in := srv.installer(t.TempDir())
		in.Keys = []string{other.Public().String()}
		if _, err := in.Install(ctx, "python/3.14"); err == nil || !strings.Contains(err.Error(), "trusted") {
			t.Errorf("got %v, want an untrusted-signature error", err)
		}
	})
	t.Run("no keys", func(t *testing.T) {
		srv := newIndexServer(t)
		in := srv.installer(t.TempDir())
		in.Keys = []string{}
		if _, err := in.Index(ctx); err == nil {
			t.Error("an installer with no trusted keys fetched an index")
		}
	})
	t.Run("tampered archive", func(t *testing.T) {
		srv := newIndexServer(t)
		srv.add(b, testArchive(t, b))
		a := srv.archives["/"+RuntimeArchiveName(b)]
		a[len(a)-1] ^= 1
		dir := t.TempDir()
		if _, err := srv.installer(dir).Install(ctx, "python/3.14"); err == nil || !strings.Contains(err.Error(), "sha256") {
			t.Errorf("got %v, want a sha256 mismatch", err)
		}
		if installed, _ := InstalledRuntimes(dir); len(installed) != 0 {
			t.Errorf("installed %v anyway", installed)
		}
	})
	t.Run("archive of another build", func(t *testing.T) {
		srv := newIndexServer(t)
		other := b
		other.Build = 7
		srv.add(b, testArchive(t, other))
		if _, err := srv.installer(t.TempDir()).Install(ctx, "python/3.14"); err == nil || !strings.Contains(err.Error(), "holds") {
			t.Errorf("got %v, want an archive mismatch", err)
		}
	})
}

func mustLocal(t *testing.T, dir string) []RuntimeBuild {
	t.Helper()
	b, err := LocalRuntimes(dir)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTrustedRuntimeIndexKeys(t *testing.T) {
	for _, k := range TrustedRuntimeIndexKeys() {
		if _, err := runtimeindex.ParsePublicKey(k); err != nil {
			t.Errorf("trusted key %.40s…: %v", k, err)
		}
	}
}
