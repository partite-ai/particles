// libffi.so for particles: the __wasi_libffi_* entry points behind the
// libffi shell that cffi links, without an implementation. cffi's API mode
// (what cryptography and the other wheels use) never reaches these; ABI-mode
// calls (ffi.dlopen) and ffi.callback do, and fail here.
#include <stddef.h>
#include <stdio.h>
#include <stdlib.h>

#define EXPORT __attribute__((visibility("default")))
#define FFI_BAD_ABI 2

EXPORT int __wasi_libffi_call(void *cif, void (*fn)(void), void *rvalue, void **avalue) {
    (void)cif; (void)fn; (void)rvalue; (void)avalue;
    // ffi_call cannot report failure, and returning would leave the
    // caller reading an unset result.
    fputs("libffi: calls through libffi (cffi ABI mode) are not supported\n", stderr);
    abort();
}

EXPORT void *__wasi_libffi_closure_alloc(size_t size, void **code) {
    (void)size; (void)code;
    return NULL; // cffi raises MemoryError
}

EXPORT void __wasi_libffi_closure_free(void *closure) { (void)closure; }

EXPORT int __wasi_libffi_prep_closure_loc(void *closure, void *cif, void *fun, void *user_data, void *codeloc) {
    (void)closure; (void)cif; (void)fun; (void)user_data; (void)codeloc;
    return FFI_BAD_ABI;
}
