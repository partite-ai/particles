// Package wasip1 runs WASI preview 1 ("wasip1") command modules on
// watigo, whose own WASI (package watigo/wasi) is WASI 0.2 for
// components only.
//
// It exists for the TypeScript compiler (tsc.wasm, TypeScript 7's Go
// code built with GOOS=wasip1). The usual bridge, wasmtime's
// wasi_snapshot_preview1 adapter, can't wrap it: the adapter grows the
// module's memory for its own state, and the Go runtime assumes it owns
// every page past its heap, so the two corrupt each other.
//
// What it provides is what a sandboxed compiler needs and no more:
//
//   - one read-only filesystem, an fs.FS preopened at "/". Creating,
//     writing, renaming or removing files fails with EROFS.
//   - stdout and stderr to io.Writers, and an empty stdin.
//   - args, environment, clocks, random bytes, and poll_oneoff for
//     clock timeouts (what the Go scheduler sleeps on).
//
// There are no sockets and no symlinks.
package wasip1

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/partite-ai/watigo"
)

// Config is one run's WASI state.
type Config struct {
	Args   []string  // the program's name first
	Env    []string  // KEY=value
	FS     fs.FS     // preopened at "/", read-only; nil for none
	Stdout io.Writer // nil discards
	Stderr io.Writer // nil discards
}

// ExitError is a program's call to proc_exit, which ends the call
// that reached it.
type ExitError struct{ Code uint32 }

func (e *ExitError) Error() string { return fmt.Sprintf("wasip1: exit %d", e.Code) }

const module = "wasi_snapshot_preview1"

// errno values (WASI preview 1's `errno` enum).
const (
	errnoSuccess    = 0
	errnoBadf       = 8
	errnoExist      = 20
	errnoInval      = 28
	errnoIO         = 29
	errnoIsdir      = 31
	errnoNoent      = 44
	errnoNosys      = 52
	errnoNotdir     = 54
	errnoRofs       = 69
	errnoNotcapable = 76
)

// filetype values.
const (
	filetypeCharDevice = 2
	filetypeDirectory  = 3
	filetypeRegular    = 4
)

// path_open's oflags.
const (
	oflagCreat     = 1
	oflagDirectory = 2
	oflagExcl      = 4
	oflagTrunc     = 8
)

// fdflags that ask to write.
const fdflagAppend = 1

const rightsAll = ^uint64(0) >> 35 // every right preview 1 defines (29 bits)

const preopenFD = 3

type file struct {
	path    string // in the FS: "." for the root
	dir     bool
	data    []byte // a regular file's contents, read on open
	pos     int64
	entries []fs.DirEntry // a directory's, read on first fd_readdir
	listed  bool
}

type state struct {
	cfg     Config
	mem     *watigo.Memory
	files   map[uint32]*file
	nextFD  uint32
	started time.Time
}

var local = watigo.NewLocal(func(*watigo.Store) *state { return nil })

// Run instantiates m in a new store of e, whose WASI is cfg's, and
// runs its _start. It returns the exit code: the one passed to
// proc_exit, or 0 if _start returned. err is a trap or other failure,
// never a non-zero exit. opts are further options for the store (its
// limits, say); the store is closed before Run returns.
//
// l must hold this package's functions (Define).
func Run(ctx context.Context, e *watigo.Engine, l *watigo.Linker, m *watigo.Module, cfg Config, opts ...watigo.StoreOption) (int, error) {
	st := &state{cfg: cfg, files: map[uint32]*file{}, nextFD: preopenFD + 1, started: time.Now()}
	if cfg.FS != nil {
		st.files[preopenFD] = &file{path: ".", dir: true}
	}
	s := watigo.NewStore(e, append(opts, watigo.WithLocal(local, st))...)
	defer s.Close()
	inst, err := l.Instantiate(ctx, s, m)
	if err != nil {
		return 0, err
	}
	st.mem, err = inst.Memory("memory")
	if err != nil {
		return 0, fmt.Errorf("wasip1: module exports no memory: %w", err)
	}
	start, err := inst.Func("_start")
	if err != nil {
		return 0, fmt.Errorf("wasip1: module is not a command (no _start): %w", err)
	}
	err = start.Call(ctx, nil)
	var exit *ExitError
	switch {
	case errors.As(err, &exit):
		return int(exit.Code), nil
	case err != nil:
		return 0, err
	}
	return 0, nil
}

