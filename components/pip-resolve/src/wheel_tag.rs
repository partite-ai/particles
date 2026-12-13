//! Wheel-tag filter.
//!
//! A wheel filename has the form
//! `{distribution}-{version}-{python tag}-{abi tag}-{platform tag}.whl`.
//! For our purposes there are exactly two acceptable shapes:
//!
//!   - python-tag = `py3` (or `py2.py3`, `pyN`), abi-tag = `none`,
//!     platform-tag = `any` — true pure-Python wheel
//!   - python-tag = anything, abi-tag = `none`, platform-tag = `any`
//!     — same property, looser python-tag matching
//!
//! Anything else (compiled ABI like `cp312`, platform tag like
//! `manylinux_2_28_x86_64`) gets rejected. See README/design doc for
//! the rationale: the CPython baked into the runtime image can't
//! load native extensions, so a platform-tagged wheel would build
//! cleanly and then fail at instantiate time.

/// The CPython minor version (`15` for 3.15) in a `"3.15"`-style
/// version string, or `None` if it isn't one.
pub fn python_minor(version: &str) -> Option<u32> {
    let mut parts = version.trim().split('.');
    if parts.next()? != "3" {
        return None;
    }
    parts.next()?.parse().ok()
}

/// True iff a host-vouched wheel (particle wheels index, local wheel
/// dir) can load in the engine's CPython 3.`minor`. The platform tag
/// isn't checked: the host vouches for these being WASI builds. What
/// has to match is the Python ABI:
///
///   - abi `none`: pure Python, loads anywhere.
///   - abi `abi3`: the stable ABI, loads on the version its python
///     tag names (`cp314`) and every later 3.x.
///   - abi `cpXY`: the full ABI of exactly 3.XY. A `cp314-cp314`
///     extension is named `*.cpython-314-*.so`, which 3.15 doesn't
///     even look for.
pub fn is_compatible_host_wheel(filename: &str, minor: u32) -> bool {
    let Some((python, abi, _platform)) = tags(filename) else {
        return false;
    };
    match abi {
        "none" => true,
        "abi3" => python
            .split('.')
            .filter_map(|t| t.strip_prefix("cp3")?.parse::<u32>().ok())
            .any(|m| m <= minor),
        _ => abi
            .split('.')
            .any(|t| t == format!("cp3{minor}")),
    }
}

/// The (python, abi, platform) tags of a wheel filename.
fn tags(filename: &str) -> Option<(&str, &str, &str)> {
    let stem = filename.strip_suffix(".whl")?;
    let mut parts = stem.rsplitn(4, '-');
    let platform = parts.next()?;
    let abi = parts.next()?;
    let python = parts.next()?;
    parts.next()?;
    Some((python, abi, platform))
}

/// True iff the given wheel filename is acceptable for a particle.
/// Strict: ABI must be `none` AND platform must be `any`.
pub fn is_pure_python_wheel(filename: &str) -> bool {
    // Strip `.whl`.
    let stem = match filename.strip_suffix(".whl") {
        Some(s) => s,
        None => return false,
    };
    // The trailing three components are the python-tag, abi-tag,
    // platform-tag. We don't validate the leading distribution/version
    // here — the caller already knows those from the PyPI metadata.
    let parts: Vec<&str> = stem.rsplitn(4, '-').collect();
    if parts.len() < 3 {
        return false;
    }
    // rsplitn yields in reverse: [platform, abi, python, (rest...)]
    let platform = parts[0];
    let abi = parts[1];
    let _python = parts[2];
    // Optional build tag (PEP 427) lives between version and
    // python-tag; we accept it implicitly by not validating
    // parts[3..]. The python tag itself can be `py3`, `py2.py3`,
    // `cp312` etc. — what matters is abi==none and platform==any.
    abi == "none" && platform == "any"
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn accepts_pure_python_wheels() {
        assert!(is_pure_python_wheel("httpx-0.27.0-py3-none-any.whl"));
        assert!(is_pure_python_wheel("six-1.16.0-py2.py3-none-any.whl"));
        assert!(is_pure_python_wheel("requests-2.31.0-py3-none-any.whl"));
    }

    #[test]
    fn rejects_compiled_wheels() {
        assert!(!is_pure_python_wheel(
            "markupsafe-3.0.3-cp312-cp312-manylinux_2_17_x86_64.whl"
        ));
        assert!(!is_pure_python_wheel(
            "lxml-5.0.0-cp311-cp311-macosx_11_0_arm64.whl"
        ));
        assert!(!is_pure_python_wheel("pyyaml-6.0-cp310-cp310-win_amd64.whl"));
    }

    #[test]
    fn rejects_non_wheel() {
        assert!(!is_pure_python_wheel("httpx-0.27.0.tar.gz"));
        assert!(!is_pure_python_wheel("not-a-wheel"));
    }

    #[test]
    fn host_wheels_match_the_engine_abi() {
        // Version-specific ABI: exactly the engine's minor.
        assert!(is_compatible_host_wheel("regex-2026.5.9-cp315-cp315-wasi_wasm32.whl", 15));
        assert!(!is_compatible_host_wheel("regex-2026.5.9-cp314-cp314-wasi_wasm32.whl", 15));
        assert!(!is_compatible_host_wheel("regex-2026.5.9-cp315-cp315t-wasi_wasm32.whl", 15));
        // Stable ABI: the tagged minor and later.
        assert!(is_compatible_host_wheel("cryptography-48.0.0-cp314-abi3-wasi_wasm32.whl", 15));
        assert!(is_compatible_host_wheel("cryptography-48.0.0-cp315-abi3-wasi_wasm32.whl", 15));
        assert!(!is_compatible_host_wheel("cryptography-48.0.0-cp316-abi3-wasi_wasm32.whl", 15));
        // Pure Python, with or without a build tag.
        assert!(is_compatible_host_wheel("foo-1.0-py3-none-any.whl", 15));
        assert!(is_compatible_host_wheel("foo-1.2.3-1-py3-none-any.whl", 15));
        assert!(!is_compatible_host_wheel("not-a-wheel", 15));
    }

    #[test]
    fn parses_python_minor() {
        assert_eq!(python_minor("3.15"), Some(15));
        assert_eq!(python_minor("3.15.3"), Some(15));
        assert_eq!(python_minor(""), None);
        assert_eq!(python_minor("2.7"), None);
    }

    #[test]
    fn rejects_abi3_wheels() {
        // abi3 is the stable CPython ABI — still native, can't load
        // in the CPython-on-wasi runtime.
        assert!(!is_pure_python_wheel(
            "cryptography-42.0.0-cp39-abi3-manylinux_2_28_x86_64.whl"
        ));
    }
}
