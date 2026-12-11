package runtime

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/partite-ai/particles/internal/runtimeindex"
)

// DefaultRuntimeIndexURL is where the runtime index is published: a
// release of this repository holding the index, its signatures
// (index.json.sig) and the runtime archives it lists.
const DefaultRuntimeIndexURL = "https://github.com/partite-ai/particles/releases/download/runtimes/index.json"

// maxIndexSize bounds the index and signature downloads.
const maxIndexSize = 4 << 20

// Installer installs runtime builds from the signed runtime index into
// a runtimes directory (see [Config.RuntimesDir]). Nothing is installed
// except by an Installer: a host never downloads a runtime on its own.
//
// The index is trusted only when signed by a key the binary trusts
// (see runtime_keys.go): both halves of a hybrid ML-DSA-65 + Ed25519
// signature must verify. An archive is trusted through its sha256 in
// the index. An index older (lower serial) than one already accepted
// in Dir is refused, so a replayed old index can't hide a newer build.
type Installer struct {
	// Dir is the runtimes directory.
	Dir string
	// IndexURL is the index; empty is [DefaultRuntimeIndexURL]. Its
	// signatures are at IndexURL + ".sig". An entry's URL may be
	// relative to it.
	IndexURL string
	// Client fetches the index and archives; nil is http.DefaultClient.
	Client *http.Client
	// Keys overrides the keys trusted to sign the index (for tests and
	// private indexes); nil trusts the binary's own.
	Keys []string
}

// RuntimeIndexEntry is a runtime build the index offers.
type RuntimeIndexEntry struct {
	RuntimeBuild
	URL    string
	SHA256 string
	Size   int64
}

// Index fetches and verifies the runtime index, and returns the builds
// it lists for this host's API, newest first per kind.
func (in *Installer) Index(ctx context.Context) ([]RuntimeIndexEntry, error) {
	keys, err := in.trustedKeys()
	if err != nil {
		return nil, err
	}
	indexURL := in.indexURL()
	body, err := in.fetchSmall(ctx, indexURL)
	if err != nil {
		return nil, err
	}
	sigs, err := in.fetchSmall(ctx, indexURL+".sig")
	if err != nil {
		return nil, err
	}
	if err := runtimeindex.Verify(body, sigs, keys); err != nil {
		return nil, fmt.Errorf("runtime index %s: %w", indexURL, err)
	}
	ix, err := runtimeindex.Parse(body)
	if err != nil {
		return nil, err
	}
	if err := in.checkSerial(ix.Serial); err != nil {
		return nil, err
	}
	base, err := url.Parse(indexURL)
	if err != nil {
		return nil, err
	}
	var out []RuntimeIndexEntry
	for _, e := range ix.Runtimes {
		b := RuntimeBuild{Kind: RuntimeKind(e.Kind), Version: e.Version, Build: e.Build, HostAPI: e.HostAPI}
		if e.HostAPI != RuntimeHostAPI || b.Kind == RuntimeWasm || b.Spec().validate() != nil {
			continue // for another host, or a runtime this one doesn't know
		}
		u, err := base.Parse(e.URL)
		if err != nil {
			return nil, fmt.Errorf("runtime index: %s: url: %w", b, err)
		}
		out = append(out, RuntimeIndexEntry{RuntimeBuild: b, URL: u.String(), SHA256: strings.ToLower(e.SHA256), Size: e.Size})
	}
	sortNewestFirst(out)
	return out, nil
}

func sortNewestFirst(es []RuntimeIndexEntry) {
	slices.SortStableFunc(es, func(a, b RuntimeIndexEntry) int {
		switch {
		case a.Kind != b.Kind:
			return strings.Compare(string(a.Kind), string(b.Kind))
		case a.newer(b.RuntimeBuild):
			return -1
		case b.newer(a.RuntimeBuild):
			return 1
		}
		return 0
	})
}

// InstallResult is what Install did.
type InstallResult struct {
	Build RuntimeBuild
	// Installed is set when the build was downloaded; otherwise the
	// newest build was already available locally.
	Installed bool
}

