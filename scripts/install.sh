#!/bin/sh
# Install telepane from a GitHub release of the private repository.
#
#   scripts/install.sh [VERSION]      VERSION such as v0.2.0; default: the latest
#
# Needs the gh CLI, logged in with access to the repository (gh auth login).
# Environment: TELEPANE_VERSION (same as the argument), TELEPANE_INSTALL_DIR
# (default ~/.local/bin).
set -eu

repo="danhper/telepane"
version="${1:-${TELEPANE_VERSION:-}}"
dir="${TELEPANE_INSTALL_DIR:-$HOME/.local/bin}"

die() {
    echo "install.sh: $*" >&2
    exit 1
}

command -v gh >/dev/null 2>&1 || die "the gh CLI is needed because the repository is private: https://cli.github.com"
gh auth status >/dev/null 2>&1 || die "gh is not logged in: run 'gh auth login'"

case "$(uname -s)" in
Linux) os=linux ;;
Darwin) os=darwin ;;
*) die "unsupported operating system: $(uname -s)" ;;
esac
case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
arm64 | aarch64) arch=arm64 ;;
*) die "unsupported architecture: $(uname -m)" ;;
esac

if [ -z "$version" ]; then
    version="$(gh release view --repo "$repo" --json tagName --jq .tagName)" ||
        die "cannot find the latest release"
fi
case "$version" in
v[0-9]*.[0-9]*.[0-9]*) ;;
*) die "version must look like v1.2.3, got '$version'" ;;
esac

archive="telepane_${version}_${os}_${arch}.tar.gz"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT INT TERM

echo "downloading $archive"
gh release download "$version" --repo "$repo" --dir "$tmp" \
    --pattern "$archive" --pattern checksums.txt ||
    die "download failed; does release $version exist?"

want="$(awk -v f="$archive" '$2 == f || $2 == "*" f { print $1 }' "$tmp/checksums.txt")"
[ -n "$want" ] || die "checksums.txt has no entry for $archive"
if command -v sha256sum >/dev/null 2>&1; then
    got="$(sha256sum "$tmp/$archive" | awk '{ print $1 }')"
elif command -v shasum >/dev/null 2>&1; then
    got="$(shasum -a 256 "$tmp/$archive" | awk '{ print $1 }')"
else
    die "need sha256sum or shasum to verify the download"
fi
[ "$got" = "$want" ] || die "checksum mismatch for $archive (got $got, want $want)"

mkdir "$tmp/x"
tar -xzf "$tmp/$archive" -C "$tmp/x"
[ -f "$tmp/x/telepane" ] || die "the archive has no telepane binary"

mkdir -p "$dir"
# Write next to the target and rename, so that a running daemon is never
# replaced half-written. The previous binary stays as telepane.old.
cp "$tmp/x/telepane" "$dir/.telepane.new.$$"
chmod 755 "$dir/.telepane.new.$$"
if [ -f "$dir/telepane" ]; then
    cp -p "$dir/telepane" "$dir/telepane.old"
fi
mv -f "$dir/.telepane.new.$$" "$dir/telepane"

echo "installed telepane $version to $dir/telepane"
case ":$PATH:" in
*":$dir:"*) ;;
*) echo "note: $dir is not in your PATH" ;;
esac
echo
echo "Next: run 'telepane service install' to start the daemon in the background."
echo "If it is already installed, run 'telepane service restart' to use the new version."
