#!/bin/sh
# Update Homebrew and winget manifests with real checksums from a release SHA256SUMS.
# Usage: scripts/update-release-manifests.sh v1.2.3 path/to/SHA256SUMS
set -eu

VERSION="${1:?usage: update-release-manifests.sh vX.Y.Z SHA256SUMS}"
SUMS="${2:?usage: update-release-manifests.sh vX.Y.Z SHA256SUMS}"
TAG="$VERSION"
NUM="${VERSION#v}"

sha() {
  name="$1"
  awk -v n="$name" '$2==n || $2=="*"n {print $1; exit}' "$SUMS"
}

DARWIN_ARM64=$(sha "tower-${TAG}-darwin-arm64")
DARWIN_AMD64=$(sha "tower-${TAG}-darwin-amd64")
LINUX_ARM64=$(sha "tower-${TAG}-linux-arm64")
LINUX_AMD64=$(sha "tower-${TAG}-linux-amd64")
WINDOWS_AMD64=$(sha "tower-${TAG}-windows-amd64.exe")
WINDOWS_ARM64=$(sha "tower-${TAG}-windows-arm64.exe")

for v in DARWIN_ARM64 DARWIN_AMD64 LINUX_ARM64 LINUX_AMD64 WINDOWS_AMD64 WINDOWS_ARM64; do
  eval "val=\$$v"
  if [ -z "$val" ]; then echo "missing checksum for $v" >&2; exit 1; fi
done

python3 - "$TAG" "$NUM" "$DARWIN_ARM64" "$DARWIN_AMD64" "$LINUX_ARM64" "$LINUX_AMD64" "$WINDOWS_AMD64" "$WINDOWS_ARM64" <<'PY'
import pathlib, sys
tag, num, da, di, la, li, wa, wi = sys.argv[1:9]
p = pathlib.Path('homebrew/tower.rb')
s = p.read_text()
s = s.replace('version "1.0.0"', f'version "{num}"')
s = s.replace('v1.0.0', tag)
# Replace sha256 placeholders in order: darwin-arm64, darwin-amd64, linux-arm64, linux-amd64
vals = [da, di, la, li]
out = []
i = 0
for line in s.splitlines(True):
    if 'sha256 "REPLACE_WITH_ACTUAL_SHA256"' in line and i < len(vals):
        out.append(line.replace('REPLACE_WITH_ACTUAL_SHA256', vals[i]))
        i += 1
    elif line.strip().startswith('sha256 "') and 'REPLACE' not in line and i < len(vals):
        # already real, update in order
        import re
        out.append(re.sub(r'sha256 "[0-9a-f]{64}"', f'sha256 "{vals[i]}"', line))
        i += 1
    else:
        out.append(line)
p.write_text(''.join(out))

p = pathlib.Path('winget/AgentOps.Tower.yaml')
s = p.read_text()
s = s.replace('PackageVersion: 1.0.0', f'PackageVersion: {num}')
s = s.replace('v1.0.0', tag)
vals = [wa, wi]
out = []
i = 0
for line in s.splitlines(True):
    if 'InstallerSha256: REPLACE_WITH_ACTUAL_SHA256' in line and i < len(vals):
        out.append(line.replace('REPLACE_WITH_ACTUAL_SHA256', vals[i]))
        i += 1
    elif line.strip().startswith('InstallerSha256: ') and 'REPLACE' not in line and i < len(vals):
        import re
        out.append(re.sub(r'InstallerSha256: [0-9A-Fa-f]{64}', f'InstallerSha256: {vals[i]}', line))
        i += 1
    else:
        out.append(line)
p.write_text(''.join(out))
print('updated manifests for', tag)
PY
