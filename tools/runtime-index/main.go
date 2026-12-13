// runtime-index publishes language runtime builds: it packs them into
// archives, lists them in the runtime index, and signs the index.
//
//	runtime-index keygen -o KEYFILE
//	    Make a signing key. Writes the private key to KEYFILE (mode
//	    0600) and prints the public key, for runtime/runtime_keys.go.
//	runtime-index pack RUNTIME_DIR OUT_DIR
//	    Pack a runtime build directory (`make runtime-dir`) into
//	    OUT_DIR/<kind>-<version>-b<build>-api<n>.zip.
//	runtime-index add [-index index.json] [-url URL] ARCHIVE...
//	    Add archives to the index (replacing an entry for the same
//	    build), bump its serial and set its issue time. An entry's URL
//	    is the archive's file name, relative to the index, unless -url
//	    gives one (with one archive).
//	runtime-index sign [-index index.json] -key KEYFILE...
//	    Sign the index, writing index.json.sig. -key may repeat (to
//	    rotate keys); KEYFILE "-" or "env:NAME" reads the key from stdin
//	    or the environment variable NAME.
//	runtime-index verify [-index index.json] [-pub PUBLIC_KEY]...
//	    Check the signatures, as `particle runtime install` would:
//	    against the keys given, or else the keys particle trusts
//	    (runtime/runtime_keys.go).
//
// See RELEASING-RUNTIMES.md.
package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/partite-ai/particles/internal/runtimeindex"
	"github.com/partite-ai/particles/runtime"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "keygen":
		err = keygen(args)
	case "pack":
		err = pack(args)
	case "add":
		err = add(args)
	case "sign":
		err = sign(args)
	case "verify":
		err = verify(args)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "runtime-index:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: runtime-index keygen|pack|add|sign|verify ... (see tools/runtime-index/main.go)")
	os.Exit(2)
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func keygen(args []string) error {
	f := flag.NewFlagSet("keygen", flag.ExitOnError)
	out := f.String("o", "", "private key file to write")
	f.Parse(args)
	if *out == "" {
		return errors.New("keygen: -o KEYFILE is required")
	}
	k, err := runtimeindex.GenerateKey()
	if err != nil {
		return err
	}
	file, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(file, k.String()); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "wrote the private key to %s: keep it secret\n", *out)
	fmt.Println(k.Public().String())
	return nil
}

func pack(args []string) error {
	if len(args) != 2 {
		return errors.New("pack: want RUNTIME_DIR OUT_DIR")
	}
	src, outDir := args[0], args[1]
	data, err := os.ReadFile(filepath.Join(src, "runtime.json"))
	if err != nil {
		return err
	}
	var b runtime.RuntimeBuild
	if err := json.Unmarshal(data, &b); err != nil {
		return fmt.Errorf("%s/runtime.json: %w", src, err)
	}
	if b.Kind == "" || b.Version == "" || b.Build <= 0 || b.HostAPI <= 0 {
		return fmt.Errorf("%s/runtime.json: incomplete: %s", src, data)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	out := filepath.Join(outDir, runtime.RuntimeArchiveName(b))
	var files []string
	err = filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, p)
		files = append(files, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		return err
	}
	slices.Sort(files)
	tmp := out + ".tmp"
	file, err := os.Create(tmp)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	zw := zip.NewWriter(file)
	for _, name := range files {
		// Stored: the files are compressed already (zstd, zip). A fixed
		// time keeps the archive reproducible.
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Modified: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)})
		if err != nil {
			return err
		}
		in, err := os.Open(filepath.Join(src, filepath.FromSlash(name)))
		if err != nil {
			return err
		}
		_, err = io.Copy(w, in)
		in.Close()
		if err != nil {
			return err
		}
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, out); err != nil {
		return err
	}
	sum, size, err := hashFile(out)
	if err != nil {
		return err
	}
	fmt.Printf("%s\n  %s, %d bytes, sha256 %s\n", out, b, size, sum)
	return nil
}

