#!/usr/bin/env python3
"""Write the Homebrew formula for a published particle release.

usage: homebrew-formula.py TAG SHA256SUMS OUTPUT

TAG is the release tag (v1.2.3); SHA256SUMS is the release's checksum
file, as release.yml writes it. The formula points at the release's
macOS and Linux archives, pinned by those checksums.
"""
import pathlib
import re
import sys

if len(sys.argv) != 4:
    sys.exit("usage: homebrew-formula.py TAG SHA256SUMS OUTPUT")
tag, sums_path, output_path = sys.argv[1:]
if not re.fullmatch(r"v\d+\.\d+\.\d+(?:-[0-9A-Za-z]+(?:[.-][0-9A-Za-z]+)*)?", tag):
    sys.exit(f"{tag!r} is not a release tag such as v1.2.3 or v1.2.3-rc.1")

sums = {}
for line in pathlib.Path(sums_path).read_text().splitlines():
    if not line.strip():
        continue
    digest, name = line.split(maxsplit=1)
    name = name.lstrip("*")
    if not re.fullmatch(r"[0-9a-f]{64}", digest) or name in sums:
        sys.exit(f"invalid or duplicate checksum line for {name!r}")
    sums[name] = digest


def archive(platform):
    name = f"particle-{tag}-{platform}.tar.gz"
    if name not in sums:
        sys.exit(f"{sums_path} has no checksum for {name}")
    url = f"https://github.com/partite-ai/particles/releases/download/{tag}/{name}"
    return f'url "{url}"\n      sha256 "{sums[name]}"'


formula = f'''class Particle < Formula
  desc "Build and run sandboxed tools for LLMs, from the shell or over MCP"
  homepage "https://github.com/partite-ai/particles"
  version "{tag[1:]}"
  license "Apache-2.0"

  on_macos do
    on_arm do
      {archive("darwin-arm64")}
    end
    on_intel do
      {archive("darwin-amd64")}
    end
  end

  on_linux do
    on_arm do
      {archive("linux-arm64")}
    end
    on_intel do
      {archive("linux-amd64")}
    end
  end

  def install
    bin.install "particle"
  end

  test do
    assert_match version.to_s, shell_output("#{{bin}}/particle --version")
  end
end
'''
out = pathlib.Path(output_path)
out.parent.mkdir(parents=True, exist_ok=True)
out.write_text(formula)
