//! Fixups that let wit-component link a library which imports WASI itself.
//!
//! wit-component lowers each library's component imports on its own, so
//! such a library needs a `component-type` section describing them and a
//! `cabi_realloc` export. A wheel's library has neither: it was built for a
//! runtime that lowered its WASI imports for it. fixup gives it both, and
//! renames its WASI imports to WASI_VERSION, the one WASI version whose WIT
//! is bundled. That is safe within 0.2: a release only adds to the last, so
//! every function of an earlier 0.2.x has the same type in WASI_VERSION.

use anyhow::{Context, Result, bail};
use wasm_encoder::reencode::{Reencode, RoundtripReencoder};
use wasm_encoder::{Encode, Function, ImportSection, Instruction as Ins};
use wasmparser::{CompositeInnerType, ExternalKind, Parser, Payload, TypeRef, ValType};
use wit_component::{DecodedWasm, StringEncoding};

pub const WASI_VERSION: &str = "0.2.12";
const WASI_WIT: &[u8] = include_bytes!("../wit/wasi-0.2.12.wasm");

/// What fixup did to a library.
#[derive(Default)]
pub struct Fixed {
    pub wasi: Vec<String>, // the WASI interfaces it imports, after renaming
    pub changed: bool,
}

/// Fixes up module, a library, in place if it imports WASI and has not been
/// fixed up already.
pub fn fixup(module: &mut Vec<u8>) -> Result<Fixed> {
    let scan = Scan::new(module)?;
    let mut interfaces: Vec<String> = Vec::new();
    for m in &scan.wasi_modules {
        let renamed = rename(m)?;
        if !interfaces.contains(&renamed) {
            interfaces.push(renamed);
        }
    }
    interfaces.sort();
    if interfaces.is_empty() || scan.has_component_type {
        // Nothing to do, or done already (a Rust library built with
        // wit-bindgen comes with both).
        let mut wasi = scan.wasi_modules.clone();
        wasi.sort();
        return Ok(Fixed { wasi, changed: false });
    }
    if scan.exports_cabi_realloc {
        bail!("exports cabi_realloc but has no component-type section");
    }
    let realloc = scan.realloc.context("imports WASI, but not env.realloc, so cabi_realloc cannot be added")?;

    let mut out = rewrite(module, &scan, realloc)?;
    let (resolve, world) = world(&interfaces)?;
    // Full interface names (wasi:io/streams@0.2.12), as watigo matches them.
    wit_component::embed_component_metadata(&mut out, &resolve, world, StringEncoding::UTF8, false)?;
    *module = out;
    Ok(Fixed { wasi: interfaces, changed: true })
}

/// wasi:pkg/iface@0.2.N, N <= the bundled version, as wasi:pkg/iface@WASI_VERSION.
fn rename(module: &str) -> Result<String> {
    let (iface, version) = module.rsplit_once('@').with_context(|| format!("{module}: no version"))?;
    let max: u32 = WASI_VERSION.rsplit('.').next().unwrap().parse()?;
    match version.strip_prefix("0.2.").map(str::parse::<u32>) {
        Some(Ok(n)) if n <= max => Ok(format!("{iface}@{WASI_VERSION}")),
        _ => bail!("{module}: only WASI 0.2.0 to {WASI_VERSION} is supported"),
    }
}

/// A world importing interfaces, in a Resolve with the bundled WASI.
fn world(interfaces: &[String]) -> Result<(wit_parser::Resolve, wit_parser::WorldId)> {
    let DecodedWasm::WitPackage(mut resolve, _) = wit_component::decode(WASI_WIT)? else {
        bail!("bundled WASI WIT is not a WIT package");
    };
    let mut src = String::from("package particle:library;\nworld library {\n");
    for i in interfaces {
        src += &format!("  import {i};\n");
    }
    src += "}\n";
    let pkg = resolve.push_str("library.wit", &src)?;
    let world = resolve.select_world(&[pkg], Some("library"))?;
    Ok((resolve, world))
}

struct Scan {
    wasi_modules: Vec<String>,
    realloc: Option<u32>,       // the function index of env.realloc
    realloc_type: Option<u32>,  // a type (i32 i32 i32 i32) -> i32
    types: u32,
    funcs: u32, // imported and defined
    exports_cabi_realloc: bool,
    has_component_type: bool,
}

