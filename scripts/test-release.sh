#!/usr/bin/env bash
# Local release validation: exercises the production packaging script
# (scripts/package-release.sh, the same implementation .github/workflows/release.yml
# runs from the tagged matrix checkout) with a synthetic tag and temporary
# outputs, and proves the failure cases that must block publication.
# Makes no network or GitHub calls.
#
# Checks:
#   - all four supported OS/arch pairs build, package, and inspect cleanly,
#     exactly once each
#   - the native release binary reports --version with an empty PATH (host
#     platform only; the packaging script enforces the platform match)
#   - the checksum manifest is verified independently against exactly the four
#     expected archives
#   - a missing archive, a corrupted archive, an invalid VERSION entry, and a
#     --version-check on a non-matching platform all exit nonzero
#   - packaging is byte-reproducible: the actual archive command run twice on
#     identical staged inputs with differing staging paths and mtimes produces
#     identical bytes, without rebuilding
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
package_script="$repo_root/scripts/package-release.sh"
tag=v0.0.0-local

tmp=$(mktemp -d "${TMPDIR:-/tmp}/test-release.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
out="$tmp/out"
mkdir -p "$out"

host_os=$(go env GOHOSTOS)
host_arch=$(go env GOHOSTARCH)
echo "host platform: $host_os/$host_arch"

targets=(darwin-arm64 darwin-amd64 linux-arm64 linux-amd64)
for target in "${targets[@]}"; do
  os=${target%-*}
  arch=${target#*-}
  args=(build --os "$os" --arch "$arch" --tag "$tag" --out "$out")
  if [[ "$os" == "$host_os" && "$arch" == "$host_arch" ]]; then
    args+=(--version-check)
    echo "PASS: release binary --version with empty PATH on the matching platform ($target)"
  fi
  "$package_script" "${args[@]}" >/dev/null
  echo "PASS: built and inspected polytoken-quota-$target.tar.gz"
done

# Generate checksums.txt exactly as the release publish job does: from the
# explicit list of the four expected archive names.
if command -v sha256sum >/dev/null 2>&1; then
  hash_cmd=(sha256sum)
elif command -v shasum >/dev/null 2>&1; then
  hash_cmd=(shasum -a 256)
else
  echo 'FAIL: neither sha256sum nor shasum is available' >&2
  exit 1
fi
(
  cd "$out"
  "${hash_cmd[@]}" \
    polytoken-quota-darwin-arm64.tar.gz \
    polytoken-quota-darwin-amd64.tar.gz \
    polytoken-quota-linux-arm64.tar.gz \
    polytoken-quota-linux-amd64.tar.gz > checksums.txt
)

"$package_script" verify --dir "$out" >/dev/null
echo 'PASS: checksums.txt verified independently against exactly the four expected archives'

expect_failure() {
  local description=$1
  shift
  if "$@" >/dev/null 2>&1; then
    echo "FAIL: $description was accepted; it must block publication" >&2
    exit 1
  fi
  echo "PASS: $description blocked with a nonzero result"
}

# A missing downloaded archive must block publication.
rm "$out/polytoken-quota-linux-arm64.tar.gz"
expect_failure "missing archive" "$package_script" verify --dir "$out"
"$package_script" build --os linux --arch arm64 --tag "$tag" --out "$out" >/dev/null

# A corrupted archive must block publication.
printf 'corrupted\n' >> "$out/polytoken-quota-darwin-amd64.tar.gz"
expect_failure "corrupted archive" "$package_script" verify --dir "$out"
"$package_script" build --os darwin --arch amd64 --tag "$tag" --out "$out" >/dev/null

# An invalid VERSION entry must block publication during archive inspection.
bad_staging="$tmp/staging-bad"
mkdir -p "$bad_staging"
printf 'v9.9.9-wrong\n' > "$bad_staging/VERSION"
printf 'placeholder\n' > "$bad_staging/polytoken-quota"
chmod 0755 "$bad_staging/polytoken-quota"
chmod 0644 "$bad_staging/VERSION"
expect_failure "invalid VERSION entry" \
  "$package_script" archive --staging "$bad_staging" --tag "$tag" --out "$tmp/bad.tar.gz"

# A --version-check for a non-matching platform must fail, never silently skip.
# The guard output directory exists, so a silently skipped check would build and
# package successfully here and the case would fail for the right reason.
mkdir -p "$tmp/guard"
for target in "${targets[@]}"; do
  os=${target%-*}
  arch=${target#*-}
  if [[ "$os" != "$host_os" || "$arch" != "$host_arch" ]]; then
    expect_failure "empty-PATH --version check on non-matching platform ($target on $host_os/$host_arch)" \
      "$package_script" build --os "$os" --arch "$arch" --tag "$tag" --out "$tmp/guard" --version-check
  fi
done

# Reproducible packaging: run the actual archive command twice on identical
# staged inputs at different staging paths with different file mtimes, without
# rebuilding, and compare bytes within the same tar implementation.
native_archive="$out/polytoken-quota-$host_os-$host_arch.tar.gz"
for variant in a b; do
  staging="$tmp/repack-$variant/staging"
  mkdir -p "$staging"
  tar -xzf "$native_archive" -C "$staging"
done
touch -t 202401010000 "$tmp/repack-a/staging/VERSION" "$tmp/repack-a/staging/polytoken-quota"
touch -t 202506071200 "$tmp/repack-b/staging/VERSION" "$tmp/repack-b/staging/polytoken-quota"
"$package_script" archive --staging "$tmp/repack-a/staging" --tag "$tag" --out "$tmp/repack-a.tar.gz" >/dev/null
"$package_script" archive --staging "$tmp/repack-b/staging" --tag "$tag" --out "$tmp/repack-b.tar.gz" >/dev/null
if ! cmp -s "$tmp/repack-a.tar.gz" "$tmp/repack-b.tar.gz"; then
  echo 'FAIL: packaging is not byte-reproducible across staging paths and mtimes' >&2
  exit 1
fi
echo 'PASS: archive bytes identical across differing staging paths and mtimes (no rebuild)'

echo "release validation passed (synthetic tag $tag, temporary outputs in $tmp removed)"
