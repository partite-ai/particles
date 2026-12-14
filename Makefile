# Particle — top-level build orchestrator.
#
#   make                   default — builds every dist/ artifact
#   make deno-npm          dist/deno-npm.wasm
#   make pip-resolve       dist/pip-resolve.wasm
#   make js-runtime        dist/particle-js-runtime.wasm
#   make python-runtime    dist/python-engine-$(PYTHON)/ (the Python engine's modules)
#   make particle-link     dist/particle-link.wasm
#   make typecheck         dist/tsc.wasm (TypeScript 7, from source) + dist/typecheck-types.json
#   make wasm-example      native-WASM particle test fixture
#   make python-lib        CPython $(PYTHON) as wasm32-wasip2 libpython$(PYTHON).{a,so}
#   make runtime-dir RUNTIME=python/3.14   a runtime build → dist/runtimes/python-3.14/
#   make runtime-archive RUNTIME=python/3.14   …packed for the runtime index
#   make embed             build-pipeline wasms → internal/build/components/embed/
#   make runtime-embed     newest js + python runtime builds, particle-link → runtime/embed/
#   make win-trampoline    windows launcher stubs → cmd/particle/winstub/{amd64,arm64}/
#   make tools             download/install the pinned build toolchain (below)
#   make test              go test ./...
#   make clean             wipe dist/ and intermediate build dirs
#
# Most targets are .PHONY: cargo/esbuild/wasm-rquickjs each handle their
# own incremental rebuilds, and reproducing make's dependency tracking
# for those would be brittle.
#
# Host prerequisites — everything else is fetched by `make tools` (and
# on demand by the targets that need it) into $(PARTICLE_CACHE):
#
#   rustup, go, node + npm, curl, make, and a host C toolchain (cc).
#
# Works on Linux and macOS (x86_64 / arm64); nothing assumes the
# devcontainer.

# -----------------------------------------------------------------------------
# Paths
# -----------------------------------------------------------------------------

# Recipes use bash-isms ($'..', `set -o pipefail`); don't depend on
# whatever /bin/sh happens to be (dash on Debian).
SHELL := bash

DIST_DIR          := dist
BUILD_EMBED_DIR   := internal/build/components/embed
RUNTIME_EMBED_DIR := runtime/embed

# Pinned tools, source tarballs and build trees all live under
# $(PARTICLE_CACHE), off the workspace. Besides keeping the repo clean
# that matters in the devcontainer: rquickjs-sys's build script unpacks
# its WASI SDK tarball with utime() calls, and the CPython autotools
# build makes symlinks and runs a freeze step, all of which virtiofs
# (the workspace mount there) blocks.
PARTICLE_CACHE    ?= $(HOME)/.cache/particle
TOOLS_DIR         := $(PARTICLE_CACHE)/tools
CARGO_TARGET_BASE ?= $(PARTICLE_CACHE)/build

# `npm install --no-bin-links` skips .bin/ symlink dir creation; that's
# the only npm step virtiofs blocks (chmod on the symlink targets
# fails). The package contents we actually bundle extract fine.
NPM_INSTALL := npm install --no-bin-links --no-audit --no-fund

# -----------------------------------------------------------------------------
# Toolchain — pinned versions, provisioned into $(TOOLS_DIR)
# -----------------------------------------------------------------------------
# Bump a version here and the next build fetches it; old versions stay
# in $(TOOLS_DIR) until you delete them.

# Rust toolchain for every crate. Needs 1.98 or later on macOS 27: Apple's
# ld-27106 can leave a proc-macro dylib's LINKEDIT string pool 4-byte
# aligned, which older rustc fails to load (E0463 "can't find crate for
# rquickjs_macro").
RUST_TOOLCHAIN        ?= 1.100.1

# wasi-sdk 35 is the first to ship its exceptions C++ runtime as shared
# libraries (eh/libc++.so, libc++abi.so, libunwind.so), which the Python
# engine provides. Wheels with native code must be built with this
# version: their C++ links against these libraries.
WASI_SDK_VERSION      := 35
WASM_TOOLS_VERSION    := 1.256.0
# wasm-rquickjs 0.4.16 and 0.5.x generate WASI Preview 3 components only
# (async exports, wasi:*@0.3.0 imports); the host (watigo) runs WASI 0.2.
# 0.4.15 is the last release whose generated crate defaults to Preview 2.
# Stay here until watigo supports P3.
WASM_RQUICKJS_VERSION := 0.4.15
ESBUILD_VERSION       := 0.25.12

# cargo from a given rustup toolchain. RUSTC too: cargo otherwise runs
# the first rustc on PATH, and a non-rustup one (e.g. Homebrew's) has
# no wasm32-wasip2 std.
cargo_with   = RUSTC="$$(rustup which --toolchain $(1) rustc)" rustup run $(1) cargo
CARGO        := $(call cargo_with,$(RUST_TOOLCHAIN))
WASM_TOOLS   := $(TOOLS_DIR)/wasm-tools-$(WASM_TOOLS_VERSION)/bin/wasm-tools
WASM_RQUICKJS := $(TOOLS_DIR)/wasm-rquickjs-$(WASM_RQUICKJS_VERSION)/bin/wasm-rquickjs
ESBUILD      := $(TOOLS_DIR)/esbuild-$(ESBUILD_VERSION)/node_modules/esbuild/bin/esbuild

# wasi-sdk: the release for this host, unless WASI_SDK_PATH is given on
# the command line (`make WASI_SDK_PATH=/opt/wasi-sdk ...`). A
# WASI_SDK_PATH in the environment is deliberately ignored, since it is
# often set for some other project and pins a different version.
HOST_OS   := $(shell uname -s)
HOST_ARCH := $(shell uname -m)
WASI_SDK_HOST_OS   := $(if $(filter Darwin,$(HOST_OS)),macos,$(if $(filter Linux,$(HOST_OS)),linux))
WASI_SDK_HOST_ARCH := $(if $(filter arm64 aarch64,$(HOST_ARCH)),arm64,$(if $(filter x86_64 amd64,$(HOST_ARCH)),x86_64))
ifeq ($(origin WASI_SDK_PATH),command line)
WASI_SDK_OWN :=
else
WASI_SDK_OWN := 1
override WASI_SDK_PATH := $(TOOLS_DIR)/wasi-sdk-$(WASI_SDK_VERSION)
endif
WASI_SDK_CLANG      := $(WASI_SDK_PATH)/bin/clang
WASI_SYSROOT        := $(WASI_SDK_PATH)/share/wasi-sysroot
WASI_SYSROOT_SHARED := $(WASI_SYSROOT)/lib/wasm32-wasip2

# -----------------------------------------------------------------------------
# .PHONY
# -----------------------------------------------------------------------------

.PHONY: all clean test go-test embed runtime-embed win-trampoline tools \
        deno-npm pip-resolve js-runtime typecheck wasm-example \
        python-lib python-runtime particle-link particle-link-wit python-stdlib-zip python-bootstrap-zip \
        runtime-dir runtime-archive python-runtime-dir js-runtime-dir

all: deno-npm pip-resolve js-runtime python-runtime particle-link typecheck

# -----------------------------------------------------------------------------
# tools — each is a real file target, so it is fetched once and then
# reused. Targets that need a tool list it as an order-only prerequisite
# (after `|`): a freshly installed tool doesn't force a rebuild.
# -----------------------------------------------------------------------------

RUST_STAMP        := $(TOOLS_DIR)/rust-$(RUST_TOOLCHAIN)-wasm32-wasip2.stamp

tools: $(RUST_STAMP) $(WASI_SDK_CLANG) $(WASM_TOOLS) $(WASM_RQUICKJS) $(ESBUILD)
	@printf '✓  tools in %s\n' '$(TOOLS_DIR)'

# Installs the toolchain if missing and adds the wasm32-wasip2 target.
# Doesn't update an installed toolchain; `rustup update` does that.
$(TOOLS_DIR)/rust-%-wasm32-wasip2.stamp:
	@command -v rustup >/dev/null || { echo 'rustup not found: install it from https://rustup.rs' >&2; exit 1; }
	@mkdir -p $(@D)
	rustup toolchain list | grep -q '^$*[-( ]' || rustup toolchain install $* --profile minimal
	rustup target add --toolchain $* wasm32-wasip2
	@touch $@

# Never writes to a WASI_SDK_PATH you passed in.
$(WASI_SDK_CLANG):
	@[ -n '$(WASI_SDK_OWN)' ] || { echo 'WASI_SDK_PATH=$(WASI_SDK_PATH) has no bin/clang' >&2; exit 1; }
	@[ -n '$(WASI_SDK_HOST_OS)' ] && [ -n '$(WASI_SDK_HOST_ARCH)' ] || { \
	  echo 'no wasi-sdk release for $(HOST_OS)/$(HOST_ARCH): install wasi-sdk $(WASI_SDK_VERSION) and pass WASI_SDK_PATH=<dir>' >&2; exit 1; }
	rm -rf $(WASI_SDK_PATH) $(WASI_SDK_PATH).tmp
	@mkdir -p $(WASI_SDK_PATH).tmp
	set -o pipefail; curl -fsSL \
	  https://github.com/WebAssembly/wasi-sdk/releases/download/wasi-sdk-$(WASI_SDK_VERSION)/wasi-sdk-$(WASI_SDK_VERSION).0-$(WASI_SDK_HOST_ARCH)-$(WASI_SDK_HOST_OS).tar.gz \
	  | tar -xz -C $(WASI_SDK_PATH).tmp --strip-components=1
	mv $(WASI_SDK_PATH).tmp $(WASI_SDK_PATH)
	@touch $@