// Define defines every function this package provides in l, under
// wasi_snapshot_preview1. The definitions hold no state: each call
// finds its store's, which Run gives the store.
func Define(l *watigo.Linker) error {
	i32, i64 := watigo.I32, watigo.I64
	fn := func(params ...watigo.ValType) watigo.FuncType {
		return watigo.FuncType{Params: params, Results: []watigo.ValType{i32}}
	}
	defs := []struct {
		name string
		t    watigo.FuncType
		f    any
	}{
		{"args_get", fn(i32, i32), argsGet},
		{"args_sizes_get", fn(i32, i32), argsSizesGet},
		{"environ_get", fn(i32, i32), environGet},
		{"environ_sizes_get", fn(i32, i32), environSizesGet},
		{"clock_time_get", fn(i32, i64, i32), clockTimeGet},
		{"random_get", fn(i32, i32), randomGet},
		{"sched_yield", fn(), func() int32 { return errnoSuccess }},
		{"proc_exit", watigo.FuncType{Params: []watigo.ValType{i32}}, procExit},
		{"poll_oneoff", fn(i32, i32, i32, i32), pollOneoff},
		{"fd_write", fn(i32, i32, i32, i32), fdWrite},
		{"fd_read", fn(i32, i32, i32, i32), fdRead},
		{"fd_pread", fn(i32, i32, i32, i64, i32), fdPread},
		{"fd_close", fn(i32), fdClose},
		{"fd_readdir", fn(i32, i32, i32, i64, i32), fdReaddir},
		{"fd_filestat_get", fn(i32, i32), fdFilestatGet},
		{"fd_fdstat_get", fn(i32, i32), fdFdstatGet},
		{"fd_fdstat_set_flags", fn(i32, i32), func(*watigo.Caller, int32, int32) int32 { return errnoSuccess }},
		{"fd_prestat_get", fn(i32, i32), fdPrestatGet},
		{"fd_prestat_dir_name", fn(i32, i32, i32), fdPrestatDirName},
		{"path_open", fn(i32, i32, i32, i32, i32, i64, i64, i32, i32), pathOpen},
		{"path_filestat_get", fn(i32, i32, i32, i32, i32), pathFilestatGet},
		{"path_readlink", fn(i32, i32, i32, i32, i32, i32), func(*watigo.Caller, int32, int32, int32, int32, int32, int32) int32 { return errnoInval }},
		{"path_create_directory", fn(i32, i32, i32), func(*watigo.Caller, int32, int32, int32) int32 { return errnoRofs }},
		{"path_remove_directory", fn(i32, i32, i32), func(*watigo.Caller, int32, int32, int32) int32 { return errnoRofs }},
		{"path_unlink_file", fn(i32, i32, i32), func(*watigo.Caller, int32, int32, int32) int32 { return errnoRofs }},
		{"path_filestat_set_times", fn(i32, i32, i32, i32, i64, i64, i32), func(*watigo.Caller, int32, int32, int32, int32, int64, int64, int32) int32 { return errnoRofs }},
		{"sock_accept", fn(i32, i32, i32), func(*watigo.Caller, int32, int32, int32) int32 { return errnoNosys }},
	}
	for _, d := range defs {
		if err := l.DefineFunc(module, d.name, d.t, d.f); err != nil {
			return fmt.Errorf("wasip1: define %s: %w", d.name, err)
		}
	}
	return nil
}

// get returns the calling store's state. A store Run didn't make has
// none: its first WASI call traps.
func get(c *watigo.Caller) *state {
	st := local.Get(c.Store())
	if st == nil {
		panic("wasip1: store has no WASI state (not made by wasip1.Run)")
	}
	return st
}

