/* mman.c — mmap, munmap, msync and mprotect for particle's Python engine,
 * as libwasi-emulated-mman.so.
 *
 * Wasm has one linear memory and no way to map a file into it, so a
 * mapping is a malloc'd buffer: a file mapping is read into it, and a
 * shared, writable one is written back to the file (with pwrite) on
 * msync and munmap. That is enough for code that maps files to read or
 * update them, which is what CPython's mmap module is used for. Changes
 * aren't visible to other mappings of the same file, or to the file,
 * until written back; a mapping past the end of the file reads as
 * zeros and its writes there are dropped, as on Linux.
 *
 * Based on wasi-libc's emulation (libc-bottom-half/mman/mman.c), which
 * this replaces in the engine with the same API plus msync and the
 * write-back. Also: munmap only of a whole mapping; no MAP_FIXED; no
 * PROT_NONE or PROT_EXEC; mprotect only to read/write.
 */

#define _WASI_EMULATED_MMAN
#include <errno.h>
#include <limits.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/types.h>
#include <unistd.h>

#define EXPORT __attribute__((visibility("default")))

/* Precedes each mapping's memory; 16-byte aligned, so the memory is too. */
struct map {
  struct map *next;
  int flags;
  int fd;         /* ours (a dup) if written back, else -1 */
  off_t offset;
  size_t length;
  size_t file_length; /* the part of the mapping inside the file */
} __attribute__((aligned(16)));

static struct map *maps;

static char *body(struct map *m) { return (char *)(m + 1); }

/* The mapping holding [addr, addr+length), or NULL. */
static struct map *find(const void *addr, size_t length) {
  uintptr_t a = (uintptr_t)addr;
  for (struct map *m = maps; m != NULL; m = m->next) {
    uintptr_t b = (uintptr_t)body(m);
    if (a >= b && a - b <= m->length && length <= m->length - (a - b))
      return m;
  }
  return NULL;
}

/* Writes [start, start+length) of a shared, writable file mapping back. */
static int write_back(struct map *m, size_t start, size_t length) {
  if (m->fd < 0 || start >= m->file_length)
    return 0;
  if (length > m->file_length - start)
    length = m->file_length - start;
  while (length > 0) {
    ssize_t n = pwrite(m->fd, body(m) + start, length, m->offset + (off_t)start);
    if (n < 0) {
      if (errno == EINTR)
        continue;
      return -1;
    }
    start += (size_t)n;
    length -= (size_t)n;
  }
  return 0;
}

EXPORT void *mmap(void *addr, size_t length, int prot, int flags, int fd, off_t offset) {
  (void)addr;
  int sharing = flags & (MAP_PRIVATE | MAP_SHARED);
  if ((sharing != MAP_PRIVATE && sharing != MAP_SHARED) || (flags & MAP_FIXED) != 0 ||
#ifdef MAP_NORESERVE
      (flags & MAP_NORESERVE) != 0 ||
#endif
#ifdef MAP_GROWSDOWN
      (flags & MAP_GROWSDOWN) != 0 ||
#endif
#ifdef MAP_HUGETLB
      (flags & MAP_HUGETLB) != 0 ||
#endif
#ifdef MAP_FIXED_NOREPLACE
      (flags & MAP_FIXED_NOREPLACE) != 0 ||
#endif
      prot == PROT_NONE ||
#ifdef PROT_EXEC
      (prot & PROT_EXEC) != 0 ||
#endif
      length == 0 || offset < 0) {
    errno = EINVAL;
    return MAP_FAILED;
  }

  size_t size;
  if (__builtin_add_overflow(length, sizeof(struct map), &size)) {
    errno = ENOMEM;
    return MAP_FAILED;
  }
  struct map *m = aligned_alloc(_Alignof(struct map), (size + 15) & ~(size_t)15);
  if (m == NULL) {
    errno = ENOMEM;
    return MAP_FAILED;
  }
  m->flags = flags;
  m->fd = -1;
  m->offset = offset;
  m->length = length;
  m->file_length = 0;
  memset(body(m), 0, length);

  if ((flags & MAP_ANON) == 0) {
    size_t done = 0;
    while (done < length) {
      ssize_t n = pread(fd, body(m) + done, length - done, offset + (off_t)done);
      if (n < 0) {
        if (errno == EINTR)
          continue;
        int e = errno;
        free(m);
        errno = e;
        return MAP_FAILED;
      }
      if (n == 0)
        break;
      done += (size_t)n;
    }
    m->file_length = done;
    if (sharing == MAP_SHARED && (prot & PROT_WRITE) != 0) {
      /* Keep the file, as the mapping outlives the caller's descriptor. */
      m->fd = dup(fd);
      if (m->fd < 0) {
        int e = errno;
        free(m);
        errno = e;
        return MAP_FAILED;
      }
    }
  }

  m->next = maps;
  maps = m;
  return body(m);
}

EXPORT int munmap(void *addr, size_t length) {
  struct map **p = &maps;
  while (*p != NULL && body(*p) != (char *)addr)
    p = &(*p)->next;
  struct map *m = *p;
  if (m == NULL || m->length != length) {
    errno = EINVAL;
    return -1;
  }
  int r = write_back(m, 0, m->length);
  int e = errno;
  if (m->fd >= 0)
    close(m->fd);
  *p = m->next;
  free(m);
  if (r != 0)
    errno = e;
  return r;
}

EXPORT int msync(void *addr, size_t length, int flags) {
  (void)flags;
  struct map *m = find(addr, length);
  if (m == NULL) {
    errno = ENOMEM;
    return -1;
  }
  return write_back(m, (size_t)((char *)addr - body(m)), length);
}

/* As wasi-libc's: any page-aligned range of linear memory, to read/write
 * (a no-op). */
EXPORT int mprotect(void *addr, size_t length, int prot) {
  size_t begin = (size_t)addr, end;
  if ((begin & (PAGESIZE - 1)) != 0) {
    errno = EINVAL;
    return -1;
  }
  if (__builtin_add_overflow(begin, length, &end) ||
      end > __builtin_wasm_memory_size(0) * PAGESIZE) {
    errno = ENOMEM;
    return -1;
  }
  if (prot != (PROT_READ | PROT_WRITE)) {
    errno = ENOTSUP;
    return -1;
  }
  return 0;
}