$(WASM_TOOLS): | $(RUST_STAMP)
	$(CARGO) install --locked --root $(abspath $(@D)/..) wasm-tools --version $(WASM_TOOLS_VERSION)

# `-j 1` keeps the linker's peak RAM down; the link OOMed at higher
# parallelism on a constrained build host.
$(WASM_RQUICKJS): | $(RUST_STAMP)
	$(CARGO) install --locked --root $(abspath $(@D)/..) -j 1 wasm-rquickjs-cli --version $(WASM_RQUICKJS_VERSION)

$(ESBUILD):
	@command -v npm >/dev/null || { echo 'npm not found: install Node.js' >&2; exit 1; }
	@mkdir -p $(TOOLS_DIR)/esbuild-$(ESBUILD_VERSION)
	cd $(TOOLS_DIR)/esbuild-$(ESBUILD_VERSION) && \
	  npm install --no-audit --no-fund --no-package-lock --no-save esbuild@$(ESBUILD_VERSION)

# -----------------------------------------------------------------------------
# embed targets — populate go:embed pickup dirs for the build pipeline
# (internal/build/components/) and the runtime (runtime/). Compression is
# klauspost zstd at max level via tools/embedcompress; shrinks the
# embedded footprint by ~60% and decompresses once per Runtime.New.
# -----------------------------------------------------------------------------

# `go generate ./internal/build/components/` runs this.
embed: deno-npm pip-resolve typecheck
	@mkdir -p $(BUILD_EMBED_DIR)
	@echo 'compress (zstd max via tools/embedcompress) → $(BUILD_EMBED_DIR)/'
	go run ./tools/embedcompress $(DIST_DIR)/deno-npm.wasm           $(BUILD_EMBED_DIR)/deno-npm.wasm.zst
	go run ./tools/embedcompress $(DIST_DIR)/pip-resolve.wasm        $(BUILD_EMBED_DIR)/pip-resolve.wasm.zst
	go run ./tools/embedcompress $(DIST_DIR)/tsc.wasm                $(BUILD_EMBED_DIR)/tsc.wasm.zst
	go run ./tools/embedcompress $(DIST_DIR)/typecheck-types.json    $(BUILD_EMBED_DIR)/typecheck-types.json.zst
	@printf '✓  embedded:\n'; ls -lh $(BUILD_EMBED_DIR)/*.zst | awk '{print "    "$$5"  "$$NF}'


# -----------------------------------------------------------------------------
# win-trampoline — native Windows launcher stub (no_std Rust) embedded
# into the particle CLI and appended-to by `particle link`. Built for
# both Windows arches and zstd-compressed into the cmd/particle
# go:embed dirs. Each stub is ~19 KB (≈9 KB compressed).
#
# Not part of `all`: it needs a Windows cross-toolchain the default dev
# container lacks. We cross-compile the *-pc-windows-gnullvm targets
# from Linux/macOS with llvm-mingw (self-contained clang + lld + CRT,
# no sudo): download the release matching your HOST arch from
# https://github.com/mstorsjo/llvm-mingw/releases, extract it, and pass
# its bin/ dir:
#
#   make win-trampoline LLVM_MINGW_BIN=$HOME/llvm-mingw/bin
#
# On a native Windows runner, override the triples to the msvc ones and
# leave LLVM_MINGW_BIN empty to use the default linker:
#
#   make win-trampoline \
#     WIN_TRAMPOLINE_TARGET_AMD64=x86_64-pc-windows-msvc \
#     WIN_TRAMPOLINE_TARGET_ARM64=aarch64-pc-windows-msvc
#
# The matching rustup targets must be installed:
#   rustup target add x86_64-pc-windows-gnullvm aarch64-pc-windows-gnullvm
#
# Like the wasm embeds, the outputs (cmd/particle/winstub/*/*.zst) are
# committed so a plain `go build` works toolchain-free; commit the
# regenerated stubs alongside any components/win-trampoline change.
# -----------------------------------------------------------------------------

WIN_TRAMPOLINE_DIR          := components/win-trampoline
WIN_TRAMPOLINE_CARGO_TARGET := $(CARGO_TARGET_BASE)/win-trampoline
WIN_TRAMPOLINE_TARGET_AMD64 ?= x86_64-pc-windows-gnullvm
WIN_TRAMPOLINE_TARGET_ARM64 ?= aarch64-pc-windows-gnullvm
LLVM_MINGW_BIN              ?=

# When LLVM_MINGW_BIN is set, point each gnullvm target's Rust linker at
# the matching llvm-mingw clang driver (it knows its own CRT sysroot)
# and put the toolchain on PATH so the driver finds ld.lld.
ifneq ($(LLVM_MINGW_BIN),)
WIN_TRAMPOLINE_ENV_AMD64 := PATH="$(LLVM_MINGW_BIN):$$PATH" CARGO_TARGET_X86_64_PC_WINDOWS_GNULLVM_LINKER="$(LLVM_MINGW_BIN)/x86_64-w64-mingw32-clang"
WIN_TRAMPOLINE_ENV_ARM64 := PATH="$(LLVM_MINGW_BIN):$$PATH" CARGO_TARGET_AARCH64_PC_WINDOWS_GNULLVM_LINKER="$(LLVM_MINGW_BIN)/aarch64-w64-mingw32-clang"
endif

