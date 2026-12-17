#!/usr/bin/env bash
# Single release packaging implementation, shared by .github/workflows/release.yml
# (from the tagged matrix checkout) and by scripts/test-release.sh for local
# release validation, so the release workflow verifies what it will actually
# publish instead of rehearsing a separate recipe.
#
# Commands:
#   build   --os OS --arch ARCH --tag TAG --out DIR [--version-check]
#       Build the release binary for OS/ARCH with the tag embedded, stage it
#       with VERSION, write DIR/polytoken-quota-OS-ARCH.tar.gz, and inspect
#       the resulting archive. --version-check runs the staged release
#       binary's --version with an empty PATH; it is accepted only when
#       OS/ARCH matches the host, and fails otherwise (never silently skips).
#   archive --staging DIR --tag TAG --out FILE
#       Create and inspect the deterministic archive from an existing staged
#       directory (VERSION + polytoken-quota), without rebuilding.
#   verify  --dir DIR
#       Verify that checksums.txt matches exactly the four expected archives
#       and nothing else.
set -euo pipefail

usage() {
  sed -n '4,21p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//' >&2
  exit 2
}

die() {
  echo "FAIL: $*" >&2
  exit 1
}

readonly EXPECTED_ARCHIVES=(
  polytoken-quota-darwin-arm64.tar.gz
  polytoken-quota-darwin-amd64.tar.gz
  polytoken-quota-linux-arm64.tar.gz
  polytoken-quota-linux-amd64.tar.gz
)

# Global scratch root for this invocation; removed on any exit path.
work_root=$(mktemp -d "${TMPDIR:-/tmp}/package-release.XXXXXX")
trap 'rm -rf "$work_root"' EXIT

scratch_dir() {
  mkdir -p "$work_root/scratch"
  local dir
  dir=$(mktemp -d "$work_root/scratch/XXXXXX")
  printf '%s\n' "$dir"
}

# Locate GNU tar, whose --mtime/--owner/--numeric-owner flags the deterministic
# archive depends on. Hosted Linux runners provide it; on macOS the Homebrew
# fallback paths are probed before giving up.
locate_gnu_tar() {
  if tar --version 2>/dev/null | grep -q 'GNU tar'; then
    printf 'tar\n'
    return 0
  fi
  local candidate
  for candidate in /opt/homebrew/opt/gnu-tar/libexec/gnubin/tar /usr/local/opt/gnu-tar/libexec/gnubin/tar; do
    if [[ -x "$candidate" ]] && "$candidate" --version 2>/dev/null | grep -q 'GNU tar'; then
      printf '%s\n' "$candidate"
      return 0
    fi
  done
  return 1
}

repo_root() {
  cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd
}

# Create the release archive from an already staged directory and inspect it.
# Staging must contain VERSION and polytoken-quota; TAG is the expected VERSION
# content used by inspection.
create_and_inspect_archive() {
  local staging=$1 tag=$2 out=$3
  local tar_cmd
  tar_cmd=$(locate_gnu_tar) || die "deterministic packaging requires GNU tar; install it (e.g. brew install gnu-tar) so its bin directory is usable"
  # Capture the pipeline inside the staging subshell and redirect from the
  # caller's directory, so a relative --out never lands inside staging.
  (
    cd "$staging"
    "$tar_cmd" --format=ustar --mtime='1970-01-01 00:00:00' --owner=0 --group=0 --numeric-owner --mode='u+rw,go+r-w' -cf - VERSION polytoken-quota | gzip -n
  ) > "$out"
  inspect_archive "$out" "$tag"
}

inspect_archive() {
  local archive=$1 tag=$2
  local inspect_dir
  inspect_dir=$(scratch_dir)

  local members
  members=$(tar -tzf "$archive")
  if [[ "$members" != $'VERSION\npolytoken-quota' ]]; then
    die "archive $archive has unexpected entries: $members"
  fi
  tar -xzf "$archive" -C "$inspect_dir"
  [[ -x "$inspect_dir/polytoken-quota" ]] || die "archive $archive does not carry an executable polytoken-quota"
  [[ ! -x "$inspect_dir/VERSION" ]] || die "archive $archive VERSION entry is unexpectedly executable"
  [[ -r "$inspect_dir/VERSION" ]] || die "archive $archive VERSION entry is unreadable"
  if [[ "$(cat "$inspect_dir/VERSION")" != "$tag" ]]; then
    die "archive $archive VERSION entry does not match tag $tag"
  fi
}

