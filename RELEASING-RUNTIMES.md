# Releasing language runtimes

`particle` has the newest Python and JS runtimes built in
(`runtime/embed/runtimes/`). Other runtime builds are published in the
**runtime index**, which `particle runtime install` and `particle runtime
update` read:

    https://github.com/partite-ai/particles/releases/download/runtimes/index.json

The index lives in a release of this repository tagged `runtimes`. That
release holds the index, its signatures (`index.json.sig`) and the
runtime archives the index lists. Archive URLs in the index are relative
to it.

## What a runtime build is

A runtime build is `kind/version` plus a build number: `python/3.14`
build 2 is the second build of the CPython 3.14 runtime. A particle's
manifest names a version (`python/3.14`) or just a language (`python`).
A host runs it on the newest build it has of that version (or language),
whether built in or installed, so a new build of a version reaches every
particle using that version once users run `particle runtime update`.

A new build must keep the version's ABI. Native extensions built for
`cp314` have to keep loading in it, so a patch release of CPython 3.14,
or a fix applied to it, is fine, but a different minor version is a new
version, not a new build.

Each build also records the **host API** it was made for
(`runtime.RuntimeHostAPI` in `runtime/runtimes.go`): the particle:runtime
interface, the WASI version, and this layout. A host ignores builds for
any other host API. Bump the host API when a change to the host would
break runtimes built for the old one. Then rebuild and publish every
version you still support for the new host API, next to the old builds,
which older binaries keep using.

## The signing key

The index is signed with a hybrid key: an ML-DSA-65 key (post-quantum)
paired with an Ed25519 key. An index is accepted only when **both**
signatures verify, so forging one requires breaking both schemes.
Archives are trusted through their sha256 in the signed index.

Make the key once, on a trusted machine:

    go run ./tools/runtime-index keygen -o runtime-index.key > runtime-index.pub

This writes the private key to `runtime-index.key` (mode 0600) and the
public key to `runtime-index.pub`. Add the public key to
`trustedRuntimeIndexKeys` in `runtime/runtime_keys.go`. Keep the private
key out of the repository, with an offline copy in a password manager:
GitHub won't show a secret again, and a lost key can only be replaced by
a new `particle` release.

For the Runtimes workflow, create an environment named `runtime-signing`
(Settings → Environments). Give it required reviewers and limit its
deployment branches to `main`, then add the key to it as an environment
secret:

    gh secret set RUNTIME_INDEX_SIGNING_KEY --env runtime-signing < runtime-index.key

Anyone who can run a workflow that has the secret can read the key. The
required reviewers keep that to runs you approve, from `main`.

To rotate the key, make a new one and add its public key next to the old
one. Sign with both keys (`-key` repeats) until binaries trusting only
the old key have aged out, then remove the old key.

Each index has a serial number, and a host refuses an index with a lower
serial than one it has already accepted. That way an old, validly signed
index can't be replayed to hide a newer build. `runtime-index add` bumps
the serial.

## Publishing a build

Run the **Runtimes** workflow (Actions → Runtimes → Run workflow) with
the runtime, e.g. `python/3.14`, from `main`. It has two jobs:

- **build** builds the archive from source and tests it. For Python, the
  test installs the archive through a signed test index, builds a
  particle with native extensions from the particle wheels index
  pinned to it, and runs it. This job has no secrets.
- **publish** waits for your approval, then adds the archive to the
  published index, signs it with `RUNTIME_INDEX_SIGNING_KEY`, checks the
  signature against the keys in `runtime/runtime_keys.go`, and uploads
  the archive, then the index, to the `runtimes` release. It creates the
  release the first time. It refuses to replace a published archive.

To publish by hand instead, for example to sign on your own machine so
the key never touches GitHub:

1. **Build the archive.**

       make runtime-archive RUNTIME=python/3.14

   This writes `dist/runtimes/python-3.14-b<build>-api<hostApi>.zip`.

2. **Add it to the index.** Start from the published index, so the
   serial only increases:

       gh release download runtimes -p index.json -D dist/runtimes   # skip for the first one
       go run ./tools/runtime-index add -index dist/runtimes/index.json \
           dist/runtimes/python-3.14-b1-api1.zip

3. **Sign the index**, and check it against the keys particle trusts:

       go run ./tools/runtime-index sign -index dist/runtimes/index.json -key runtime-index.key
       go run ./tools/runtime-index verify -index dist/runtimes/index.json

4. **Upload** the archive, then the index and signatures:

       gh release create runtimes --title "Language runtimes" --notes "" --latest=false  # first time only
       gh release upload runtimes dist/runtimes/python-3.14-b1-api1.zip
       gh release upload runtimes --clobber dist/runtimes/index.json dist/runtimes/index.json.sig

   Upload archives before the index, so the index never names a missing
   archive. Never replace a published archive: a changed build is a new
   build number.

## A new build of a version

To patch CPython, put the patch in
`components/python-runtime/patches/<minor>/` (applied with `patch -p1`,
in name order). To move to a new CPython patch release, change
`PYTHON_<minor>_VERSION`, `_URL` and `_SHA256` in the `Makefile`.
Either way, bump `PYTHON_<minor>_BUILD`, then publish as above.

If the version is the newest one, the embedded one, also run `make
runtime-embed` and commit the result, so the next `particle` release has
it built in.

## A new Python version

Add a `PYTHON_<minor>_*` block to the `Makefile` and append the version
to `PYTHON_VERSIONS`. The last version in the list is the one embedded.
The particle wheels index needs `cp<minor>` builds of its
native wheels for particles that use them.

Publish the version that was embedded before as an installable build,
so particles pinned to it keep running on binaries that no longer have
it built in.
