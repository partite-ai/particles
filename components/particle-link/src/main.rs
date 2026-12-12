//! particle-link: links a Python engine and a particle's native libraries.
//!
//!     particle-link prepare ENGINE.json SITE GUEST MANIFEST.json
//!
//! At particle build. Fixes up each library (*.so) under SITE in place (see
//! fixup), writes the particle's library manifest, and checks that the
//! libraries link with the engine. GUEST is SITE's path in the guest; a
//! library's guest path is its dlopen name.
//!
//!     particle-link link ENGINE.json MANIFEST.json OUT
//!
//! At install or first run, against the engine that will run the particle.
//! OUT gets wiring.wasm, the linked component with every library turned
//! into an import named by its content (see split), and
//! sha256-<hex>.wasm for each library.
//!
//! A manifest's file paths are relative to the manifest.

mod fixup;
mod split;

use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};
use std::path::{Path, PathBuf};
use std::time::Instant;

/// An engine: its main module and the libraries it ships.
#[derive(Deserialize)]
struct Engine {
    main: String,
    libraries: Vec<EngineLibrary>,
}

#[derive(Deserialize)]
struct EngineLibrary {
    name: String, // its dlopen name, such as libc.so
    file: String,
    /// Linked only if a library needs it, directly or not (by its
    /// dylink.0 NEEDED), like the C++ runtime; not dlopen-able.
    #[serde(default)]
    on_demand: bool,
}

/// A particle's native libraries, as prepare found them.
#[derive(Serialize, Deserialize)]
struct Manifest {
    libraries: Vec<Library>,
}

#[derive(Serialize, Deserialize)]
struct Library {
    name: String,   // its guest path, which is its dlopen name
    file: String,   // relative to the manifest
    module: String, // the import name it is linked as, sha256-x<hex>
    needed: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    wasi: Vec<String>,
}

fn main() -> Result<()> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    match args.iter().map(String::as_str).collect::<Vec<_>>()[..] {
        ["prepare", engine, site, guest, manifest] => prepare(engine.as_ref(), site.as_ref(), guest, manifest.as_ref()),
        ["link", engine, manifest, out] => link(engine.as_ref(), manifest.as_ref(), out.as_ref()),
        _ => bail!("usage: particle-link prepare ENGINE.json SITE GUEST MANIFEST.json\n       particle-link link ENGINE.json MANIFEST.json OUT"),
    }
}

fn prepare(engine: &Path, site: &Path, guest: &str, manifest_path: &Path) -> Result<()> {
    let t = Instant::now();
    let base = manifest_path.parent().unwrap_or(Path::new("."));
    let mut found = Vec::new();
    find_libraries(site, &mut found)?;
    found.sort();
    let mut libraries = Vec::new();
    for path in found {
        let mut module = std::fs::read(&path)?;
        let fixed = fixup::fixup(&mut module).with_context(|| format!("{}", path.display()))?;
        if fixed.changed {
            std::fs::write(&path, &module)?;
            eprintln!("fixed up {} (imports {})", path.display(), fixed.wasi.join(", "));
        }
        let rel = path.strip_prefix(site)?.to_str().context("non-UTF-8 path")?;
        libraries.push(Library {
            name: format!("{}/{rel}", guest.trim_end_matches('/')),
            file: relative(&path, base)?,
            module: split::library_name(&module)?,
            needed: needed(&module)?,
            wasi: fixed.wasi,
        });
    }
    let manifest = Manifest { libraries };
    eprintln!("{} libraries prepared in {:?}", manifest.libraries.len(), t.elapsed());

    // Check that they link; the result is thrown away.
    let t = Instant::now();
    linker(engine, &manifest, base)?.encode().context("the libraries do not link with this engine")?;
    eprintln!("checked against {} in {:?}", engine.display(), t.elapsed());

    std::fs::write(manifest_path, serde_json::to_string_pretty(&manifest)? + "\n")?;
    Ok(())
}

