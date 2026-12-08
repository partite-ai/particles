//! The rewrite: a linked component's libraries become imports named by content.

use anyhow::{Result, bail};
use sha2::{Digest, Sha256};
use wasm_encoder::{ComponentImportSection, ComponentTypeRef, CoreTypeSection, EntityType, ModuleType, RawSection};
use wasmparser::{ComponentAlias, ComponentOuterAliasKind, Parser, Payload, TypeRef};

/// A library turned into an import: its import name and its bytes.
pub struct Library {
    pub name: String, // the import name, sha256-x<hex>
    pub file: String, // sha256-<hex>.wasm
    pub module: Vec<u8>,
}

/// Turns every dynamic library in a linked component (a core module with a
/// dylink.0 section; the linker's generated modules have none) into an
/// import named by its content, `sha256-x<hex>`. The hash is of the module
/// after dropping custom sections other than `name` and `dylink.0`.
/// Returns the rewritten component and the libraries.
pub fn split(bytes: &[u8]) -> Result<(Vec<u8>, Vec<Library>)> {
    let mut libraries = Vec::new();
    let mut out = wasm_encoder::Component::new();
    let mut depth = 0u32; // nesting below the top-level component
    let mut core_types = 0u32; // top-level core types so far
    for payload in Parser::new(0).parse_all(bytes) {
        let payload = payload?;
        if depth == 0 {
            match &payload {
                Payload::ModuleSection { unchecked_range, .. } => {
                    let module = &bytes[unchecked_range.start..unchecked_range.end];
                    if is_library(module)? {
                        let stripped = strip(module)?;
                        let digest = Sha256::digest(&stripped);
                        let mut types = CoreTypeSection::new();
                        types.ty().module(&module_type(&stripped)?);
                        out.section(&types);
                        let mut imports = ComponentImportSection::new();
                        imports.import(&import_name(&digest), ComponentTypeRef::Module(core_types));
                        out.section(&imports);
                        core_types += 1;
                        libraries.push(Library {
                            name: import_name(&digest),
                            file: format!("sha256-{}.wasm", hex(&digest)),
                            module: stripped,
                        });
                    } else {
                        out.section(&RawSection { id: 1, data: module });
                    }
                    depth += 1;
                    continue;
                }
                Payload::ComponentSection { unchecked_range, .. } => {
                    out.section(&RawSection { id: 4, data: &bytes[unchecked_range.start..unchecked_range.end] });
                    depth += 1;
                    continue;
                }
                Payload::CoreTypeSection(r) => core_types += r.count(),
                Payload::ComponentAliasSection(r) => {
                    for a in r.clone() {
                        if let ComponentAlias::Outer { kind: ComponentOuterAliasKind::CoreType, .. } = a? {
                            core_types += 1;
                        }
                    }
                }
                _ => {}
            }
            if let Some((id, range)) = payload.as_section() {
                out.section(&RawSection { id, data: &bytes[range.start..range.end] });
            }
        } else if let Payload::End(_) = payload {
            depth -= 1;
        } else if let Payload::ModuleSection { .. } | Payload::ComponentSection { .. } = payload {
            depth += 1;
        }
    }
    Ok((out.finish(), libraries))
}

/// The name a library is imported by once linked: see split.
pub fn library_name(module: &[u8]) -> Result<String> {
    Ok(import_name(&Sha256::digest(strip(module)?)))
}

fn hex(b: &[u8]) -> String {
    b.iter().map(|b| format!("{b:02x}")).collect()
}

/// The import name for a library with this digest. Component names are
/// kebab-case, and a word cannot start with a digit, hence the `x`.
fn import_name(digest: &[u8]) -> String {
    format!("sha256-x{}", hex(digest))
}

fn is_library(module: &[u8]) -> Result<bool> {
    for payload in Parser::new(0).parse_all(module) {
        match payload? {
            Payload::CustomSection(c) if c.name() == "dylink.0" => return Ok(true),
            Payload::CodeSectionStart { .. } => return Ok(false), // dylink.0 comes first
            _ => {}
        }
    }
    Ok(false)
}