// Install installs the newest build of the runtime spec names — for
// "python", of the newest Python version the index has; for
// "python/3.14", of 3.14 — unless it's available locally already.
func (in *Installer) Install(ctx context.Context, spec RuntimeSpec) (InstallResult, error) {
	if err := spec.validate(); err != nil {
		return InstallResult{}, err
	}
	if spec.Kind() == RuntimeWasm {
		return InstallResult{}, errors.New("a wasm particle brings its own runtime")
	}
	entries, err := in.Index(ctx)
	if err != nil {
		return InstallResult{}, err
	}
	return in.install(ctx, entries, spec)
}

// Update installs the newest build of each runtime version available
// locally (embedded or installed) that the index has a newer build of,
// and reports the rest as up to date. With specs, it updates only the
// local versions they name: "python" for every Python version,
// "python/3.15" for 3.15. A spec naming no local version is an error:
// Update never adds a version (see [Installer.Install]).
func (in *Installer) Update(ctx context.Context, specs ...RuntimeSpec) ([]InstallResult, error) {
	for _, spec := range specs {
		if err := spec.validate(); err != nil {
			return nil, err
		}
	}
	local, err := LocalRuntimes(in.Dir)
	if err != nil {
		return nil, err
	}
	// The local versions to update, newest build of each (local is
	// newest first).
	var versions []RuntimeBuild
	seen := map[RuntimeSpec]bool{}
	matched := make([]bool, len(specs))
	for _, b := range local {
		if seen[b.Spec()] {
			continue
		}
		want := len(specs) == 0
		for i, spec := range specs {
			if b.Kind == spec.Kind() && (spec.Version() == "" || compareVersions(b.Version, spec.Version()) == 0) {
				want, matched[i] = true, true
			}
		}
		if want {
			seen[b.Spec()] = true
			versions = append(versions, b)
		}
	}
	for i, ok := range matched {
		if !ok {
			return nil, &RuntimeUnavailableError{Spec: specs[i]}
		}
	}

	entries, err := in.Index(ctx)
	if err != nil {
		return nil, err
	}
	var out []InstallResult
	for _, b := range versions {
		r, err := in.install(ctx, entries, b.Spec())
		var unavailable *RuntimeUnavailableError
		if errors.As(err, &unavailable) {
			r, err = InstallResult{Build: b}, nil // not in the index: nothing newer
		}
		if err != nil {
			return out, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (in *Installer) install(ctx context.Context, entries []RuntimeIndexEntry, spec RuntimeSpec) (InstallResult, error) {
	var entry *RuntimeIndexEntry
	for i, e := range entries { // newest first
		if e.Kind == spec.Kind() && (spec.Version() == "" || compareVersions(e.Version, spec.Version()) == 0) {
			entry = &entries[i]
			break
		}
	}
	if entry == nil {
		return InstallResult{}, &RuntimeUnavailableError{Spec: spec, Index: true}
	}
	local, err := LocalRuntimes(in.Dir)
	if err != nil {
		return InstallResult{}, err
	}
	if have, err := SelectRuntime(local, entry.Spec()); err == nil && !entry.newer(have) {
		return InstallResult{Build: have}, nil
	}
	b, err := in.download(ctx, *entry)
	if err != nil {
		return InstallResult{}, err
	}
	in.removeSuperseded(b)
	return InstallResult{Build: b, Installed: true}, nil
}

// download fetches e's archive into Dir, checking its size and sha256
// against the index and its runtime.json against the entry.
func (in *Installer) download(ctx context.Context, e RuntimeIndexEntry) (RuntimeBuild, error) {
	if err := os.MkdirAll(in.Dir, 0o755); err != nil {
		return RuntimeBuild{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.URL, nil)
	if err != nil {
		return RuntimeBuild{}, err
	}
	resp, err := in.client().Do(req)
	if err != nil {
		return RuntimeBuild{}, fmt.Errorf("download %s: %w", e.RuntimeBuild, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return RuntimeBuild{}, fmt.Errorf("download %s: %s: %s", e.RuntimeBuild, e.URL, resp.Status)
	}
	tmp, err := os.CreateTemp(in.Dir, ".download-*")
	if err != nil {
		return RuntimeBuild{}, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, e.Size+1))
	if err != nil {
		return RuntimeBuild{}, fmt.Errorf("download %s: %w", e.RuntimeBuild, err)
	}
	if n != e.Size {
		return RuntimeBuild{}, fmt.Errorf("download %s: got %d bytes, the index says %d", e.RuntimeBuild, n, e.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != e.SHA256 {
		return RuntimeBuild{}, fmt.Errorf("download %s: sha256 %s, the index says %s", e.RuntimeBuild, got, e.SHA256)
	}
	if err := tmp.Close(); err != nil {
		return RuntimeBuild{}, err
	}
	b := e.RuntimeBuild
	b.Path = filepath.Join(in.Dir, RuntimeArchiveName(b))
	// The archive must hold the build the index says it does.
	z, err := zip.OpenReader(tmp.Name())
	if err != nil {
		return RuntimeBuild{}, fmt.Errorf("download %s: %w", e.RuntimeBuild, err)
	}
	got, err := readRuntimeJSON(z, "runtime.json")
	z.Close()
	if err != nil {
		return RuntimeBuild{}, fmt.Errorf("download %s: %w", e.RuntimeBuild, err)
	}
	if got.Kind != b.Kind || got.Version != b.Version || got.Build != b.Build || got.HostAPI != b.HostAPI {
		return RuntimeBuild{}, fmt.Errorf("download %s: the archive holds %s", e.RuntimeBuild, got)
	}
	if err := os.Rename(tmp.Name(), b.Path); err != nil {
		return RuntimeBuild{}, err
	}
	return b, nil
}

// removeSuperseded deletes installed builds of b's version older than
// b: the newest build is always the one used. Best effort — a process
// may still have one open.
func (in *Installer) removeSuperseded(b RuntimeBuild) {
	installed, _ := InstalledRuntimes(in.Dir)
	for _, old := range installed {
		if old.Kind == b.Kind && old.Version == b.Version && old.HostAPI == b.HostAPI && b.newer(old) {
			_ = os.Remove(old.Path)
		}
	}
}

// indexSerialFile records the serial of the newest index accepted.
const indexSerialFile = "index-serial"

func (in *Installer) checkSerial(serial uint64) error {
	path := filepath.Join(in.Dir, indexSerialFile)
	if b, err := os.ReadFile(path); err == nil {
		last, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
		if err == nil && serial < last {
			return fmt.Errorf("runtime index: serial %d is older than %d, already seen: refusing a rolled-back index", serial, last)
		}
		if err == nil && serial == last {
			return nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(in.Dir, 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatUint(serial, 10)+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (in *Installer) trustedKeys() ([]*runtimeindex.PublicKey, error) {
	src := in.Keys
	if src == nil {
		src = trustedRuntimeIndexKeys
	}
	if len(src) == 0 {
		return nil, errors.New("this binary trusts no runtime index signing key, so it can't install runtimes (see runtime/runtime_keys.go)")
	}
	var keys []*runtimeindex.PublicKey
	for _, s := range src {
		k, err := runtimeindex.ParsePublicKey(s)
		if err != nil {
			return nil, fmt.Errorf("runtime index key: %w", err)
		}
		keys = append(keys, k)
	}
	return keys, nil
}

func (in *Installer) indexURL() string {
	if in.IndexURL != "" {
		return in.IndexURL
	}
	return DefaultRuntimeIndexURL
}

func (in *Installer) client() *http.Client {
	if in.Client != nil {
		return in.Client
	}
	return http.DefaultClient
}

func (in *Installer) fetchSmall(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := in.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", u, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: %s", u, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxIndexSize+1))
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", u, err)
	}
	if len(b) > maxIndexSize {
		return nil, fmt.Errorf("fetch %s: larger than %d bytes", u, maxIndexSize)
	}
	return b, nil
}