func add(args []string) error {
	f := flag.NewFlagSet("add", flag.ExitOnError)
	indexPath := f.String("index", "index.json", "the index")
	u := f.String("url", "", "the archive's URL (default: its file name, relative to the index)")
	f.Parse(args)
	if f.NArg() == 0 || (*u != "" && f.NArg() != 1) {
		return errors.New("add: want ARCHIVE... (one, with -url)")
	}
	var ix runtimeindex.Index
	if data, err := os.ReadFile(*indexPath); err == nil {
		parsed, err := runtimeindex.Parse(data)
		if err != nil {
			return err
		}
		ix = *parsed
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, archive := range f.Args() {
		z, err := zip.OpenReader(archive)
		if err != nil {
			return err
		}
		data, err := fs.ReadFile(z, "runtime.json")
		z.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", archive, err)
		}
		var b runtime.RuntimeBuild
		if err := json.Unmarshal(data, &b); err != nil {
			return fmt.Errorf("%s: runtime.json: %w", archive, err)
		}
		sum, size, err := hashFile(archive)
		if err != nil {
			return err
		}
		e := runtimeindex.Entry{
			Kind: string(b.Kind), Version: b.Version, Build: b.Build, HostAPI: b.HostAPI,
			URL: filepath.Base(archive), SHA256: sum, Size: size,
		}
		if *u != "" {
			e.URL = *u
		}
		ix.Runtimes = slices.DeleteFunc(ix.Runtimes, func(o runtimeindex.Entry) bool {
			return o.Kind == e.Kind && o.Version == e.Version && o.Build == e.Build && o.HostAPI == e.HostAPI
		})
		ix.Runtimes = append(ix.Runtimes, e)
		fmt.Printf("added %s/%s build %d (host API %d): %s\n", e.Kind, e.Version, e.Build, e.HostAPI, e.URL)
	}
	ix.Serial++
	ix.Issued = time.Now().UTC().Truncate(time.Second)
	data, err := json.MarshalIndent(ix, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(*indexPath, append(data, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("%s: serial %d; sign it before publishing\n", *indexPath, ix.Serial)
	return nil
}

func sign(args []string) error {
	f := flag.NewFlagSet("sign", flag.ExitOnError)
	indexPath := f.String("index", "index.json", "the index")
	var keyFiles multi
	f.Var(&keyFiles, "key", "private key file, - for stdin, or env:NAME (repeatable)")
	f.Parse(args)
	if len(keyFiles) == 0 {
		return errors.New("sign: -key is required")
	}
	index, err := os.ReadFile(*indexPath)
	if err != nil {
		return err
	}
	if _, err := runtimeindex.Parse(index); err != nil {
		return err
	}
	var sigs runtimeindex.Signatures
	for _, kf := range keyFiles {
		s, err := readKey(kf)
		if err != nil {
			return err
		}
		k, err := runtimeindex.ParsePrivateKey(s)
		if err != nil {
			return err
		}
		sig, err := runtimeindex.Sign(index, k)
		if err != nil {
			return err
		}
		sigs.Signatures = append(sigs.Signatures, sig)
		fmt.Printf("signed with key %s\n", sig.KeyID)
	}
	data, err := json.MarshalIndent(sigs, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(*indexPath+".sig", append(data, '\n'), 0o644)
}

func readKey(src string) (string, error) {
	switch {
	case src == "-":
		b, err := io.ReadAll(os.Stdin)
		return string(b), err
	case strings.HasPrefix(src, "env:"):
		v := os.Getenv(strings.TrimPrefix(src, "env:"))
		if v == "" {
			return "", fmt.Errorf("%s is empty", src)
		}
		return v, nil
	}
	b, err := os.ReadFile(src)
	return string(b), err
}

func verify(args []string) error {
	f := flag.NewFlagSet("verify", flag.ExitOnError)
	indexPath := f.String("index", "index.json", "the index")
	var pubs multi
	f.Var(&pubs, "pub", "trusted public key (repeatable; default: the keys particle trusts)")
	f.Parse(args)
	if len(pubs) == 0 {
		pubs = runtime.TrustedRuntimeIndexKeys()
		if len(pubs) == 0 {
			return errors.New("verify: particle trusts no key yet (runtime/runtime_keys.go); pass -pub")
		}
	}
	var keys []*runtimeindex.PublicKey
	for _, p := range pubs {
		k, err := runtimeindex.ParsePublicKey(p)
		if err != nil {
			return err
		}
		keys = append(keys, k)
	}
	index, err := os.ReadFile(*indexPath)
	if err != nil {
		return err
	}
	sigs, err := os.ReadFile(*indexPath + ".sig")
	if err != nil {
		return err
	}
	if err := runtimeindex.Verify(index, sigs, keys); err != nil {
		return err
	}
	ix, err := runtimeindex.Parse(index)
	if err != nil {
		return err
	}
	fmt.Printf("ok: serial %d, issued %s, %d runtime builds\n", ix.Serial, ix.Issued.Format(time.RFC3339), len(ix.Runtimes))
	return nil
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}