/// module without custom sections other than `name` and `dylink.0`.
fn strip(module: &[u8]) -> Result<Vec<u8>> {
    let mut out = wasm_encoder::Module::new();
    for payload in Parser::new(0).parse_all(module) {
        let payload = payload?;
        if let Payload::CustomSection(c) = &payload {
            if c.name() != "name" && c.name() != "dylink.0" {
                continue;
            }
        }
        if let Payload::CodeSectionEntry(_) = payload {
            continue; // part of the code section, copied whole
        }
        if let Some((id, range)) = payload.as_section() {
            out.section(&RawSection { id, data: &module[range.start..range.end] });
        }
    }
    Ok(out.finish())
}

/// The type of core module `module`: its imports and exports, with the
/// function types they use.
fn module_type(module: &[u8]) -> Result<ModuleType> {
    let mut mt = ModuleType::new();
    let mut func_types: Vec<u32> = Vec::new(); // type index of each function
    let mut tables = Vec::new();
    let mut memories = Vec::new();
    let mut globals = Vec::new();
    let mut tags = Vec::new();
    let mut exports = Vec::new();
    for payload in Parser::new(0).parse_all(module) {
        match payload? {
            Payload::TypeSection(r) => {
                for group in r {
                    let group = group?;
                    let mut n = 0;
                    for sub in group.into_types() {
                        n += 1;
                        let wasmparser::CompositeInnerType::Func(f) = &sub.composite_type.inner else {
                            bail!("non-function type in module");
                        };
                        let conv = |ts: &[wasmparser::ValType]| -> Result<Vec<wasm_encoder::ValType>> {
                            ts.iter().map(|t| wasm_encoder::ValType::try_from(*t).map_err(|e| anyhow::anyhow!("{e:?}"))).collect()
                        };
                        mt.ty().function(conv(f.params())?, conv(f.results())?);
                    }
                    if n != 1 {
                        bail!("recursion group of {n} types");
                    }
                }
            }
            Payload::ImportSection(r) => {
                for imp in r.into_imports() {
                    let imp = imp?;
                    match imp.ty {
                        TypeRef::Func(t) | TypeRef::FuncExact(t) => func_types.push(t),
                        TypeRef::Table(t) => tables.push(t),
                        TypeRef::Memory(t) => memories.push(t),
                        TypeRef::Global(t) => globals.push(t),
                        TypeRef::Tag(t) => tags.push(t),
                    }
                    mt.import(imp.module, imp.name, entity(imp.ty)?);
                }
            }
            Payload::FunctionSection(r) => {
                for t in r {
                    func_types.push(t?);
                }
            }
            Payload::TableSection(r) => {
                for t in r {
                    tables.push(t?.ty);
                }
            }
            Payload::MemorySection(r) => {
                for t in r {
                    memories.push(t?);
                }
            }
            Payload::GlobalSection(r) => {
                for g in r {
                    globals.push(g?.ty);
                }
            }
            Payload::TagSection(r) => {
                for t in r {
                    tags.push(t?);
                }
            }
            Payload::ExportSection(r) => {
                for e in r {
                    exports.push(e?);
                }
            }
            _ => {}
        }
    }
    for e in exports {
        let i = e.index as usize;
        let ty = match e.kind {
            wasmparser::ExternalKind::Func | wasmparser::ExternalKind::FuncExact => TypeRef::Func(func_types[i]),
            wasmparser::ExternalKind::Table => TypeRef::Table(tables[i]),
            wasmparser::ExternalKind::Memory => TypeRef::Memory(memories[i]),
            wasmparser::ExternalKind::Global => TypeRef::Global(globals[i]),
            wasmparser::ExternalKind::Tag => TypeRef::Tag(tags[i]),
        };
        mt.export(e.name, entity(ty)?);
    }
    Ok(mt)
}

fn entity(t: TypeRef) -> Result<EntityType> {
    EntityType::try_from(t).map_err(|e| anyhow::anyhow!("{e:?}"))
}
