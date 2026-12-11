// Stubs for libc / libstd symbols our composition's PIC side modules
// don't define. Kept local so python-runtime is self-contained.
//
// All symbols are exported with default visibility so wasm-ld places
// them in the export table; composition then makes them visible to
// libpython3.15.so / libstd's wasi-pal references via the env shim.

// Rust's libstd references _CLOCK_PROCESS_CPUTIME_ID and
// _CLOCK_THREAD_CPUTIME_ID via GOT.mem (e.g., in
// std::time::Instant::now() paths). wasi-libc-shared's libc.so
// exports _CLOCK_MONOTONIC + _CLOCK_REALTIME but not these per-
// thread/process variants — WASI doesn't have them. Define them as
// static i32s holding the POSIX numerical constants; clock_gettime on
// either would return ENOTSUP from wasi-libc anyway, so the value
// doesn't matter for correctness.
__attribute__((visibility("default")))
int _CLOCK_PROCESS_CPUTIME_ID = 2;

__attribute__((visibility("default")))
int _CLOCK_THREAD_CPUTIME_ID = 3;