// mem8 returns n bytes of memory at off, and ok false (EFAULT
// territory: we answer EINVAL) if they aren't all inside it.
func (st *state) mem8(off, n uint32) ([]byte, bool) {
	b := st.mem.Data()
	end := uint64(off) + uint64(n)
	if end > uint64(len(b)) {
		return nil, false
	}
	return b[off:end], true
}

func (st *state) putU32(off uint32, v uint32) bool {
	b, ok := st.mem8(off, 4)
	if ok {
		binary.LittleEndian.PutUint32(b, v)
	}
	return ok
}

func (st *state) putU64(off uint32, v uint64) bool {
	b, ok := st.mem8(off, 8)
	if ok {
		binary.LittleEndian.PutUint64(b, v)
	}
	return ok
}

func (st *state) str(off, n uint32) (string, bool) {
	b, ok := st.mem8(off, n)
	return string(b), ok
}

// ---- args and environment ----------------------------------------------

func putStrings(st *state, list []string, ptrs, buf uint32) int32 {
	for _, s := range list {
		if !st.putU32(ptrs, buf) {
			return errnoInval
		}
		b, ok := st.mem8(buf, uint32(len(s))+1)
		if !ok {
			return errnoInval
		}
		copy(b, s)
		b[len(s)] = 0
		ptrs += 4
		buf += uint32(len(s)) + 1
	}
	return errnoSuccess
}

func sizes(st *state, list []string, count, size uint32) int32 {
	n := 0
	for _, s := range list {
		n += len(s) + 1
	}
	if !st.putU32(count, uint32(len(list))) || !st.putU32(size, uint32(n)) {
		return errnoInval
	}
	return errnoSuccess
}

func argsGet(c *watigo.Caller, ptrs, buf uint32) int32 {
	st := get(c)
	return putStrings(st, st.cfg.Args, ptrs, buf)
}

func argsSizesGet(c *watigo.Caller, count, size uint32) int32 {
	st := get(c)
	return sizes(st, st.cfg.Args, count, size)
}

func environGet(c *watigo.Caller, ptrs, buf uint32) int32 {
	st := get(c)
	return putStrings(st, st.cfg.Env, ptrs, buf)
}

func environSizesGet(c *watigo.Caller, count, size uint32) int32 {
	st := get(c)
	return sizes(st, st.cfg.Env, count, size)
}

// ---- clocks, random, exit -------------------------------------------------

const (
	clockRealtime  = 0
	clockMonotonic = 1
)

func (st *state) now(id uint32) (uint64, bool) {
	switch id {
	case clockRealtime:
		return uint64(time.Now().UnixNano()), true
	case clockMonotonic:
		return uint64(time.Since(st.started).Nanoseconds()), true
	}
	return 0, false
}

func clockTimeGet(c *watigo.Caller, id uint32, _ int64, out uint32) int32 {
	st := get(c)
	t, ok := st.now(id)
	if !ok {
		return errnoInval
	}
	if !st.putU64(out, t) {
		return errnoInval
	}
	return errnoSuccess
}

func randomGet(c *watigo.Caller, buf, n uint32) int32 {
	b, ok := get(c).mem8(buf, n)
	if !ok {
		return errnoInval
	}
	if _, err := rand.Read(b); err != nil {
		return errnoIO
	}
	return errnoSuccess
}

func procExit(_ *watigo.Caller, code uint32) error {
	return &ExitError{Code: code}
}

