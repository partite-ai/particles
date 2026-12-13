/* libdl.c — dlopen, dlsym, dlclose and dlerror for particle's Python engine.
 *
 * A particle's libraries are linked into one component ahead of time
 * (particle-link), so nothing is loaded at run time. dlopen finds a
 * library in the table the linker writes for us (__wasm_libdl_libraries:
 * every dl-openable library, by name, with its exports, both sorted),
 * and dlsym finds an export in it.
 *
 * This replaces wit-component's built-in libdl, which works the same
 * way but rejects RTLD_LOCAL (8 on WASI: ctypes passes it) and
 * RTLD_NOLOAD/RTLD_NODELETE, and can't open the program itself
 * (dlopen(NULL), ctypes' CDLL(None)) or search every library
 * (RTLD_DEFAULT). Here:
 *
 *   - every flag is accepted: all libraries are already loaded, and
 *     linked once, so how and how widely to load one changes nothing;
 *   - dlopen(NULL) returns a handle for the whole program, and dlsym on
 *     it, or on RTLD_DEFAULT, searches every library in the table;
 *   - RTLD_NEXT is not supported (no library knows its caller).
 */

#include <dlfcn.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

typedef struct {
  uint32_t length;
  const char *data;
} name_t;

typedef struct {
  name_t name;
  void *address;
} symbol_t;

typedef struct {
  name_t name;
  struct {
    uint32_t count;
    const symbol_t *symbols;
  } symbols;
} library_t;

typedef struct {
  uint32_t count;
  const library_t *libraries;
} libraries_t;

/* Written by wit-component's linker into any module importing it. */
extern const libraries_t __wasm_libdl_libraries;

/* The handle dlopen(NULL) returns. */
static const char program;

static const char *error;

static void fail(const char *message) { error = message; }

/* Compares a length-delimited name with a NUL-terminated one, as the
 * linker sorts them: bytewise, shorter first on a common prefix. */
static int compare(name_t a, const char *b, size_t blen) {
  size_t n = a.length < blen ? a.length : blen;
  int c = memcmp(a.data, b, n);
  if (c != 0)
    return c;
  return a.length < blen ? -1 : a.length > blen ? 1 : 0;
}

static const library_t *library_of(void *handle) {
  const libraries_t *t = &__wasm_libdl_libraries;
  for (uint32_t i = 0; i < t->count; i++)
    if ((const void *)&t->libraries[i] == handle)
      return &t->libraries[i];
  return NULL;
}

static void *find(const library_t *l, const char *name, size_t len) {
  uint32_t lo = 0, hi = l->symbols.count;
  while (lo < hi) {
    uint32_t mid = lo + (hi - lo) / 2;
    int c = compare(l->symbols.symbols[mid].name, name, len);
    if (c == 0)
      return l->symbols.symbols[mid].address;
    if (c < 0)
      lo = mid + 1;
    else
      hi = mid;
  }
  return NULL;
}

void *dlopen(const char *name, int flags) {
  (void)flags;
  if (name == NULL)
    return (void *)&program;
  const libraries_t *t = &__wasm_libdl_libraries;
  size_t len = strlen(name);
  uint32_t lo = 0, hi = t->count;
  while (lo < hi) {
    uint32_t mid = lo + (hi - lo) / 2;
    int c = compare(t->libraries[mid].name, name, len);
    if (c == 0)
      return (void *)&t->libraries[mid];
    if (c < 0)
      lo = mid + 1;
    else
      hi = mid;
  }
  fail("library not found");
  return NULL;
}

void *dlsym(void *restrict handle, const char *restrict name) {
  size_t len = strlen(name);
  if (handle == RTLD_NEXT) {
    fail("dlsym RTLD_NEXT not supported");
    return NULL;
  }
  if (handle == RTLD_DEFAULT || handle == (void *)&program) {
    const libraries_t *t = &__wasm_libdl_libraries;
    for (uint32_t i = 0; i < t->count; i++) {
      void *p = find(&t->libraries[i], name, len);
      if (p != NULL)
        return p;
    }
    fail("symbol not found");
    return NULL;
  }
  const library_t *l = library_of(handle);
  if (l == NULL) {
    fail("invalid library handle");
    return NULL;
  }
  void *p = find(l, name, len);
  if (p == NULL)
    fail("symbol not found");
  return p;
}

int dlclose(void *handle) {
  if (handle == (void *)&program || library_of(handle) != NULL)
    return 0;
  fail("invalid library handle");
  return -1;
}

char *dlerror(void) {
  const char *e = error;
  error = NULL;
  return (char *)e;
}
