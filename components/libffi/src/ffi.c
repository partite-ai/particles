/* ffi.c — libffi's target code for wasm32 in particle's Python engine.
 *
 * Calls (ffi_call): the C types of a call are lowered to wasm value
 * types following the wasm32 C ABI, as upstream libffi's wasm port
 * (src/wasm/ffi.c) does:
 *
 *   - integers of 32 bits or less and pointers are i32; 64-bit integers
 *     are i64; float is f32; double is f64; long double is two i64;
 *   - a struct of 16 bytes or less with a single member is passed as
 *     that member (recursively), and an empty one is dropped;
 *   - any other struct is passed by pointer, to a copy the caller makes;
 *   - a struct or long double result is returned through a pointer
 *     passed as an extra first parameter;
 *   - a variadic call passes its variadic arguments in a buffer, laid
 *     out as clang's va_arg reads it (each in a slot of at least 4
 *     bytes, aligned to its own alignment, structs by pointer), and
 *     the buffer's address as an extra last parameter.
 *
 * The call itself is made by ffi_dispatch_call (ffi_dispatch.c), which
 * covers a fixed set of signatures. ffi_prep_cif refuses any other
 * (FFI_BAD_ABI), so callers (ctypes, cffi) report an error rather than
 * calling.
 *
 * Closures: none. Making a C function pointer for a Python callable
 * needs code generated at run time. ffi_closure_alloc returns memory
 * (CPython 3.14's _ctypes allocates one when it's imported, and fails
 * to import if it can't), but ffi_prep_closure_loc refuses (FFI_BAD_ABI),
 * so making a callback raises an error.
 */

#include <ffi.h>
#include <ffi_common.h>

#include <alloca.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "ffi_dispatch.h"

#define VARARGS_FLAG 1

#define ALIGN_UP(n, a) (((n) + (a) - 1) & ~((size_t)(a) - 1))

/* A struct of 16 bytes or less with one member, as that member, and
 * an empty struct as void; anything else as itself. */
static ffi_type *unbox(ffi_type *t) {
  while (t->type == FFI_TYPE_STRUCT && t->size <= 16) {
    if (t->elements == NULL || t->elements[0] == NULL)
      return &ffi_type_void;
    if (t->elements[1] != NULL)
      break;
    t = t->elements[0];
  }
  return t;
}

typedef struct {
  uint32_t code;
  unsigned n;
} sig;

static int push(sig *s, int vt) {
  if (s->n >= FFI_DISPATCH_MAX_ARGS)
    return 0;
  s->code = s->code * FFI_VT_COUNT + vt;
  s->n++;
  return 1;
}

static unsigned nfixed(const ffi_cif *cif) {
  return (cif->flags & VARARGS_FLAG) ? cif->nfixedargs : cif->nargs;
}

/* Whether the result comes back through a pointer parameter. */
static int returns_by_pointer(const ffi_type *rt) {
  return rt->type == FFI_TYPE_STRUCT || rt->type == FFI_TYPE_LONGDOUBLE;
}