// poll_oneoff: clock subscriptions sleep until the earliest deadline;
// fd subscriptions (only stdio could be asked for) are always ready.
func pollOneoff(ctx context.Context, c *watigo.Caller, in, out, n, nevents uint32) int32 {
	st := get(c)
	if n == 0 {
		return errnoInval
	}
	subs, ok := st.mem8(in, n*48)
	if !ok {
		return errnoInval
	}
	type sub struct {
		userdata uint64
		tag      uint8
		deadline time.Time
	}
	now := time.Now()
	var list []sub
	earliest := time.Time{}
	fdReady := false
	for i := uint32(0); i < n; i++ {
		s := subs[i*48 : i*48+48]
		e := sub{userdata: binary.LittleEndian.Uint64(s[0:]), tag: s[8]}
		switch e.tag {
		case 0: // clock
			id := binary.LittleEndian.Uint32(s[16:])
			timeout := binary.LittleEndian.Uint64(s[24:])
			flags := binary.LittleEndian.Uint16(s[40:])
			d := time.Duration(timeout)
			if flags&1 != 0 { // absolute
				t, ok := st.now(id)
				if !ok {
					return errnoInval
				}
				d = time.Duration(timeout) - time.Duration(t)
			}
			e.deadline = now.Add(max(d, 0))
			if earliest.IsZero() || e.deadline.Before(earliest) {
				earliest = e.deadline
			}
		default: // fd_read / fd_write
			fdReady = true
		}
		list = append(list, e)
	}
	if !fdReady && !earliest.IsZero() {
		if d := time.Until(earliest); d > 0 {
			t := time.NewTimer(d)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
			}
		}
	}
	now = time.Now()
	var count uint32
	for _, e := range list {
		if e.tag == 0 && e.deadline.After(now) {
			continue
		}
		ev, ok := st.mem8(out+count*32, 32)
		if !ok {
			return errnoInval
		}
		clear(ev)
		binary.LittleEndian.PutUint64(ev[0:], e.userdata)
		ev[10] = e.tag
		if e.tag != 0 {
			binary.LittleEndian.PutUint16(ev[24:], 1) // hangup: stdio has no more
		}
		count++
	}
	if !st.putU32(nevents, count) {
		return errnoInval
	}
	return errnoSuccess
}

// ---- files ----------------------------------------------------------------

type iovec struct{ buf, n uint32 }

func (st *state) iovecs(iovs, n uint32) ([]iovec, bool) {
	b, ok := st.mem8(iovs, n*8)
	if !ok {
		return nil, false
	}
	out := make([]iovec, n)
	for i := range out {
		out[i] = iovec{binary.LittleEndian.Uint32(b[i*8:]), binary.LittleEndian.Uint32(b[i*8+4:])}
	}
	return out, true
}

func fdWrite(c *watigo.Caller, fd, iovs, n, nwritten uint32) int32 {
	st := get(c)
	var w io.Writer
	switch fd {
	case 1:
		w = st.cfg.Stdout
	case 2:
		w = st.cfg.Stderr
	default:
		if _, ok := st.files[fd]; ok {
			return errnoRofs
		}
		return errnoBadf
	}
	vecs, ok := st.iovecs(iovs, n)
	if !ok {
		return errnoInval
	}
	var total uint32
	for _, v := range vecs {
		b, ok := st.mem8(v.buf, v.n)
		if !ok {
			return errnoInval
		}
		if w != nil {
			if _, err := w.Write(b); err != nil {
				return errnoIO
			}
		}
		total += v.n
	}
	if !st.putU32(nwritten, total) {
		return errnoInval
	}
	return errnoSuccess
}

// readAt copies f's bytes from off into vecs, returning the count.
func (st *state) readAt(f *file, vecs []iovec, off int64) (uint32, int32) {
	var total uint32
	for _, v := range vecs {
		if off >= int64(len(f.data)) {
			break
		}
		b, ok := st.mem8(v.buf, v.n)
		if !ok {
			return 0, errnoInval
		}
		k := copy(b, f.data[off:])
		off += int64(k)
		total += uint32(k)
	}
	return total, errnoSuccess
}

func fdRead(c *watigo.Caller, fd, iovs, n, nread uint32) int32 {
	st := get(c)
	if fd == 0 { // stdin: empty
		if !st.putU32(nread, 0) {
			return errnoInval
		}
		return errnoSuccess
	}
	f, ok := st.files[fd]
	if !ok {
		return errnoBadf
	}
	if f.dir {
		return errnoIsdir
	}
	vecs, ok := st.iovecs(iovs, n)
	if !ok {
		return errnoInval
	}
	k, errno := st.readAt(f, vecs, f.pos)
	if errno != errnoSuccess {
		return errno
	}
	f.pos += int64(k)
	if !st.putU32(nread, k) {
		return errnoInval
	}
	return errnoSuccess
}