impl Scan {
    fn new(module: &[u8]) -> Result<Scan> {
        let mut s = Scan {
            wasi_modules: Vec::new(),
            realloc: None,
            realloc_type: None,
            types: 0,
            funcs: 0,
            exports_cabi_realloc: false,
            has_component_type: false,
        };
        for p in Parser::new(0).parse_all(module) {
            match p? {
                Payload::TypeSection(r) => {
                    for g in r {
                        for t in g?.into_types() {
                            if let CompositeInnerType::Func(f) = &t.composite_type.inner {
                                if f.params() == [ValType::I32; 4] && f.results() == [ValType::I32] {
                                    s.realloc_type.get_or_insert(s.types);
                                }
                            }
                            s.types += 1;
                        }
                    }
                }
                Payload::ImportSection(r) => {
                    for i in r.into_imports() {
                        let i = i?;
                        if i.module.starts_with("wasi:") && !s.wasi_modules.iter().any(|m| m == i.module) {
                            s.wasi_modules.push(i.module.to_string());
                        }
                        if let TypeRef::Func(_) = i.ty {
                            if i.module == "env" && i.name == "realloc" {
                                s.realloc = Some(s.funcs);
                            }
                            s.funcs += 1;
                        }
                    }
                }
                Payload::FunctionSection(r) => s.funcs += r.count(),
                Payload::ExportSection(r) => {
                    for e in r {
                        let e = e?;
                        s.exports_cabi_realloc |= e.name == "cabi_realloc" && e.kind == ExternalKind::Func;
                    }
                }
                Payload::CustomSection(c) => s.has_component_type |= c.name().starts_with("component-type"),
                _ => {}
            }
        }
        Ok(s)
    }
}

/// module with its WASI imports renamed and cabi_realloc(ptr, old_size,
/// align, new_size) = realloc(ptr, new_size) appended and exported. Only
/// appends, so no index moves; every other section is copied.
fn rewrite(module: &[u8], scan: &Scan, realloc: u32) -> Result<Vec<u8>> {
    let mut f = Function::new([]);
    f.instruction(&Ins::LocalGet(0)).instruction(&Ins::LocalGet(3)).instruction(&Ins::Call(realloc)).instruction(&Ins::End);
    let mut body = Vec::new();
    f.encode(&mut body);
    let ty = scan.realloc_type.unwrap_or(scan.types); // appended below if missing
    let mut type_entry = Vec::new();
    if scan.realloc_type.is_none() {
        // (func (param i32 i32 i32 i32) (result i32))
        type_entry.extend([0x60, 4, 0x7f, 0x7f, 0x7f, 0x7f, 1, 0x7f]);
    }

    let mut out = module[..8].to_vec();
    let (mut saw_types, mut saw_exports) = (false, false);
    for p in Parser::new(0).parse_all(module) {
        let p = p?;
        let Some((id, range)) = p.as_section() else { continue };
        let raw = &module[crate::span(&range)];
        match p {
            Payload::TypeSection(_) => {
                saw_types = true;
                if type_entry.is_empty() {
                    section(&mut out, id, raw)
                } else {
                    section(&mut out, id, &append(raw, &type_entry)?)
                }
            }
            Payload::ImportSection(r) => {
                let mut imports = ImportSection::new();
                for i in r.into_imports() {
                    let i = i?;
                    let m = if i.module.starts_with("wasi:") { rename(i.module)? } else { i.module.to_string() };
                    imports.import(&m, i.name, RoundtripReencoder.entity_type(i.ty)?);
                }
                out.push(id);
                imports.encode(&mut out); // length-prefixed contents
            }
            Payload::FunctionSection(_) => {
                let mut e = Vec::new();
                ty.encode(&mut e);
                section(&mut out, id, &append(raw, &e)?)
            }
            Payload::ExportSection(_) => {
                saw_exports = true;
                let mut e = Vec::new();
                "cabi_realloc".encode(&mut e);
                e.push(0x00);
                scan.funcs.encode(&mut e);
                section(&mut out, id, &append(raw, &e)?)
            }
            Payload::CodeSectionStart { .. } => section(&mut out, id, &append(raw, &body)?),
            Payload::CodeSectionEntry(_) => {}
            _ => section(&mut out, id, raw),
        }
    }
    if !saw_types || !saw_exports {
        bail!("library has no type or export section");
    }
    wasmparser::Validator::new_with_features(wasmparser::WasmFeatures::all())
        .validate_all(&out)
        .context("fixed-up library is invalid")?;
    Ok(out)
}

/// A vector-shaped section's contents with one more entry appended.
fn append(raw: &[u8], entry: &[u8]) -> Result<Vec<u8>> {
    let mut r = wasmparser::BinaryReader::new(raw, 0);
    let n = r.read_var_u32()?;
    let mut s = Vec::new();
    (n + 1).encode(&mut s);
    s.extend(&raw[r.original_position() as usize..]);
    s.extend(entry);
    Ok(s)
}

fn section(out: &mut Vec<u8>, id: u8, contents: &[u8]) {
    out.push(id);
    contents.encode(out); // length-prefixed
}