fn link(engine: &Path, manifest_path: &Path, out: &Path) -> Result<()> {
    let t = Instant::now();
    let manifest: Manifest = serde_json::from_slice(&std::fs::read(manifest_path)?)?;
    let base = manifest_path.parent().unwrap_or(Path::new("."));
    let linked = linker(engine, &manifest, base)?.encode()?;
    eprintln!("linked in {:?}", t.elapsed());

    let t = Instant::now();
    let (wiring, libraries) = split::split(&linked)?;
    for l in &manifest.libraries {
        if !libraries.iter().any(|s| s.name == l.module) {
            bail!("{}: not linked as {}; was it changed since prepare?", l.name, l.module);
        }
    }
    eprintln!("split in {:?}: {} libraries", t.elapsed(), libraries.len());

    std::fs::create_dir_all(out)?;
    std::fs::write(out.join("wiring.wasm"), &wiring)?;
    for l in &libraries {
        std::fs::write(out.join(&l.file), &l.module)?;
    }
    eprintln!("wiring.wasm: {} bytes", wiring.len());
    Ok(())
}

/// A linker with the engine and the particle's libraries.
fn linker(engine_path: &Path, manifest: &Manifest, base: &Path) -> Result<wit_component::Linker> {
    let engine: Engine = serde_json::from_slice(&std::fs::read(engine_path)?).with_context(|| format!("{}", engine_path.display()))?;
    let engine_base = engine_path.parent().unwrap_or(Path::new("."));
    let read = |p: PathBuf| std::fs::read(&p).with_context(|| format!("reading {}", p.display()));
    // libdl.so searches the table of dl-openable libraries this linker
    // writes. The engine has its own (components/libdl), which accepts
    // every dlopen flag and can open the whole program; without one,
    // wit-component's built-in libdl is used.
    let mut l = wit_component::Linker::default();
    l.use_built_in_libdl(!engine.libraries.iter().any(|e| e.name == "libdl.so"));
    l.encoder().validate(true).debug_names(false);
    l.library("main.wasm", &read(engine_base.join(&engine.main))?, false)?;
    for e in &engine.libraries {
        // wit-component keeps the dlopen-able libraries and what they
        // need, and drops the rest.
        l.library(&e.name, &read(engine_base.join(&e.file))?, !e.on_demand)?;
    }
    for p in &manifest.libraries {
        let module = read(base.join(&p.file))?;
        // Each file must be the library its entry names, not just one of
        // the manifest's libraries: the runtime caches the link by the
        // manifest, so two files with their contents swapped would
        // otherwise link, and be cached, with each name bound to the
        // other's code.
        let actual = split::library_name(&module)?;
        if actual != p.module {
            bail!("{}: {} is {actual}, not {}; was it changed since prepare?", p.name, p.file, p.module);
        }
        l.library(&p.name, &module, true)?;
    }
    Ok(l)
}

fn find_libraries(dir: &Path, out: &mut Vec<PathBuf>) -> Result<()> {
    for e in std::fs::read_dir(dir).with_context(|| format!("{}", dir.display()))? {
        let e = e?;
        let path = e.path();
        if e.file_type()?.is_dir() {
            find_libraries(&path, out)?;
        } else if path.extension().is_some_and(|x| x == "so") {
            out.push(path);
        }
    }
    Ok(())
}

/// The libraries a library's dylink.0 section says it needs.
fn needed(module: &[u8]) -> Result<Vec<String>> {
    for p in wasmparser::Parser::new(0).parse_all(module) {
        if let wasmparser::Payload::CustomSection(c) = p? {
            if let wasmparser::KnownCustom::Dylink0(r) = c.as_known() {
                for s in r {
                    if let wasmparser::Dylink0Subsection::Needed(n) = s? {
                        let mut needed: Vec<String> = Vec::new();
                        for n in n {
                            if !needed.iter().any(|m| m == n) {
                                needed.push(n.to_string());
                            }
                        }
                        return Ok(needed);
                    }
                }
            }
        }
    }
    Ok(Vec::new())
}

/// path relative to base, which must contain it.
fn relative(path: &Path, base: &Path) -> Result<String> {
    let base = if base.as_os_str().is_empty() { Path::new(".") } else { base };
    let rel = path
        .strip_prefix(base)
        .or_else(|_| path.strip_prefix(base.strip_prefix(".").unwrap_or(base)))
        .with_context(|| format!("{} is not under the manifest's directory {}", path.display(), base.display()))?;
    Ok(rel.to_str().context("non-UTF-8 path")?.to_string())
}

/// A wasmparser byte range (u64 offsets) as a slice range.
fn span(r: &std::ops::Range<u64>) -> std::ops::Range<usize> {
    r.start as usize..r.end as usize
}