func fdPread(c *watigo.Caller, fd, iovs, n uint32, off int64, nread uint32) int32 {
	st := get(c)
	f, ok := st.files[fd]
	if !ok {
		return errnoBadf
	}
	if f.dir {
		return errnoIsdir
	}
	if off < 0 {
		return errnoInval
	}
	vecs, ok := st.iovecs(iovs, n)
	if !ok {
		return errnoInval
	}
	k, errno := st.readAt(f, vecs, off)
	if errno != errnoSuccess {
		return errno
	}
	if !st.putU32(nread, k) {
		return errnoInval
	}
	return errnoSuccess
}

func fdClose(c *watigo.Caller, fd uint32) int32 {
	st := get(c)
	if fd <= 2 {
		return errnoSuccess
	}
	if _, ok := st.files[fd]; !ok {
		return errnoBadf
	}
	delete(st.files, fd)
	return errnoSuccess
}

func fdReaddir(c *watigo.Caller, fd, buf, bufLen uint32, cookie uint64, bufused uint32) int32 {
	st := get(c)
	f, ok := st.files[fd]
	if !ok {
		return errnoBadf
	}
	if !f.dir {
		return errnoNotdir
	}
	if !f.listed {
		entries, err := fs.ReadDir(st.cfg.FS, f.path)
		if err != nil {
			return errnoOf(err)
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		f.entries, f.listed = entries, true
	}
	// Serialize every dirent from cookie on, then hand over what fits:
	// a full buffer tells the caller to come back for the rest.
	var out []byte
	for i := cookie; i < uint64(len(f.entries)); i++ {
		e := f.entries[i]
		var d [24]byte
		binary.LittleEndian.PutUint64(d[0:], i+1)
		binary.LittleEndian.PutUint64(d[8:], ino(path.Join(f.path, e.Name())))
		binary.LittleEndian.PutUint32(d[16:], uint32(len(e.Name())))
		d[20] = filetypeRegular
		if e.IsDir() {
			d[20] = filetypeDirectory
		}
		out = append(out, d[:]...)
		out = append(out, e.Name()...)
		if uint32(len(out)) >= bufLen {
			break
		}
	}
	dst, ok := st.mem8(buf, bufLen)
	if !ok {
		return errnoInval
	}
	k := copy(dst, out)
	if !st.putU32(bufused, uint32(k)) {
		return errnoInval
	}
	return errnoSuccess
}

// filestat writes a 64-byte filestat at out.
func (st *state) filestat(out uint32, p string, ftype uint8, size int64, mod time.Time) int32 {
	b, ok := st.mem8(out, 64)
	if !ok {
		return errnoInval
	}
	clear(b)
	binary.LittleEndian.PutUint64(b[8:], ino(p))
	b[16] = ftype
	binary.LittleEndian.PutUint64(b[24:], 1)
	binary.LittleEndian.PutUint64(b[32:], uint64(size))
	t := uint64(max(mod.UnixNano(), 0))
	binary.LittleEndian.PutUint64(b[40:], t)
	binary.LittleEndian.PutUint64(b[48:], t)
	binary.LittleEndian.PutUint64(b[56:], t)
	return errnoSuccess
}

func (st *state) stat(out uint32, p string) int32 {
	info, err := fs.Stat(st.cfg.FS, p)
	if err != nil {
		return errnoOf(err)
	}
	ftype := uint8(filetypeRegular)
	if info.IsDir() {
		ftype = filetypeDirectory
	}
	return st.filestat(out, p, ftype, info.Size(), info.ModTime())
}

func fdFilestatGet(c *watigo.Caller, fd, out uint32) int32 {
	st := get(c)
	if fd <= 2 {
		return st.filestat(out, fmt.Sprintf("<stdio %d>", fd), filetypeCharDevice, 0, time.Time{})
	}
	f, ok := st.files[fd]
	if !ok {
		return errnoBadf
	}
	if !f.dir {
		return st.filestat(out, f.path, filetypeRegular, int64(len(f.data)), time.Time{})
	}
	return st.stat(out, f.path)
}

func fdFdstatGet(c *watigo.Caller, fd, out uint32) int32 {
	st := get(c)
	ftype := uint8(filetypeCharDevice)
	if fd > 2 {
		f, ok := st.files[fd]
		if !ok {
			return errnoBadf
		}
		ftype = filetypeRegular
		if f.dir {
			ftype = filetypeDirectory
		}
	}
	b, ok := st.mem8(out, 24)
	if !ok {
		return errnoInval
	}
	clear(b)
	b[0] = ftype
	binary.LittleEndian.PutUint64(b[8:], rightsAll)
	binary.LittleEndian.PutUint64(b[16:], rightsAll)
	return errnoSuccess
}

func fdPrestatGet(c *watigo.Caller, fd, out uint32) int32 {
	st := get(c)
	if fd != preopenFD || st.cfg.FS == nil {
		return errnoBadf
	}
	b, ok := st.mem8(out, 8)
	if !ok {
		return errnoInval
	}
	clear(b)
	binary.LittleEndian.PutUint32(b[4:], 1) // len("/")
	return errnoSuccess
}

func fdPrestatDirName(c *watigo.Caller, fd, buf, n uint32) int32 {
	st := get(c)
	if fd != preopenFD || st.cfg.FS == nil {
		return errnoBadf
	}
	b, ok := st.mem8(buf, n)
	if !ok || n < 1 {
		return errnoInval
	}
	b[0] = '/'
	return errnoSuccess
}

// resolve turns a path relative to directory fd into an FS path.
func (st *state) resolve(fd, p, n uint32) (string, int32) {
	dir, ok := st.files[fd]
	if !ok {
		return "", errnoBadf
	}
	if !dir.dir {
		return "", errnoNotdir
	}
	rel, ok := st.str(p, n)
	if !ok {
		return "", errnoInval
	}
	if strings.HasPrefix(rel, "/") {
		return "", errnoNotcapable
	}
	full := path.Join(dir.path, rel)
	if full == ".." || strings.HasPrefix(full, "../") {
		return "", errnoNotcapable
	}
	return full, errnoSuccess
}

func pathOpen(c *watigo.Caller, dirfd, _ /*dirflags*/, p, n, oflags uint32, _, _ int64, fdflags, out uint32) int32 {
	st := get(c)
	full, errno := st.resolve(dirfd, p, n)
	if errno != errnoSuccess {
		return errno
	}
	info, err := fs.Stat(st.cfg.FS, full)
	switch {
	case err != nil && errors.Is(err, fs.ErrNotExist) && oflags&oflagCreat != 0:
		return errnoRofs
	case err != nil:
		return errnoOf(err)
	case oflags&(oflagCreat|oflagExcl) == oflagCreat|oflagExcl:
		return errnoExist
	case oflags&oflagTrunc != 0 || fdflags&fdflagAppend != 0:
		return errnoRofs
	case oflags&oflagDirectory != 0 && !info.IsDir():
		return errnoNotdir
	}
	f := &file{path: full, dir: info.IsDir()}
	if !f.dir {
		f.data, err = fs.ReadFile(st.cfg.FS, full)
		if err != nil {
			return errnoOf(err)
		}
	}
	fd := st.nextFD
	st.nextFD++
	st.files[fd] = f
	if !st.putU32(out, fd) {
		return errnoInval
	}
	return errnoSuccess
}

func pathFilestatGet(c *watigo.Caller, dirfd, _ /*flags*/, p, n, out uint32) int32 {
	st := get(c)
	full, errno := st.resolve(dirfd, p, n)
	if errno != errnoSuccess {
		return errno
	}
	return st.stat(out, full)
}

func errnoOf(err error) int32 {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return errnoNoent
	case errors.Is(err, fs.ErrInvalid):
		return errnoInval
	case errors.Is(err, fs.ErrPermission):
		return errnoNotcapable
	}
	return errnoIO
}

// ino gives each path a stable inode number, so os.SameFile works.
func ino(p string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(p))
	return h.Sum64()
}