/* The call's signature code, or 0 if it has a type ffi_call can't pass. */
static uint32_t signature(const ffi_cif *cif) {
  sig s = {1, 0};
  int rt;
  ffi_type *r = unbox(cif->rtype);

  switch (r->type) {
  case FFI_TYPE_VOID:
    rt = FFI_RT_VOID;
    break;
  case FFI_TYPE_INT: case FFI_TYPE_UINT8: case FFI_TYPE_SINT8:
  case FFI_TYPE_UINT16: case FFI_TYPE_SINT16:
  case FFI_TYPE_UINT32: case FFI_TYPE_SINT32: case FFI_TYPE_POINTER:
    rt = FFI_RT_I32;
    break;
  case FFI_TYPE_UINT64: case FFI_TYPE_SINT64:
    rt = FFI_RT_I64;
    break;
  case FFI_TYPE_FLOAT:
    rt = FFI_RT_F32;
    break;
  case FFI_TYPE_DOUBLE:
    rt = FFI_RT_F64;
    break;
  case FFI_TYPE_STRUCT: case FFI_TYPE_LONGDOUBLE:
    rt = FFI_RT_VOID;
    if (!push(&s, FFI_VT_I32))
      return 0;
    break;
  default:
    return 0;
  }

  for (unsigned i = 0; i < nfixed(cif); i++) {
    ffi_type *t = unbox(cif->arg_types[i]);
    int ok;
    switch (t->type) {
    case FFI_TYPE_VOID:
      ok = 1;
      break;
    case FFI_TYPE_INT: case FFI_TYPE_UINT8: case FFI_TYPE_SINT8:
    case FFI_TYPE_UINT16: case FFI_TYPE_SINT16:
    case FFI_TYPE_UINT32: case FFI_TYPE_SINT32: case FFI_TYPE_POINTER:
    case FFI_TYPE_STRUCT:
      ok = push(&s, FFI_VT_I32);
      break;
    case FFI_TYPE_UINT64: case FFI_TYPE_SINT64:
      ok = push(&s, FFI_VT_I64);
      break;
    case FFI_TYPE_FLOAT:
      ok = push(&s, FFI_VT_F32);
      break;
    case FFI_TYPE_DOUBLE:
      ok = push(&s, FFI_VT_F64);
      break;
    case FFI_TYPE_LONGDOUBLE:
      ok = push(&s, FFI_VT_I64) && push(&s, FFI_VT_I64);
      break;
    default:
      ok = 0;
    }
    if (!ok)
      return 0;
  }

  if (cif->flags & VARARGS_FLAG) {
    for (unsigned i = cif->nfixedargs; i < cif->nargs; i++)
      if (unbox(cif->arg_types[i])->type == FFI_TYPE_COMPLEX)
        return 0;
    if (!push(&s, FFI_VT_I32))
      return 0;
  }

  return s.code * FFI_RT_COUNT + rt;
}

static ffi_status check(ffi_cif *cif) {
  if (cif->abi != FFI_WASM32)
    return FFI_BAD_ABI;
  uint32_t code = signature(cif);
  if (code == 0 || !ffi_dispatch_supported(code))
    return FFI_BAD_ABI;
  return FFI_OK;
}

ffi_status FFI_HIDDEN ffi_prep_cif_machdep(ffi_cif *cif) {
  cif->nfixedargs = cif->nargs;
  return check(cif);
}

ffi_status FFI_HIDDEN ffi_prep_cif_machdep_var(ffi_cif *cif, unsigned nfixedargs,
                                               unsigned ntotalargs) {
  (void)ntotalargs;
  cif->flags |= VARARGS_FLAG;
  cif->nfixedargs = nfixedargs;
  return check(cif);
}

/* A scalar argument (its unboxed type t, its value at p) as a slot. */
static ffi_slot scalar(const ffi_type *t, const void *p) {
  ffi_slot v;
  switch (t->type) {
  case FFI_TYPE_UINT8:   v.i32 = *(const uint8_t *)p; break;
  case FFI_TYPE_SINT8:   v.i32 = *(const int8_t *)p; break;
  case FFI_TYPE_UINT16:  v.i32 = *(const uint16_t *)p; break;
  case FFI_TYPE_SINT16:  v.i32 = *(const int16_t *)p; break;
  case FFI_TYPE_POINTER: v.i32 = (int32_t)(uintptr_t)*(void *const *)p; break;
  case FFI_TYPE_UINT64: case FFI_TYPE_SINT64:
    memcpy(&v.i64, p, 8);
    break;
  case FFI_TYPE_FLOAT:   memcpy(&v.f32, p, 4); break;
  case FFI_TYPE_DOUBLE:  memcpy(&v.f64, p, 8); break;
  default:               memcpy(&v.i32, p, 4); break; /* INT, (U)INT32 */
  }
  return v;
}

/* Scratch memory for one call: struct arguments' copies (the callee may
 * change them), a return buffer, and the variadic argument area, all of
 * which must last until the call returns. It's one block, sized before it's
 * filled: on the stack when small, from the heap otherwise, since struct
 * sizes are the caller's and the stack is small (wasm has no guard page
 * below it, so overrunning it would overwrite memory rather than trap). */
#define SCRATCH_ON_STACK 4096
#define SCRATCH_ALIGN 16

struct scratch {
  char *base;
  size_t off;
};

static void *take(struct scratch *s, size_t size) {
  void *p = s->base + s->off;
  s->off += ALIGN_UP(size, SCRATCH_ALIGN);
  return p;
}

static void *copy(struct scratch *s, const ffi_type *t, const void *src) {
  return memcpy(take(s, t->size), src, t->size);
}