win-trampoline:
	@mkdir -p cmd/particle/winstub/amd64 cmd/particle/winstub/arm64 $(WIN_TRAMPOLINE_CARGO_TARGET)
	@echo '[amd64] cargo build --target $(WIN_TRAMPOLINE_TARGET_AMD64) --release'
	$(WIN_TRAMPOLINE_ENV_AMD64) CARGO_TARGET_DIR=$(WIN_TRAMPOLINE_CARGO_TARGET) $(CARGO) build \
	  --manifest-path $(WIN_TRAMPOLINE_DIR)/Cargo.toml \
	  --target $(WIN_TRAMPOLINE_TARGET_AMD64) --release
	go run ./tools/embedcompress \
	  $(WIN_TRAMPOLINE_CARGO_TARGET)/$(WIN_TRAMPOLINE_TARGET_AMD64)/release/trampoline.exe \
	  cmd/particle/winstub/amd64/trampoline.exe.zst
	@echo '[arm64] cargo build --target $(WIN_TRAMPOLINE_TARGET_ARM64) --release'
	$(WIN_TRAMPOLINE_ENV_ARM64) CARGO_TARGET_DIR=$(WIN_TRAMPOLINE_CARGO_TARGET) $(CARGO) build \
	  --manifest-path $(WIN_TRAMPOLINE_DIR)/Cargo.toml \
	  --target $(WIN_TRAMPOLINE_TARGET_ARM64) --release
	go run ./tools/embedcompress \
	  $(WIN_TRAMPOLINE_CARGO_TARGET)/$(WIN_TRAMPOLINE_TARGET_ARM64)/release/trampoline.exe \
	  cmd/particle/winstub/arm64/trampoline.exe.zst
	@printf '✓  win-trampoline embedded:\n'; ls -lh cmd/particle/winstub/*/trampoline.exe.zst | awk '{print "    "$$5"  "$$NF}'

# -----------------------------------------------------------------------------
# Tests
# -----------------------------------------------------------------------------

test: go-test

go-test:
	go test ./...

# -----------------------------------------------------------------------------
# deno-npm.wasm — pure Rust crate, on-workspace target dir is fine.
# -----------------------------------------------------------------------------

deno-npm: | $(RUST_STAMP)
	@mkdir -p $(DIST_DIR)
	cd components/deno-npm && $(CARGO) build --target wasm32-wasip2 --release
	cp components/deno-npm/target/wasm32-wasip2/release/deno_npm_component.wasm \
	   $(DIST_DIR)/deno-npm.wasm
	@printf '✓  '; ls -lh $(DIST_DIR)/deno-npm.wasm | awk '{print $$5"  "$$NF}'

# -----------------------------------------------------------------------------
# pip-resolve.wasm — Python analog of deno-npm: resolves PEP 508 reqs
# from a Particlefile.py's PEP 723 inline metadata block, fetches the
# transitive closure of pure-Python wheels from PyPI.
# -----------------------------------------------------------------------------

PIP_RESOLVE_CARGO_TARGET := $(CARGO_TARGET_BASE)/pip-resolve

pip-resolve: | $(RUST_STAMP)
	@mkdir -p $(DIST_DIR) $(PIP_RESOLVE_CARGO_TARGET)
	CARGO_TARGET_DIR=$(PIP_RESOLVE_CARGO_TARGET) $(CARGO) build \
	  --manifest-path components/pip-resolve/Cargo.toml \
	  --target wasm32-wasip2 --release
	cp $(PIP_RESOLVE_CARGO_TARGET)/wasm32-wasip2/release/pip_resolve_component.wasm \
	   $(DIST_DIR)/pip-resolve.wasm
	@printf '✓  '; ls -lh $(DIST_DIR)/pip-resolve.wasm | awk '{print $$5"  "$$NF}'

# -----------------------------------------------------------------------------
# particle-js-runtime.wasm — TS → esbuild bundle → wasm-rquickjs
# wrapper crate → cargo build → wasm-rquickjs optimize (Wizer pre-init
# bakes QuickJS startup into the artifact).
# -----------------------------------------------------------------------------

JS_RUNTIME_CARGO_TARGET := $(CARGO_TARGET_BASE)/js-runtime

js-runtime: | $(RUST_STAMP) $(WASM_RQUICKJS) $(ESBUILD)
	@mkdir -p $(DIST_DIR) $(JS_RUNTIME_CARGO_TARGET) components/js-runtime/build/wit/deps
	@echo '[1/5] assemble wit/  (runtime.wit + js-runtime.wit, plus shared deps/)'
	cat wit/runtime.wit wit/js-runtime.wit > components/js-runtime/build/wit/world.wit
	cp -R wit/deps/* components/js-runtime/build/wit/deps/
	@echo '[2/5] esbuild  src/runtime.ts  →  build/runtime.js'
	cd components/js-runtime && $(ESBUILD) src/runtime.ts \
	  --bundle --format=esm --target=es2022 --platform=neutral \
	  '--external:wasi:*' '--external:particle:*' '--external:node:*' \
	  --outfile=build/runtime.js
	@echo '[3/5] wasm-rquickjs generate-wrapper-crate'
	rm -rf components/js-runtime/build/crate
	cd components/js-runtime && $(WASM_RQUICKJS) generate-wrapper-crate \
	  --js build/runtime.js --wit build/wit --world runtime --output build/crate
	@echo '[4/5] cargo build --target wasm32-wasip2 --release  (target dir: $(JS_RUNTIME_CARGO_TARGET))'
	CARGO_TARGET_DIR=$(JS_RUNTIME_CARGO_TARGET) $(CARGO) build \
	  --manifest-path components/js-runtime/build/crate/Cargo.toml \
	  --target wasm32-wasip2 --release -j 1
	@echo '[5/5] wasm-rquickjs optimize  (Wizer pre-init)'
	$(WASM_RQUICKJS) optimize \
	  --input  $(JS_RUNTIME_CARGO_TARGET)/wasm32-wasip2/release/runtime.wasm \
	  --output $(DIST_DIR)/particle-js-runtime.wasm
	@printf '✓  '; ls -lh $(DIST_DIR)/particle-js-runtime.wasm | awk '{print $$5"  "$$NF}'

# -----------------------------------------------------------------------------
# typecheck — the build's TypeScript check. The compiler is TypeScript
# 7's own Go code, built here for WASI preview 1 (dist/tsc.wasm), which
# internal/wasip1 runs on watigo. typecheck-types.json holds the
# declarations particle serves it beside the particle's source: the
# @partite-ai/particle* modules and the filtered @types/node
# (build-types.mjs).
#
# tsc.wasm is built from TypeScript's `tsc` Go module, fetched through
# the Go module proxy (and so checked against the Go checksum database,
# as well as against TSC_SUM), with two files of ours laid over it
# (components/typecheck/tsc/):
#
#   - main.go replaces cmd/tsc's: the command line without the language
#     server and API modes TypeScript's own wasm build carries
#   - loc_generated.go replaces internal/diagnostics': English
#     diagnostics only, without 13 translated message catalogs
#
# That makes tsc.wasm 6 MB compressed instead of 12 for
# @typescript/typescript-wasip1-wasm. To move to another TypeScript
# release, set TSC_VERSION to the pseudo-version of its commit
# (`go mod download -json github.com/microsoft/TypeScript/tsc@<commit>`
# prints it and its Sum), and check the overlay against the release's
# cmd/tsc/main.go and internal/diagnostics/loc_generated.go.
# -----------------------------------------------------------------------------

TSC_MODULE   := github.com/microsoft/TypeScript/tsc
# TypeScript 7.1 RC: tag v7.1-rc, commit 75280642094620aaa7fa01077be1f456d0178655.
TSC_VERSION  := v0.0.0-20261203234819-752806420946
TSC_SUM      := h1:6FqLFB+3YJkY6nt+jNVvyvdAwI37586FFypwAmYqQfY=
TSC_BUILD    := $(CARGO_TARGET_BASE)/tsc-$(TSC_VERSION)
# The system files cmd/tsc's main needs; the rest of cmd/tsc is the
# language server and API.
TSC_CMD_FILES := sys.go platform.go platform_wasip1.go isprocessalive_other.go isprocessalive_unix.go

typecheck:
	@command -v npm >/dev/null || { echo 'npm not found: install Node.js' >&2; exit 1; }
	@mkdir -p $(DIST_DIR) $(TSC_BUILD)
	@echo '[1/3] fetch TypeScript $(TSC_VERSION) and build tsc.wasm'
	@info=$$(cd $(TSC_BUILD) && GOFLAGS=-mod=mod go mod download -json $(TSC_MODULE)@$(TSC_VERSION)) || { echo "$$info" >&2; exit 1; }; \
	  sum=$$(printf '%s\n' "$$info" | sed -n 's/^[[:space:]]*"Sum": "\(.*\)",$$/\1/p'); \
	  dir=$$(printf '%s\n' "$$info" | sed -n 's/^[[:space:]]*"Dir": "\(.*\)",$$/\1/p'); \
	  [ "$$sum" = '$(TSC_SUM)' ] || { echo "$(TSC_MODULE)@$(TSC_VERSION): sum $$sum, want $(TSC_SUM)" >&2; exit 1; }; \
	  rm -rf $(TSC_BUILD)/src && cp -R "$$dir" $(TSC_BUILD)/src && chmod -R u+w $(TSC_BUILD)/src
	mkdir -p $(TSC_BUILD)/src/cmd/particle-tsc
	cd $(TSC_BUILD)/src/cmd/tsc && cp $(TSC_CMD_FILES) ../particle-tsc/
	cp components/typecheck/tsc/main.go $(TSC_BUILD)/src/cmd/particle-tsc/main.go
	cp components/typecheck/tsc/loc_generated.go $(TSC_BUILD)/src/internal/diagnostics/loc_generated.go
	rm -f $(TSC_BUILD)/src/internal/diagnostics/loc/*.json.gz
	cd $(TSC_BUILD)/src && GOOS=wasip1 GOARCH=wasm GOFLAGS=-mod=mod go build -tags particle_tsc -trimpath -ldflags='-s -w' \
	  -o $(CURDIR)/$(DIST_DIR)/tsc.wasm ./cmd/particle-tsc
	cd components/typecheck && npm ci --no-bin-links --no-audit --no-fund
	@echo '[2/3] generate src/particle-globals.d.ts and build/typecheck-types.json'
	cd components/typecheck && node build-particle-globals.mjs
	cd components/typecheck && node build-types.mjs
	@echo '[3/3] copy the type declarations to $(DIST_DIR)/'
	cp components/typecheck/build/typecheck-types.json $(DIST_DIR)/typecheck-types.json
	@printf '✓  '; ls -lh $(DIST_DIR)/tsc.wasm $(DIST_DIR)/typecheck-types.json | awk '{print $$5"  "$$NF}'

# -----------------------------------------------------------------------------
# wasm-example — native-WASM particle test fixture. Tiny Rust component
# (~100KB) that implements particle:runtime directly, no JS/Python
# engine in the picture. The build and runtime test suites use it to
# exercise the `particle build --component` path.
# -----------------------------------------------------------------------------

WASM_EXAMPLE_CARGO_TARGET := $(CARGO_TARGET_BASE)/wasm-example

wasm-example: | $(RUST_STAMP)
	@mkdir -p components/wasm-example/wit/deps $(WASM_EXAMPLE_CARGO_TARGET)
	@echo '[1/2] assemble wit/  (runtime.wit + wasm-particle.wit, plus shared deps/)'
	cat wit/runtime.wit wit/wasm-particle.wit > components/wasm-example/wit/world.wit
	cp -R wit/deps/* components/wasm-example/wit/deps/
	@echo '[2/2] cargo build --target wasm32-wasip2 --release  (target dir: $(WASM_EXAMPLE_CARGO_TARGET))'
	CARGO_TARGET_DIR=$(WASM_EXAMPLE_CARGO_TARGET) $(CARGO) build \
	  --manifest-path components/wasm-example/Cargo.toml \
	  --target wasm32-wasip2 --release
	@printf '✓  '; ls -lh $(WASM_EXAMPLE_CARGO_TARGET)/wasm32-wasip2/release/wasm_example_component.wasm | awk '{print $$5"  "$$NF}'

# =============================================================================
# python-lib — CPython as a wasm32-wasip2 library
# =============================================================================
# Builds stock CPython (python.org source release) into
# libpython$(PYTHON_MINOR).{a,so}. Mirrors componentize-py's build.rs
# (bytecodealliance/componentize-py@main, maybe_make_cpython):
#
#   1. download the CPython source release + zlib + sqlite (cached
#      under $(CACHE_DIR) — these survive `make clean`)
#   2. build a native host Python (--with-build-python for step 4)
#   3. build zlib + sqlite as static libs into cpython/builddir/wasi/deps
#   4. configure CPython via Tools/wasm/wasi-env, write Modules/Setup.local
#      to force-enable _sqlite3 (configure can't auto-detect it
#      cross-compiling), then `make build_all install`
#   5. hand-link libpython$(PYTHON_MINOR).so via --whole-archive + the
#      HACL/mpdec/expat/zlib/sqlite static libs + wasi-emulated-* shims
#
# Each Python version the runtime supports is described by PYTHON_<minor>_*
# below; PYTHON picks the one a target builds (default: the newest,
# which is the one embedded). Every version builds into its own dirs.
#
#   _VERSION      the CPython release (or fork revision's version)
#   _BUILD        the runtime build number: bump it to publish a new
#                 build of the same version, after adding a patch, say
#   _URL/_SHA256  the source tarball, and _SRCDIR its top directory
#   _CONFIG_SITE  configure's site file, relative to the source tree
#   _CONFIGURE    extra configure flags; _ENV, extra configure env
#
# Patches in components/python-runtime/patches/<minor>/*.patch are
# applied to the source, in name order, with `patch -p1`.
#
# Adding a version: add its block, and add it to PYTHON_VERSIONS (the
# last one is embedded). Check that the new source's
# Platforms/WASI/config.toml's wasi-sdk (3.15.3 names 33; it builds
# with $(WASI_SDK_VERSION) too).

PYTHON_VERSIONS := 3.14 3.15
PYTHON_EMBEDDED := $(lastword $(PYTHON_VERSIONS))
# RUNTIME=python/3.14 (see runtime-dir) is another way to say PYTHON=3.14.
ifeq ($(firstword $(subst /, ,$(RUNTIME))),python)
PYTHON ?= $(word 2,$(subst /, ,$(RUNTIME)))
endif
PYTHON          ?= $(PYTHON_EMBEDDED)

# 3.15: stock CPython. WASI dynamic linking (for native extensions'
# dlopen) is upstream as of 3.15. configure insists on a HOSTRUNNER when
# cross-compiling to WASI; the build itself never runs the wasm
# interpreter (only `make test` and pythoninfo would), so wasmtime
# needn't be installed. --without-system-libmpdec builds _decimal
# against the bundled libmpdec, which the .so link pulls in.
PYTHON_3.15_VERSION     := 3.15.3
PYTHON_3.15_BUILD       := 1
PYTHON_3.15_URL         := https://www.python.org/ftp/python/3.15.3/Python-3.15.3.tgz
PYTHON_3.15_SHA256      := c2ff884704a084b8c9ef7b63f4ab2f1c533901fad36be52cfac6835be8e6baf6
PYTHON_3.15_SRCDIR      := Python-3.15.3
PYTHON_3.15_CONFIG_SITE := Platforms/WASI/config.site-wasm32-wasi
PYTHON_3.15_CONFIGURE   := --enable-wasm-dynamic-linking --without-system-libmpdec
PYTHON_3.15_ENV         := HOSTRUNNER=wasmtime

# 3.14: dicej's fork, which adds the WASI dynamic linking 3.14 lacks
# (what componentize-py built 3.14 from).
PYTHON_3.14_REV         := 0e13686da8bb881b059d35e23c32bcd2e6440099
PYTHON_3.14_VERSION     := 3.14.0
PYTHON_3.14_BUILD       := 1
PYTHON_3.14_URL         := https://github.com/dicej/cpython/archive/$(PYTHON_3.14_REV).tar.gz
PYTHON_3.14_SHA256      := 8d42591ce8bed8a873ff7165fea6dfa46309ca32bd5cd8d5fc1b639d59c49a2f
PYTHON_3.14_SRCDIR      := cpython-$(PYTHON_3.14_REV)
PYTHON_3.14_CONFIG_SITE := Tools/wasm/wasi/config.site-wasm32-wasi
PYTHON_3.14_CONFIGURE   :=
PYTHON_3.14_ENV         :=

ifeq ($(PYTHON_$(PYTHON)_VERSION),)
$(error PYTHON=$(PYTHON): no such Python runtime (have: $(PYTHON_VERSIONS)))
endif

PYTHON_MINOR       := $(PYTHON)
PYTHON_VERSION     := $(PYTHON_$(PYTHON)_VERSION)
PYTHON_BUILD       := $(PYTHON_$(PYTHON)_BUILD)
PYTHON_PATCHES     := $(sort $(wildcard components/python-runtime/patches/$(PYTHON)/*.patch))
ZLIB_VERSION      := 1.3.1
SQLITE_VERSION    := 3510200
SQLITE_YEAR       := 2026

# Source archive cache — survives `make clean`. Cache key = upstream
# version, so `make clean && make python-lib` reuses the tarballs.
CACHE_DIR         := $(PARTICLE_CACHE)/cpython-build
CPYTHON_TARBALL   := $(CACHE_DIR)/$(notdir $(PYTHON_$(PYTHON)_URL))
ZLIB_TARBALL      := $(CACHE_DIR)/zlib-$(ZLIB_VERSION).tar.gz
SQLITE_TARBALL    := $(CACHE_DIR)/sqlite-autoconf-$(SQLITE_VERSION).tar.gz

PYBUILD_DIR        := $(CARGO_TARGET_BASE)/cpython-$(PYTHON_VERSION)-b$(PYTHON_BUILD)-wasi-sdk-$(WASI_SDK_VERSION)
CPYTHON_SRC        := $(PYBUILD_DIR)/cpython
ZLIB_SRC           := $(PYBUILD_DIR)/zlib-$(ZLIB_VERSION)
SQLITE_SRC         := $(PYBUILD_DIR)/sqlite-autoconf-$(SQLITE_VERSION)
CPYTHON_NATIVE_DIR := $(CPYTHON_SRC)/builddir/build
CPYTHON_WASI_DIR   := $(CPYTHON_SRC)/builddir/wasi
CPYTHON_DEPS_DIR   := $(CPYTHON_WASI_DIR)/deps
PYTHON_LIB_SO      := $(CPYTHON_WASI_DIR)/libpython$(PYTHON_MINOR).so

# The native build's interpreter. CPython names it python.exe on a
# case-insensitive filesystem (macOS by default) so it can't collide
# with the Python/ source dir; host-python is a wrapper that hides
# which one we got.
HOST_PYTHON        := $(CPYTHON_NATIVE_DIR)/host-python

# CFLAGS/LDFLAGS for the static C deps (zlib, sqlite): wasm32-wasip2,
# like CPython. (wasi-sdk 35 dropped the wasm32-wasi alias they used.)
DEPS_CFLAGS    := --target=wasm32-wasip2 --sysroot=$(WASI_SYSROOT) -D_WASI_EMULATED_SIGNAL -fPIC
DEPS_LDFLAGS   := --target=wasm32-wasip2 --sysroot=$(WASI_SYSROOT) -L$(WASI_SYSROOT)/lib -lwasi-emulated-signal
SQLITE_CFLAGS  := --target=wasm32-wasip2 --sysroot=$(WASI_SYSROOT) -D_WASI_EMULATED_SIGNAL -D_WASI_EMULATED_PROCESS_CLOCKS -fPIC -O2 -DSQLITE_OMIT_WAL -DSQLITE_OMIT_LOAD_EXTENSION -DSQLITE_OMIT_LOCALTIME -DSQLITE_OMIT_RANDOMNESS -DSQLITE_OMIT_SHARED_CACHE
SQLITE_LDFLAGS := --target=wasm32-wasip2 --sysroot=$(WASI_SYSROOT) -L$(WASI_SYSROOT)/lib

# libffi (components/libffi), for CPython's _ctypes and for cffi: built
# once per wasi-sdk, whatever the Python version. libffi.so is the
# engine's; libffi.a (lib/, on its own so a static link finds it) is for
# configure's checks and python.wasm, which link statically.
LIBFFI_DIR     := $(CARGO_TARGET_BASE)/libffi-wasi-sdk-$(WASI_SDK_VERSION)
LIBFFI_INCLUDE := $(CURDIR)/components/libffi/include
LIBFFI_SRCS    := $(wildcard components/libffi/src/*.c)
LIBFFI_HEADERS := $(wildcard components/libffi/include/*.h components/libffi/src/*.h)
LIBFFI_OBJS    := $(patsubst components/libffi/src/%.c,$(LIBFFI_DIR)/obj/%.o,$(LIBFFI_SRCS))
LIBFFI_A       := $(LIBFFI_DIR)/lib/libffi.a
LIBFFI_SO      := $(LIBFFI_DIR)/libffi.so
LIBDL_SO       := $(CARGO_TARGET_BASE)/libdl-wasi-sdk-$(WASI_SDK_VERSION)/libdl.so
# Replaces wasi-sdk's libwasi-emulated-mman.so (same API, plus msync and
# writing shared file mappings back), for CPython's mmap module.
LIBMMAN_DIR    := $(CARGO_TARGET_BASE)/libmman-wasi-sdk-$(WASI_SDK_VERSION)
LIBMMAN_SO     := $(LIBMMAN_DIR)/libwasi-emulated-mman.so
LIBMMAN_A      := $(LIBMMAN_DIR)/lib/libwasi-emulated-mman.a

# sha256 of a file, on Linux (sha256sum) or macOS (shasum).
SHA256 = $$( { command -v sha256sum >/dev/null && sha256sum $(1) || shasum -a 256 $(1); } | awk '{print $$1}')

python-lib: $(PYTHON_LIB_SO)
	@printf '✓  '; ls -lh $(PYTHON_LIB_SO) | awk '{print $$5"  "$$NF}'

# ---- source downloads (cached) ----

$(CPYTHON_TARBALL):
	@mkdir -p $(CACHE_DIR)
	curl -fsSL -o $@.tmp $(PYTHON_$(PYTHON)_URL)
	@got=$(call SHA256,$@.tmp); [ "$$got" = '$(PYTHON_$(PYTHON)_SHA256)' ] || { \
	  echo "$(notdir $@): sha256 $$got, expected $(PYTHON_$(PYTHON)_SHA256)" >&2; rm -f $@.tmp; exit 1; }
	mv $@.tmp $@

$(ZLIB_TARBALL):
	@mkdir -p $(CACHE_DIR)
	curl -fsSL -o $@.tmp \
	  https://github.com/madler/zlib/releases/download/v$(ZLIB_VERSION)/zlib-$(ZLIB_VERSION).tar.gz
	mv $@.tmp $@

$(SQLITE_TARBALL):
	@mkdir -p $(CACHE_DIR)
	curl -fsSL -o $@.tmp \
	  https://sqlite.org/$(SQLITE_YEAR)/sqlite-autoconf-$(SQLITE_VERSION).tar.gz
	mv $@.tmp $@

# ---- extract ----

$(CPYTHON_SRC)/configure: $(CPYTHON_TARBALL) $(PYTHON_PATCHES)
	@mkdir -p $(PYBUILD_DIR)
	rm -rf $(CPYTHON_SRC) $(PYBUILD_DIR)/$(PYTHON_$(PYTHON)_SRCDIR)
	tar -xzf $(CPYTHON_TARBALL) -C $(PYBUILD_DIR)
	mv $(PYBUILD_DIR)/$(PYTHON_$(PYTHON)_SRCDIR) $(CPYTHON_SRC)
	@set -e; for p in $(abspath $(PYTHON_PATCHES)); do \
	  echo "patch $$p"; patch -d $(CPYTHON_SRC) -p1 --no-backup-if-mismatch < $$p; \
	done
	touch $@

$(ZLIB_SRC)/configure: $(ZLIB_TARBALL)
	@mkdir -p $(PYBUILD_DIR)
	rm -rf $(ZLIB_SRC)
	tar -xzf $(ZLIB_TARBALL) -C $(PYBUILD_DIR)
	touch $@

$(SQLITE_SRC)/configure: $(SQLITE_TARBALL)
	@mkdir -p $(PYBUILD_DIR)
	rm -rf $(SQLITE_SRC)
	tar -xzf $(SQLITE_TARBALL) -C $(PYBUILD_DIR)
	touch $@

# ---- native host Python (build interpreter for the cross-build) ----

$(HOST_PYTHON): $(CPYTHON_SRC)/configure
	@mkdir -p $(CPYTHON_NATIVE_DIR)
	cd $(CPYTHON_NATIVE_DIR) && ../../configure --prefix=$(CPYTHON_NATIVE_DIR)/install
	$(MAKE) -C $(CPYTHON_NATIVE_DIR)
	@set -e; exe=python; [ -f $(CPYTHON_NATIVE_DIR)/python.exe ] && exe=python.exe; \
	  printf '#!/bin/sh\nexec "%s/%s" "$$@"\n' '$(CPYTHON_NATIVE_DIR)' $$exe > $@.tmp; \
	  chmod +x $@.tmp; mv $@.tmp $@

# ---- zlib (static, into wasi deps dir) ----
#
# CHOST keeps zlib's configure from detecting the build machine (on
# macOS it would switch to Apple's libtool as the archiver).

$(CPYTHON_DEPS_DIR)/lib/libz.a: $(ZLIB_SRC)/configure $(CPYTHON_SRC)/configure | $(WASI_SDK_CLANG)
	@mkdir -p $(CPYTHON_DEPS_DIR)
	cd $(ZLIB_SRC) && \
	  CHOST=wasm32-wasi \
	  AR=$(WASI_SDK_PATH)/bin/ar \
	  CC=$(WASI_SDK_PATH)/bin/clang \
	  RANLIB=$(WASI_SDK_PATH)/bin/ranlib \
	  CFLAGS='$(DEPS_CFLAGS)' \
	  LDFLAGS='$(DEPS_LDFLAGS)' \
	  ./configure --static --prefix=$(CPYTHON_DEPS_DIR)
	$(MAKE) -C $(ZLIB_SRC) \
	  AR=$(WASI_SDK_PATH)/bin/ar \
	  ARFLAGS=rcs \
	  CC=$(WASI_SDK_PATH)/bin/clang \
	  RANLIB=$(WASI_SDK_PATH)/bin/ranlib \
	  CFLAGS='$(DEPS_CFLAGS)' \
	  LDFLAGS='$(DEPS_LDFLAGS)' \
	  static install

# ---- sqlite (static, into wasi deps dir) ----

$(CPYTHON_DEPS_DIR)/lib/libsqlite3.a: $(SQLITE_SRC)/configure $(CPYTHON_SRC)/configure | $(WASI_SDK_CLANG)
	@mkdir -p $(CPYTHON_DEPS_DIR)/lib $(CPYTHON_DEPS_DIR)/include
	cd $(SQLITE_SRC) && \
	  AR=$(WASI_SDK_PATH)/bin/ar \
	  CC=$(WASI_SDK_PATH)/bin/clang \
	  RANLIB=$(WASI_SDK_PATH)/bin/ranlib \
	  CFLAGS='$(SQLITE_CFLAGS)' \
	  LDFLAGS='$(SQLITE_LDFLAGS)' \
	  ./configure --host=wasm32-wasi --prefix=$(CPYTHON_DEPS_DIR) \
	    --disable-shared --enable-static \
	    --disable-readline --disable-threadsafe --disable-load-extension
	$(MAKE) -C $(SQLITE_SRC) \
	  AR=$(WASI_SDK_PATH)/bin/ar \
	  ARFLAGS=rcs \
	  CC=$(WASI_SDK_PATH)/bin/clang \
	  RANLIB=$(WASI_SDK_PATH)/bin/ranlib \
	  CFLAGS='$(SQLITE_CFLAGS)' \
	  libsqlite3.a
	cp $(SQLITE_SRC)/libsqlite3.a $@
	cp $(SQLITE_SRC)/sqlite3.h $(CPYTHON_DEPS_DIR)/include/sqlite3.h
	@if [ -f $(SQLITE_SRC)/sqlite3ext.h ]; then \
	   cp $(SQLITE_SRC)/sqlite3ext.h $(CPYTHON_DEPS_DIR)/include/sqlite3ext.h; \
	 fi

# ---- CPython wasi cross-build ----
#
# Setup.local is written BEFORE configure, which turns it into the
# Makefile's module rules (written after, make can miss that it changed).
# The `_sqlite3` line lists the extension's source files because
# configure won't auto-wire them when cross-compiling.
# mmap: CPython leaves it out on WASI; it's built against the engine's
# libwasi-emulated-mman.so (components/libmman), which libpython links.
#
# The site file, flags and env that differ by version are PYTHON_<minor>_*.

$(CPYTHON_WASI_DIR)/libpython$(PYTHON_MINOR).a: \
    $(CPYTHON_SRC)/configure \
    $(HOST_PYTHON) \
    $(CPYTHON_DEPS_DIR)/lib/libz.a \
    $(CPYTHON_DEPS_DIR)/lib/libsqlite3.a \
    $(LIBFFI_A) \
    $(LIBMMAN_A) \
    | $(WASI_SDK_CLANG)
	@mkdir -p $(CPYTHON_WASI_DIR)/Modules
	@printf '%s\n' '_sqlite3 _sqlite/blob.c _sqlite/connection.c _sqlite/cursor.c _sqlite/microprotocols.c _sqlite/module.c _sqlite/prepare_protocol.c _sqlite/row.c _sqlite/statement.c _sqlite/util.c -I$(CPYTHON_DEPS_DIR)/include -L$(CPYTHON_DEPS_DIR)/lib -lsqlite3' \
	  'mmap mmapmodule.c -D_WASI_EMULATED_MMAN -L$(LIBMMAN_DIR)/lib -lwasi-emulated-mman' \
	  > $(CPYTHON_WASI_DIR)/Modules/Setup.local
	cd $(CPYTHON_WASI_DIR) && \
	  CONFIG_SITE=../../$(PYTHON_$(PYTHON)_CONFIG_SITE) \
	  $(PYTHON_$(PYTHON)_ENV) \
	  WASI_SDK_PATH=$(WASI_SDK_PATH) \
	  LIBFFI_CFLAGS='-I$(LIBFFI_INCLUDE)' \
	  LIBFFI_LIBS='-L$(LIBFFI_DIR)/lib -lffi' \
	  CFLAGS='--target=wasm32-wasip2 -fPIC -I$(CPYTHON_DEPS_DIR)/include' \
	  LDFLAGS='--target=wasm32-wasip2 -L$(CPYTHON_DEPS_DIR)/lib' \
	  ../../Tools/wasm/wasi-env ../../configure -C \
	    --host=wasm32-unknown-wasip2 \
	    --build=$$(../../config.guess) \
	    --with-build-python=$(HOST_PYTHON) \
	    --prefix=$(CPYTHON_WASI_DIR)/install \
	    --disable-test-modules \
	    --enable-ipv6 \
	    $(PYTHON_$(PYTHON)_CONFIGURE)
	$(MAKE) -C $(CPYTHON_WASI_DIR) build_all install

# ---- libpython$(PYTHON_MINOR).so (hand-linked, --whole-archive) ----

$(PYTHON_LIB_SO): $(CPYTHON_WASI_DIR)/libpython$(PYTHON_MINOR).a $(LIBFFI_SO) $(LIBMMAN_SO)
	$(WASI_SDK_PATH)/bin/clang \
	  --target=wasm32-wasip2 -shared -o $@ \
	  -Wl,--whole-archive $(CPYTHON_WASI_DIR)/libpython$(PYTHON_MINOR).a -Wl,--no-whole-archive \
	  $(CPYTHON_WASI_DIR)/Modules/_hacl/libHacl_HMAC.a \
	  $(CPYTHON_WASI_DIR)/Modules/_hacl/libHacl_Hash_BLAKE2.a \
	  $(CPYTHON_WASI_DIR)/Modules/_hacl/libHacl_Hash_MD5.a \
	  $(CPYTHON_WASI_DIR)/Modules/_hacl/libHacl_Hash_SHA1.a \
	  $(CPYTHON_WASI_DIR)/Modules/_hacl/libHacl_Hash_SHA2.a \
	  $(CPYTHON_WASI_DIR)/Modules/_hacl/libHacl_Hash_SHA3.a \
	  $(CPYTHON_WASI_DIR)/Modules/_decimal/libmpdec/libmpdec.a \
	  $(CPYTHON_WASI_DIR)/Modules/expat/libexpat.a \
	  $(CPYTHON_DEPS_DIR)/lib/libz.a \
	  $(CPYTHON_DEPS_DIR)/lib/libsqlite3.a \
	  -lwasi-emulated-signal -lwasi-emulated-getpid -lwasi-emulated-process-clocks -ldl \
	  -L$(LIBFFI_DIR) -l:libffi.so -L$(LIBMMAN_DIR) -l:libwasi-emulated-mman.so

# =============================================================================
# python-runtime — the Python engine, as modules: dist/python-engine/
# =============================================================================
# The engine is not one component. It is the modules a particle's native
# libraries link with — main.wasm, libpython$(PYTHON_MINOR).so, libc.so, libffi.so,
# wasi-emulated-* — and engine.json, which lists them. particle-link
# (components/particle-link) links them with a particle's libraries, and
# wit-component's own libdl.so, into a component, at the particle's
# first run: see
# runtime/python_engine.go. main.wasm is a wit-bindgen-driven Rust crate
# that exports particle:runtime/{tools,health,manifest} and dispatches
# into a Python bootstrap module via the CPython C API (through PyO3).
#
# The engine also provides the C++ runtime, wasi-sdk's exceptions build
# of libc++, libc++abi and libunwind (eh/), as shared libraries: C++
# extensions link against them rather than each carrying a copy, and
# share one exception tag, so an exception thrown in one module can be
# caught in another. They're linked only into particles whose libraries
# need them ("on_demand" in engine.json).
#
# Pass `KEEP_DEBUG=1` to keep the modules' DWARF (libpython alone has
# ~21MB of it).
# =============================================================================

PYTHON_RUNTIME_CARGO_TARGET := $(CARGO_TARGET_BASE)/python-runtime-$(PYTHON)
PYTHON_RUNTIME_STATICLIB    := $(PYTHON_RUNTIME_CARGO_TARGET)/wasm32-wasip2/release/libpython_runtime.a
PYTHON_RUNTIME_MAIN_WASM    := $(PYTHON_RUNTIME_CARGO_TARGET)/main.wasm
PYTHON_RUNTIME_STUBS_O      := $(PYTHON_RUNTIME_CARGO_TARGET)/stubs.o
PYTHON_RUNTIME_LIBFFI_SO    := $(LIBFFI_SO)
PYTHON_ENGINE_DIR           := $(DIST_DIR)/python-engine-$(PYTHON)

# The engine's libraries that are linked only when a particle's
# libraries need them (by NEEDED, directly or not); not dlopen-able.
PYTHON_ENGINE_ON_DEMAND := \
  libc++.so=$(WASI_SYSROOT_SHARED)/eh/libc++.so \
  libc++abi.so=$(WASI_SYSROOT_SHARED)/eh/libc++abi.so \
  libunwind.so=$(WASI_SYSROOT_SHARED)/eh/libunwind.so

# The engine's libraries: dlopen name=file. main.wasm is the engine's
# main module.
PYTHON_ENGINE_LIBRARIES := \
  libpython$(PYTHON_MINOR).so=$(PYTHON_LIB_SO) \
  libc.so=$(WASI_SYSROOT_SHARED)/libc.so \
  libffi.so=$(PYTHON_RUNTIME_LIBFFI_SO) \
  libdl.so=$(LIBDL_SO) \
  libwasi-emulated-signal.so=$(WASI_SYSROOT_SHARED)/libwasi-emulated-signal.so \
  libwasi-emulated-getpid.so=$(WASI_SYSROOT_SHARED)/libwasi-emulated-getpid.so \
  libwasi-emulated-process-clocks.so=$(WASI_SYSROOT_SHARED)/libwasi-emulated-process-clocks.so \
  libwasi-emulated-mman.so=$(LIBMMAN_SO) \
  $(PYTHON_ENGINE_ON_DEMAND)

# PyO3 cross-compile config. There's no wasm32 Python for pyo3's build
# script to introspect, so we tell it the interpreter it builds against:
# a shared (not abi3) libpython$(PYTHON_MINOR). suppress_build_script_link_lines:
# the main.wasm link below adds -lpython itself. Generated so it can't
# drift from PYTHON; each version has its own.
PYO3_CONFIG_FILE_ABS := $(abspath $(PYTHON_RUNTIME_CARGO_TARGET))/pyo3-cpython-$(PYTHON_MINOR).txt

$(PYO3_CONFIG_FILE_ABS):
	@mkdir -p $(@D)
	printf '%s\n' implementation=CPython version=$(PYTHON_MINOR) shared=true abi3=false \
	  build_flags= suppress_build_script_link_lines=true > $@

python-runtime: $(PYTHON_ENGINE_DIR)/engine.json

# ---- main.wasm: the Rust crate as a staticlib ----
# Stages wit/  (runtime.wit + python-runtime.wit + shared deps/) so
# wit_bindgen::generate!() in lib.rs can read it. RUSTFLAGS=PIC: the
# prebuilt wasm32-wasip2 rlibs are PIC-compatible.

$(PYTHON_RUNTIME_STATICLIB): $(PYTHON_LIB_SO) \
    components/python-runtime/Cargo.toml \
    components/python-runtime/Cargo.lock \
    components/python-runtime/src/lib.rs \
    components/python-runtime/src/host_module.rs \
    components/python-runtime/src/async_http.rs \
    components/python-runtime/build.rs \
    $(PYO3_CONFIG_FILE_ABS) \
    wit/runtime.wit wit/python-runtime.wit \
    | $(RUST_STAMP)
	@mkdir -p $(DIST_DIR) $(PYTHON_RUNTIME_CARGO_TARGET) components/python-runtime/wit/deps
	cat wit/runtime.wit wit/python-runtime.wit > components/python-runtime/wit/world.wit
	cp -R wit/deps/* components/python-runtime/wit/deps/ 2>/dev/null || true
	RUSTFLAGS='-C relocation-model=pic' \
	CARGO_TARGET_DIR=$(PYTHON_RUNTIME_CARGO_TARGET) \
	PYO3_CONFIG_FILE=$(PYO3_CONFIG_FILE_ABS) \
	WASI_SDK_PATH=$(WASI_SDK_PATH) \
	  $(CARGO) build \
	    --manifest-path components/python-runtime/Cargo.toml \
	    --target wasm32-wasip2 --release -j 1
	@printf '✓  staticlib: '; ls -lh $@ | awk '{print $$5"  "$$NF}'

# stubs.c plugs the _CLOCK_*_CPUTIME_ID gap that libstd's wasi-pal
# leaves open on wasip2.
$(PYTHON_RUNTIME_STUBS_O): components/python-runtime/src/stubs.c | $(WASI_SDK_CLANG)
	@mkdir -p $(@D)
	$(WASI_SDK_PATH)/bin/clang --target=wasm32-wasip2 -fPIC -O2 -c $< -o $@

# Rust staticlib (with libstd's bundled wasi-libc) + the stubs object,
# dynamic deps on libpython$(PYTHON_MINOR).so and libc.so via -lpython$(PYTHON_MINOR) / -lc
# (dylink.0 NEEDED entries). --whole-archive on the staticlib so wasm-ld
# doesn't strip our WIT export shims as "unused" — they're called
# through the canonical ABI machinery, not from any Rust function in
# the .a.
#
# Exports: the staticlib's global, default-visibility, unmangled symbols
# (the WIT export shims and their cabi_post_*, cabi_realloc*,
# PyInit__runtime_host, the stubs.o globals), not --export-dynamic.
# --shared implies --export-dynamic, which would export every Rust
# symbol too (~2,600 of them) and keep all of libstd live — including
# its wit-bindgen rt::async_support, whose component-model-async imports
# (`waitable-set-*`, `context-get/set`, ...) watigo rejects. Nothing
# imports from main.wasm: libpython, libc and native extensions resolve
# against each other. wasm-ld still exports the few Rust symbols reached
# through the GOT (vtables, statics); the loader needs those for
# relocations.
PYTHON_RUNTIME_EXPORTS = $$($(WASI_SDK_PATH)/bin/llvm-objdump -t $(PYTHON_RUNTIME_STATICLIB) $(PYTHON_RUNTIME_STUBS_O) \
    | grep -E '^[0-9a-f]+ g' | grep -v '\.hidden' | awk '{print $$NF}' \
    | grep -vE '^(_ZN|_R)' | sort -u | sed 's/^/-Wl,--export=/')

$(PYTHON_RUNTIME_MAIN_WASM): $(PYTHON_RUNTIME_STATICLIB) $(PYTHON_RUNTIME_STUBS_O) $(PYTHON_LIB_SO)
	$(WASI_SDK_PATH)/bin/clang \
	  --target=wasm32-wasip2 -fPIC \
	  -nostdlib -nodefaultlibs \
	  -Wl,--shared \
	  -Wl,--no-entry \
	  -Wl,--no-export-dynamic \
	  -Wl,--export=cabi_realloc \
	  $(PYTHON_RUNTIME_EXPORTS) \
	  -Wl,--unresolved-symbols=import-dynamic \
	  -Wl,--allow-undefined \
	  -Wl,--gc-sections \
	  -Wl,--whole-archive $(PYTHON_RUNTIME_STATICLIB) -Wl,--no-whole-archive \
	  $(PYTHON_RUNTIME_STUBS_O) \
	  -L$(CPYTHON_WASI_DIR) -lpython$(PYTHON_MINOR) \
	  -L$(WASI_SYSROOT_SHARED) -lc \
	  -o $@
	@printf '✓  main.wasm: '; ls -lh $@ | awk '{print $$5"  "$$NF}'

# ---- libdl.so (components/libdl): dlopen/dlsym over the linked libraries ----
$(LIBDL_SO): components/libdl/libdl.c | $(WASI_SDK_CLANG)
	@mkdir -p $(@D)
	$(WASI_SDK_PATH)/bin/clang --target=wasm32-wasip2 -fPIC -fvisibility=default -O2 -Wall -Wextra \
	  -shared -Wl,--unresolved-symbols=import-dynamic $< -o $@

# ---- libwasi-emulated-mman.so (components/libmman) ----
# The .a (lib/, so it's found before the sysroot's) is for python.wasm.
$(LIBMMAN_DIR)/mman.o: components/libmman/mman.c | $(WASI_SDK_CLANG)
	@mkdir -p $(@D)
	$(WASI_SDK_PATH)/bin/clang --target=wasm32-wasip2 -fPIC -O2 -Wall -Wextra -c $< -o $@

$(LIBMMAN_SO): $(LIBMMAN_DIR)/mman.o
	$(WASI_SDK_PATH)/bin/clang --target=wasm32-wasip2 -shared $< -o $@

$(LIBMMAN_A): $(LIBMMAN_DIR)/mman.o
	@mkdir -p $(@D)
	rm -f $@
	$(WASI_SDK_PATH)/bin/ar rcs $@ $<

# ---- libffi (components/libffi) ----
# -fvisibility=default: libffi.so exports its API (clang's wasm default
# is hidden); libffi's internals are FFI_HIDDEN. ffi_dispatch.c is
# generated: go run ./tools/ffidispatch > components/libffi/src/ffi_dispatch.c
$(LIBFFI_DIR)/obj/%.o: components/libffi/src/%.c $(LIBFFI_HEADERS) | $(WASI_SDK_CLANG)
	@mkdir -p $(@D)
	$(WASI_SDK_PATH)/bin/clang --target=wasm32-wasip2 -fPIC -fvisibility=default -O2 \
	  -Wall -Wno-unused-parameter -DFFI_BUILDING -I$(LIBFFI_INCLUDE) -c $< -o $@

$(LIBFFI_A): $(LIBFFI_OBJS)
	@mkdir -p $(@D)
	rm -f $@
	$(WASI_SDK_PATH)/bin/ar rcs $@ $^

$(LIBFFI_SO): $(LIBFFI_OBJS)
	$(WASI_SDK_PATH)/bin/clang --target=wasm32-wasip2 -shared $^ -o $@

# ---- dist/python-engine/: the modules, stripped, and engine.json ----
$(PYTHON_ENGINE_DIR)/engine.json: $(PYTHON_RUNTIME_MAIN_WASM) $(PYTHON_RUNTIME_LIBFFI_SO) $(LIBDL_SO) $(LIBMMAN_SO) $(PYTHON_LIB_SO) \
    $(foreach f,$(PYTHON_ENGINE_ON_DEMAND),$(lastword $(subst =, ,$(f)))) | $(WASM_TOOLS)
	rm -rf $(PYTHON_ENGINE_DIR)
	@mkdir -p $(PYTHON_ENGINE_DIR)
	@set -e; for f in main.wasm=$(PYTHON_RUNTIME_MAIN_WASM) $(PYTHON_ENGINE_LIBRARIES); do \
	  name=$${f%%=*}; src=$${f#*=}; \
	  if [ "$(KEEP_DEBUG)" = 1 ]; then cp $$src $(PYTHON_ENGINE_DIR)/$$name; \
	  else $(WASM_TOOLS) strip $$src -o $(PYTHON_ENGINE_DIR)/$$name; fi; \
	done
	@set -e; { \
	  printf '{\n  "main": "main.wasm",\n  "libraries": [\n'; \
	  sep=''; for f in $(PYTHON_ENGINE_LIBRARIES); do \
	    name=$${f%%=*}; extra=; \
	    case ' $(PYTHON_ENGINE_ON_DEMAND) ' in *" $$f "*) extra=', "on_demand": true';; esac; \
	    printf '%s    {"name": "%s", "file": "%s"%s}' "$$sep" $$name $$name "$$extra"; sep=$$',\n'; \
	  done; \
	  printf '\n  ]\n}\n'; \
	} > $@.tmp && mv $@.tmp $@
	@printf '✓  python engine:\n'; ls -lh $(PYTHON_ENGINE_DIR) | awk 'NR>1 {print "    "$$5"  "$$NF}'

# =============================================================================
# particle-link — links the Python engine with a particle's native
# libraries: `prepare` at particle build, `link` at first run. A
# wasm32-wasip2 command the runtime runs. See components/particle-link.
# =============================================================================

PARTICLE_LINK_CARGO_TARGET := $(CARGO_TARGET_BASE)/particle-link

# The WASI that particle-link fixes libraries up to import: the WIT of
# the watigo this module builds with, encoded. Regenerate it when watigo's
# WASI version moves: `make particle-link-wit`.
WATIGO_DIR = $(shell go list -m -f '{{.Dir}}' github.com/partite-ai/watigo)

particle-link-wit: | $(WASM_TOOLS)
	$(WASM_TOOLS) component wit --wasm $(WATIGO_DIR)/wasi/wit \
	  -o components/particle-link/wit/wasi-0.2.12.wasm

particle-link: $(DIST_DIR)/particle-link.wasm

$(DIST_DIR)/particle-link.wasm: components/particle-link/Cargo.toml components/particle-link/Cargo.lock \
    $(wildcard components/particle-link/src/*.rs) components/particle-link/wit/wasi-0.2.12.wasm \
    | $(RUST_STAMP) $(WASM_TOOLS)
	@mkdir -p $(DIST_DIR) $(PARTICLE_LINK_CARGO_TARGET)
	CARGO_TARGET_DIR=$(PARTICLE_LINK_CARGO_TARGET) $(CARGO) build \
	  --manifest-path components/particle-link/Cargo.toml \
	  --target wasm32-wasip2 --release
	$(WASM_TOOLS) strip $(PARTICLE_LINK_CARGO_TARGET)/wasm32-wasip2/release/particle-link.wasm -o $@
	@printf '✓  '; ls -lh $@ | awk '{print $$5"  "$$NF}'

# =============================================================================
# python-{stdlib,bootstrap} zips — a Python runtime build's stdlib.zip
# and bootstrap.zip
# =============================================================================
# python-stdlib-zip:  CPython's install/lib/python$(PYTHON_MINOR) tree, mounted
#                     as a wasi preopen at /usr/local/lib/python$(PYTHON_MINOR) so
#                     the embedded interpreter finds encodings/, etc.
# python-bootstrap-zip: bootstrap.py + particle/* helper modules, mounted
#                     at /runtime; ensure_python_initialized inserts
#                     /runtime onto sys.path before `import bootstrap`.

PYTHON_STDLIB_ZIP    := $(DIST_DIR)/python$(PYTHON_MINOR)-stdlib.zip
PYTHON_STDLIB_SRC    := $(CPYTHON_WASI_DIR)/install/lib/python$(PYTHON_MINOR)
PYTHON_BOOTSTRAP_ZIP := $(DIST_DIR)/python-runtime-bootstrap.zip
PYTHON_BOOTSTRAP_SRC := components/python-runtime/python

python-stdlib-zip: $(PYTHON_STDLIB_ZIP)

# Excluded subtrees aren't usable from a particle (no GUI, no test
# harness, no pip bootstrap) — dropping them shrinks the embed from
# ~95MB raw to ~21MB compressed.
#
# We ship bytecode-only (.pyc, no .py) to skip the parse/compile step
# CPython would otherwise run for every stdlib module loaded at
# startup. compileall -b writes legacy-format .pyc at <source>.pyc
# (next to the .py) instead of the PEP 3147 __pycache__/ location;
# combined with the *.py exclusion below, the resulting zip contains
# only bytecode and CPython's FileFinder serves it as a "sourceless"
# module load.
#
# Why the native build's python (not the host's system python): the
# .pyc magic number is interpreter-version-specific, and using the
# CPython we just built against this exact source tree guarantees
# the magic byte the wasi cross-build expects. Bytecode format
# itself is platform-independent — host-built bytecode runs on the
# wasi interpreter verbatim.
$(PYTHON_STDLIB_ZIP): $(PYTHON_LIB_SO) tools/zipdir/main.go
	@mkdir -p $(@D)
	$(HOST_PYTHON) -m compileall -b -q -j 0 $(PYTHON_STDLIB_SRC)
	go run ./tools/zipdir \
	  -exclude 'test' -exclude 'idlelib' -exclude 'tkinter' \
	  -exclude 'ensurepip' -exclude '__pycache__' -exclude 'lib2to3' \
	  -exclude 'distutils' -exclude 'turtledemo' -exclude 'turtle.py' \
	  -exclude 'wsgiref' -exclude '*.py' \
	  $(PYTHON_STDLIB_SRC) $@
	@printf '✓  stdlib zip: '; ls -lh $@ | awk '{print $$5"  "$$NF}'

python-bootstrap-zip: $(PYTHON_BOOTSTRAP_ZIP)

$(PYTHON_BOOTSTRAP_ZIP): $(PYTHON_BOOTSTRAP_SRC)/bootstrap.py $(wildcard $(PYTHON_BOOTSTRAP_SRC)/particle/*.py) tools/zipdir/main.go
	@mkdir -p $(@D)
	go run ./tools/zipdir -exclude '__pycache__' -exclude '*.pyc' -exclude '*.disabled' \
	  $(PYTHON_BOOTSTRAP_SRC) $@
	@printf '✓  bootstrap zip: '; ls -lh $@ | awk '{print $$5"  "$$NF}'

# =============================================================================
# Language runtime builds
# =============================================================================
# A runtime build is a directory (runtime/runtimes.go describes it):
#
#   runtime.json   {"kind", "version", "build", "hostApi"}
#   python: engine/ (the engine's modules, *.zst, + engine.json),
#           stdlib.zip, bootstrap.zip
#   js:     runtime.wasm.zst
#
# The binary embeds the newest build of each language, under
# runtime/embed/runtimes/<kind>/; `particle runtime install` installs
# others from the signed runtime index, as archives `make runtime-archive`
# packs. A new build of a version (a patch, say) bumps its build number:
# PYTHON_<minor>_BUILD or JS_RUNTIME_BUILD.
#
# RUNTIME_HOST_API is the host contract a build is made for — Go's
# runtime.RuntimeHostAPI, read from the source so they can't disagree.

RUNTIME_HOST_API := $(shell sed -n 's/^const RuntimeHostAPI = \([0-9]*\).*/\1/p' runtime/runtimes.go)
RUNTIMES_DIST    := $(DIST_DIR)/runtimes