cmd_build() {
  local os='' arch='' tag='' out='' version_check=0
  while (($#)); do
    case $1 in
      --os) os=$2; shift 2 ;;
      --arch) arch=$2; shift 2 ;;
      --tag) tag=$2; shift 2 ;;
      --out) out=$2; shift 2 ;;
      --version-check) version_check=1; shift ;;
      *) usage ;;
    esac
  done
  [[ -n "$os" && -n "$arch" && -n "$tag" && -n "$out" ]] || usage

  local root
  root=$(repo_root)
  local staging
  staging=$(scratch_dir)

  if ((version_check)); then
    local hostos hostarch
    hostos=$(go env GOHOSTOS)
    hostarch=$(go env GOHOSTARCH)
    if [[ "$os" != "$hostos" || "$arch" != "$hostarch" ]]; then
      die "--version-check requested for $os/$arch but the host is $hostos/$hostarch"
    fi
  fi

  install -m 0755 /dev/null "$staging/polytoken-quota"
  (
    cd "$root"
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" \
      go build -trimpath -ldflags '-buildid= -w -X main.Version='"$tag" \
      -o "$staging/polytoken-quota" ./cmd/polytoken-quota
  )
  printf '%s\n' "$tag" > "$staging/VERSION"
  chmod 0644 "$staging/VERSION"

  if ((version_check)); then
    local version_output
    version_output=$(env -i PATH= "$staging/polytoken-quota" --version)
    if [[ "$version_output" != "polytoken-quota $tag" ]]; then
      die "release binary --version output with empty PATH: $version_output"
    fi
  fi

  local archive="$out/polytoken-quota-$os-$arch.tar.gz"
  create_and_inspect_archive "$staging" "$tag" "$archive"
  echo "$archive"
}

cmd_archive() {
  local staging='' tag='' out=''
  while (($#)); do
    case $1 in
      --staging) staging=$2; shift 2 ;;
      --tag) tag=$2; shift 2 ;;
      --out) out=$2; shift 2 ;;
      *) usage ;;
    esac
  done
  [[ -n "$staging" && -n "$tag" && -n "$out" ]] || usage
  [[ -f "$staging/VERSION" && -f "$staging/polytoken-quota" ]] || {
    die "staging directory $staging must contain VERSION and polytoken-quota"
  }
  create_and_inspect_archive "$staging" "$tag" "$out"
  echo "$out"
}

# Regenerate the checksum manifest from the explicit archive list and compare it
# byte for byte with the manifest on disk, so verification covers exactly the
# four expected archives and no others.
cmd_verify() {
  local dir=''
  while (($#)); do
    case $1 in
      --dir) dir=$2; shift 2 ;;
      *) usage ;;
    esac
  done
  [[ -n "$dir" ]] || usage

  local archive
  for archive in "${EXPECTED_ARCHIVES[@]}"; do
    [[ -f "$dir/$archive" ]] || die "missing archive: $archive"
  done
  local archive_names=0
  for archive in "$dir"/polytoken-quota-*.tar.gz; do
    archive_names=$((archive_names + 1))
  done
  [[ "$archive_names" -eq 4 ]] || die "expected exactly four release archives in $dir, found $archive_names"
  [[ -f "$dir/checksums.txt" ]] || die "missing checksums.txt in $dir"

  local hash_cmd
  if command -v sha256sum >/dev/null 2>&1; then
    hash_cmd=(sha256sum)
  elif command -v shasum >/dev/null 2>&1; then
    hash_cmd=(shasum -a 256)
  else
    die "neither sha256sum nor shasum is available"
  fi
  local expected_manifest
  expected_manifest=$(scratch_dir)/expected-checksums.txt
  (
    cd "$dir"
    "${hash_cmd[@]}" "${EXPECTED_ARCHIVES[@]}"
  ) > "$expected_manifest"
  if ! cmp -s "$expected_manifest" "$dir/checksums.txt"; then
    die "checksums.txt in $dir does not match the four expected archives"
  fi
}

main() {
  (($#)) || usage
  local command=$1
  shift
  case $command in
    build) cmd_build "$@" ;;
    archive) cmd_archive "$@" ;;
    verify) cmd_verify "$@" ;;
    *) usage ;;
  esac
}

main "$@"