/* The variadic argument area's size, laid out as clang's va_arg reads it. */
static size_t varargs_size(const ffi_cif *cif) {
  size_t size = 0;
  for (unsigned i = cif->nfixedargs; i < cif->nargs; i++) {
    ffi_type *t = unbox(cif->arg_types[i]);
    if (t->type == FFI_TYPE_VOID)
      continue;
    size_t sz = t->type == FFI_TYPE_STRUCT ? sizeof(void *) : t->size;
    size_t al = t->type == FFI_TYPE_STRUCT ? sizeof(void *) : t->alignment;
    size = ALIGN_UP(size, al < 4 ? 4 : al) + ALIGN_UP(sz, 4);
  }
  return size;
}

/* The scratch memory a call needs, rounded as take rounds. */
static size_t scratch_size(const ffi_cif *cif, const ffi_type *r, int need_rvalue) {
  size_t size = need_rvalue ? ALIGN_UP(r->size, SCRATCH_ALIGN) : 0;
  for (unsigned i = 0; i < cif->nargs; i++) {
    ffi_type *t = unbox(cif->arg_types[i]);
    if (t->type == FFI_TYPE_STRUCT)
      size += ALIGN_UP(t->size, SCRATCH_ALIGN);
  }
  if (cif->flags & VARARGS_FLAG)
    size += ALIGN_UP(varargs_size(cif), SCRATCH_ALIGN);
  return size;
}

static void write_result(ffi_cif *cif, ffi_type *r, void *rvalue, ffi_slot ret) {
  if (returns_by_pointer(r) || r->type == FFI_TYPE_VOID || rvalue == NULL)
    return;
  if (cif->rtype->type == FFI_TYPE_STRUCT) {
    /* A one-member struct, returned as its member: write just that. */
    memcpy(rvalue, &ret, r->size);
    return;
  }
  /* Integer results narrower than ffi_arg are widened to it. */
  switch (r->type) {
  case FFI_TYPE_UINT8:  *(ffi_arg *)rvalue = (uint8_t)ret.i32; break;
  case FFI_TYPE_SINT8:  *(ffi_sarg *)rvalue = (int8_t)ret.i32; break;
  case FFI_TYPE_UINT16: *(ffi_arg *)rvalue = (uint16_t)ret.i32; break;
  case FFI_TYPE_SINT16: *(ffi_sarg *)rvalue = (int16_t)ret.i32; break;
  case FFI_TYPE_UINT32: *(ffi_arg *)rvalue = (uint32_t)ret.i32; break;
  case FFI_TYPE_INT: case FFI_TYPE_SINT32:
    *(ffi_sarg *)rvalue = ret.i32;
    break;
  case FFI_TYPE_POINTER: *(void **)rvalue = (void *)(uintptr_t)(uint32_t)ret.i32; break;
  case FFI_TYPE_UINT64: case FFI_TYPE_SINT64:
    memcpy(rvalue, &ret.i64, 8);
    break;
  case FFI_TYPE_FLOAT:  memcpy(rvalue, &ret.f32, 4); break;
  case FFI_TYPE_DOUBLE: memcpy(rvalue, &ret.f64, 8); break;
  }
}