# The JS runtime has one version so far; its number is ours.
JS_RUNTIME_VERSION := 1
JS_RUNTIME_BUILD   := 2

# runtime-json(kind,version,build,out)
define runtime-json
	printf '{"kind": "%s", "version": "%s", "build": %s, "hostApi": %s}\n' $(1) $(2) $(3) $(RUNTIME_HOST_API) > $(4)
endef

# RUNTIME=kind/version selects the build runtime-dir and runtime-archive
# make (for python, PYTHON is set from it: see above).
RUNTIME ?= python/$(PYTHON)
RUNTIME_KIND := $(firstword $(subst /, ,$(RUNTIME)))
ifeq ($(RUNTIME_KIND),js)
ifneq ($(word 2,$(subst /, ,$(RUNTIME))),$(JS_RUNTIME_VERSION))
$(error RUNTIME=$(RUNTIME): the JS runtime is version $(JS_RUNTIME_VERSION))
endif
else ifneq ($(RUNTIME_KIND),python)
$(error RUNTIME=$(RUNTIME): want python/<version> or js/<version>)
endif

PYTHON_RUNTIME_DIR := $(RUNTIMES_DIST)/python-$(PYTHON)
JS_RUNTIME_DIR     := $(RUNTIMES_DIST)/js-$(JS_RUNTIME_VERSION)

python-runtime-dir: $(PYTHON_ENGINE_DIR)/engine.json $(PYTHON_STDLIB_ZIP) $(PYTHON_BOOTSTRAP_ZIP)
	rm -rf $(PYTHON_RUNTIME_DIR)
	@mkdir -p $(PYTHON_RUNTIME_DIR)/engine
	cp $(PYTHON_ENGINE_DIR)/engine.json $(PYTHON_RUNTIME_DIR)/engine/engine.json
	@set -e; for f in $(PYTHON_ENGINE_DIR)/*.wasm $(PYTHON_ENGINE_DIR)/*.so; do \
	  go run ./tools/embedcompress $$f $(PYTHON_RUNTIME_DIR)/engine/$$(basename $$f).zst; \
	done
	cp $(PYTHON_STDLIB_ZIP) $(PYTHON_RUNTIME_DIR)/stdlib.zip
	cp $(PYTHON_BOOTSTRAP_ZIP) $(PYTHON_RUNTIME_DIR)/bootstrap.zip
	$(call runtime-json,python,$(PYTHON),$(PYTHON_BUILD),$(PYTHON_RUNTIME_DIR)/runtime.json)
	@printf '✓  python/%s build %s → %s\n' $(PYTHON) $(PYTHON_BUILD) $(PYTHON_RUNTIME_DIR)

js-runtime-dir: js-runtime
	rm -rf $(JS_RUNTIME_DIR)
	@mkdir -p $(JS_RUNTIME_DIR)
	go run ./tools/embedcompress $(DIST_DIR)/particle-js-runtime.wasm $(JS_RUNTIME_DIR)/runtime.wasm.zst
	$(call runtime-json,js,$(JS_RUNTIME_VERSION),$(JS_RUNTIME_BUILD),$(JS_RUNTIME_DIR)/runtime.json)
	@printf '✓  js/%s build %s → %s\n' $(JS_RUNTIME_VERSION) $(JS_RUNTIME_BUILD) $(JS_RUNTIME_DIR)

runtime-dir: $(RUNTIME_KIND)-runtime-dir

# The archive `particle runtime install` downloads. Add it to the index
# with tools/runtime-index (see RELEASING-RUNTIMES.md).
runtime-archive: runtime-dir
	go run ./tools/runtime-index pack $(if $(filter python,$(RUNTIME_KIND)),$(PYTHON_RUNTIME_DIR),$(JS_RUNTIME_DIR)) $(RUNTIMES_DIST)

# `go generate ./runtime/` runs this. Embeds the newest Python
# ($(PYTHON_EMBEDDED)) and the JS runtime, and particle-link, which
# links every Python build.
runtime-embed: particle-link js-runtime-dir
	$(MAKE) python-runtime-dir PYTHON=$(PYTHON_EMBEDDED)
	@mkdir -p $(RUNTIME_EMBED_DIR)
	go run ./tools/embedcompress $(DIST_DIR)/particle-link.wasm $(RUNTIME_EMBED_DIR)/particle-link.wasm.zst
	rm -rf $(RUNTIME_EMBED_DIR)/runtimes
	@mkdir -p $(RUNTIME_EMBED_DIR)/runtimes
	cp -R $(RUNTIMES_DIST)/python-$(PYTHON_EMBEDDED) $(RUNTIME_EMBED_DIR)/runtimes/python
	cp -R $(JS_RUNTIME_DIR) $(RUNTIME_EMBED_DIR)/runtimes/js
	@printf '✓  embedded:\n'; cd $(RUNTIME_EMBED_DIR) && find . -type f ! -name README.md | sort | xargs ls -lh | awk '{print "    "$$5"  "$$NF}'

# =============================================================================
# clean
# =============================================================================
# Wipes dist/, every off-workspace cargo target dir, the assembled wit/
# staging trees, and the CPython build tree. The source-tarball cache
# at $(CACHE_DIR) survives — it's keyed on upstream version, so
# `make clean && make python-lib` reuses what's already downloaded.
# So do the pinned tools in $(TOOLS_DIR).

clean:
	rm -rf $(DIST_DIR)
	rm -rf components/deno-npm/target
	rm -rf components/js-runtime/build
	rm -rf components/typecheck/build components/typecheck/node_modules
	rm -rf components/wasm-example/wit
	rm -rf components/python-runtime/wit
	rm -rf $(JS_RUNTIME_CARGO_TARGET) \
	       $(PIP_RESOLVE_CARGO_TARGET) $(WASM_EXAMPLE_CARGO_TARGET) \
	       $(CARGO_TARGET_BASE)/python-runtime-* $(PARTICLE_LINK_CARGO_TARGET) \
	       $(WIN_TRAMPOLINE_CARGO_TARGET)
	rm -rf $(CARGO_TARGET_BASE)/cpython-*