void ffi_call(ffi_cif *cif, void (*fn)(void), void *rvalue, void **avalue) {
  uint32_t code = signature(cif);
  if (code == 0 || !ffi_dispatch_supported(code)) {
    /* ffi_prep_cif refuses these; a caller that skipped it (a cffi wheel
     * with its own libffi, through __wasi_libffi_call) lands here, before
     * anything is written to args, which holds only supported calls. */
    fputs("libffi: ffi_call: unsupported function signature\n", stderr);
    abort();
  }
  ffi_slot args[FFI_DISPATCH_MAX_ARGS];
  unsigned n = 0;
  ffi_type *r = unbox(cif->rtype);
  int need_rvalue = returns_by_pointer(r) && rvalue == NULL;

  /* One block for the whole call: alloca is only ever called here, once. */
  size_t need = scratch_size(cif, r, need_rvalue);
  int on_heap = need > SCRATCH_ON_STACK;
  struct scratch s = {0};
  if (on_heap) {
    if ((s.base = aligned_alloc(SCRATCH_ALIGN, ALIGN_UP(need, SCRATCH_ALIGN))) == NULL) {
      fputs("libffi: ffi_call: out of memory for arguments\n", stderr);
      abort();
    }
  } else {
    s.base = (char *)ALIGN_UP((uintptr_t)alloca(need + SCRATCH_ALIGN), SCRATCH_ALIGN);
  }

  if (returns_by_pointer(r)) {
    if (need_rvalue)
      rvalue = take(&s, r->size);
    args[n++].i32 = (int32_t)(uintptr_t)rvalue;
  }

  for (unsigned i = 0; i < nfixed(cif); i++) {
    ffi_type *t = unbox(cif->arg_types[i]);
    switch (t->type) {
    case FFI_TYPE_VOID:
      break;
    case FFI_TYPE_STRUCT:
      args[n++].i32 = (int32_t)(uintptr_t)copy(&s, t, avalue[i]);
      break;
    case FFI_TYPE_LONGDOUBLE:
      memcpy(&args[n++].i64, (const char *)avalue[i], 8);
      memcpy(&args[n++].i64, (const char *)avalue[i] + 8, 8);
      break;
    default:
      args[n++] = scalar(t, avalue[i]);
    }
  }

  if (cif->flags & VARARGS_FLAG) {
    /* Lay the variadic arguments out as clang's va_arg reads them. */
    char *buf = take(&s, varargs_size(cif));
    size_t off = 0;
    for (unsigned i = cif->nfixedargs; i < cif->nargs; i++) {
      ffi_type *t = unbox(cif->arg_types[i]);
      if (t->type == FFI_TYPE_VOID)
        continue;
      if (t->type == FFI_TYPE_STRUCT) {
        void *c = copy(&s, t, avalue[i]);
        off = ALIGN_UP(off, 4);
        memcpy(buf + off, &c, sizeof c);
        off += 4;
        continue;
      }
      size_t al = t->alignment < 4 ? 4 : t->alignment;
      off = ALIGN_UP(off, al);
      switch (t->type) {
      case FFI_TYPE_UINT8: case FFI_TYPE_SINT8:
      case FFI_TYPE_UINT16: case FFI_TYPE_SINT16: {
        /* Promoted to int, as C passes them. */
        int32_t v = scalar(t, avalue[i]).i32;
        memcpy(buf + off, &v, 4);
        break;
      }
      default:
        memcpy(buf + off, avalue[i], t->size);
      }
      off += ALIGN_UP(t->size, 4);
    }
    args[n++].i32 = (int32_t)(uintptr_t)buf;
  }

  ffi_slot ret;
  int ok = ffi_dispatch_call(code, fn, args, &ret);
  if (ok)
    write_result(cif, r, rvalue, ret);
  if (on_heap)
    free(s.base);
  if (!ok) {
    fputs("libffi: ffi_call: unsupported function signature\n", stderr);
    abort();
  }
}

/* ---- Closures: not supported ---------------------------------------- */

void *ffi_closure_alloc(size_t size, void **code) {
  void *closure = calloc(1, size);
  if (code != NULL)
    *code = closure;
  return closure;
}

void ffi_closure_free(void *closure) { free(closure); }

ffi_status ffi_prep_closure_loc(ffi_closure *closure, ffi_cif *cif,
                                void (*fun)(ffi_cif *, void *, void **, void *),
                                void *user_data, void *codeloc) {
  (void)closure; (void)cif; (void)fun; (void)user_data; (void)codeloc;
  return FFI_BAD_ABI;
}

/* ---- For cffi wheels that carry their own copy of libffi -------------
 * Those link a libffi shell whose ffi_call and closure functions import
 * these. Its ffi_prep_cif accepts any signature, so an unsupported one
 * reaches ffi_call, which aborts with a message. */

#define EXPORT __attribute__((visibility("default")))

EXPORT int __wasi_libffi_call(ffi_cif *cif, void (*fn)(void), void *rvalue, void **avalue) {
  ffi_call(cif, fn, rvalue, avalue);
  return 0;
}

EXPORT void *__wasi_libffi_closure_alloc(size_t size, void **code) {
  return ffi_closure_alloc(size, code);
}

EXPORT void __wasi_libffi_closure_free(void *closure) { ffi_closure_free(closure); }

EXPORT int __wasi_libffi_prep_closure_loc(ffi_closure *closure, ffi_cif *cif,
                                          void (*fun)(ffi_cif *, void *, void **, void *),
                                          void *user_data, void *codeloc) {
  return ffi_prep_closure_loc(closure, cif, fun, user_data, codeloc);
}
