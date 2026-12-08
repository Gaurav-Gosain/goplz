#!/bin/sh
# Install goplz from a GitHub release.
#
#   curl -fsSL https://raw.githubusercontent.com/Gaurav-Gosain/goplz/main/install.sh | sh
#   curl -fsSL https://raw.githubusercontent.com/Gaurav-Gosain/goplz/main/install.sh | sh -s -- v0.1.0
#
# The binary goes to ~/.local/bin/goplz. GOPLZ_INSTALL_DIR changes the directory.
# The install needs curl, tar and sha256sum or shasum. goplz needs the go command.
{ # The braces make sh read the whole script before it runs, so a cut download does nothing.
set -eu
REPO=Gaurav-Gosain/goplz
DIR=${GOPLZ_INSTALL_DIR:-$HOME/.local/bin}
version=${1:-${GOPLZ_VERSION:-latest}}

say() { printf '%s\n' "$*"; }
die() { printf 'goplz install: %s\n' "$*" >&2; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || die "$1 is not installed. $2"; }

need curl "Install curl, then run the installer again."
need tar "Install tar, then run the installer again."
if command -v sha256sum >/dev/null 2>&1; then sum="sha256sum"
elif command -v shasum >/dev/null 2>&1; then sum="shasum -a 256"
else die "sha256sum or shasum is not installed. Install one of them, then run the installer again."
fi

os=$(uname -s)
arch=$(uname -m)
case $os/$arch in
Linux/x86_64 | Linux/amd64) target=linux_amd64 ;;
Linux/aarch64 | Linux/arm64) target=linux_arm64 ;;
Darwin/arm64) target=darwin_arm64 ;;
Darwin/x86_64)
	# A shell under Rosetta on Apple silicon reports x86_64.
	if [ "$(sysctl -n hw.optional.arm64 2>/dev/null || echo 0)" = 1 ]; then
		target=darwin_arm64
	else
		target=darwin_amd64
	fi
	;;
*) die "there is no release for $os/$arch. Install with: go install github.com/$REPO/cmd/goplz@latest" ;;
esac

# The Linux release binaries need glibc 2.34 or newer.
if [ "$os" = Linux ]; then
	glibc=$(getconf GNU_LIBC_VERSION 2>/dev/null | awk '{ print $2 }') || glibc=
	case $glibc in
	'') die "the release binaries need glibc 2.34 or newer, and this system has no glibc. Install with: go install github.com/$REPO/cmd/goplz@latest" ;;
	esac
	major=${glibc%%.*} minor=${glibc#*.}
	minor=${minor%%.*}
	if [ "$major" -lt 2 ] || { [ "$major" = 2 ] && [ "$minor" -lt 34 ]; }; then
		die "the release binaries need glibc 2.34 or newer, and this system has glibc $glibc. Install with: go install github.com/$REPO/cmd/goplz@latest"
	fi
fi

# GOPLZ_RELEASE_BASE (for tests) replaces the release download URL, and may be a file:// URL.
proto='=https'
if [ -n "${GOPLZ_RELEASE_BASE:-}" ]; then proto='=https,file'; fi
get() { curl -fsSL --proto "$proto" --tlsv1.2 --retry 3 "$@"; }

if [ "$version" = latest ] && [ -n "${GOPLZ_RELEASE_BASE:-}" ]; then
	die "give the version with GOPLZ_RELEASE_BASE"
elif [ "$version" = latest ]; then
	# The newest release, from the redirect of releases/latest (no API rate limit).
	url=$(get -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest") ||
		die "cannot reach github.com. Check the network, then run the installer again."
	version=${url##*/}
	case $version in v[0-9]*) ;; *) die "there is no goplz release yet. Install with: go install github.com/$REPO/cmd/goplz@latest" ;; esac
fi
case $version in
v[0-9]*.[0-9]*.[0-9]*) ;;
*) die "$version is not a release version. Give a version like v0.1.0." ;;
esac

base=${GOPLZ_RELEASE_BASE:-https://github.com/$REPO/releases/download/$version}
mkdir -p "$DIR"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT INT TERM

get -o "$tmp/SHA256SUMS" "$base/SHA256SUMS" || die "cannot download $base/SHA256SUMS"
# The archive name ends in its compiler. The marmot build comes first, then the go build.
name=
for c in marmot gc; do
	if awk -v f="goplz_${version}_${target}_$c.tar.gz" '$2 == f || $2 == "*" f { found = 1 } END { exit !found }' "$tmp/SHA256SUMS"; then
		name=goplz_${version}_${target}_$c
		break
	fi
done
[ -n "$name" ] || die "release $version has no archive for $target"

say "Downloading $name.tar.gz"
get -o "$tmp/$name.tar.gz" "$base/$name.tar.gz" || die "cannot download $base/$name.tar.gz"

want=$(awk -v f="$name.tar.gz" '$2 == f || $2 == "*" f { print $1 }' "$tmp/SHA256SUMS")
[ -n "$want" ] || die "SHA256SUMS has no line for $name.tar.gz"
got=$(cd "$tmp" && $sum "$name.tar.gz" | awk '{ print $1 }')
[ "$got" = "$want" ] || die "the SHA-256 of $name.tar.gz is $got, but SHA256SUMS says $want. The download is not used."
say "SHA-256 checked: $got"

(cd "$tmp" && tar -xzf "$name.tar.gz") || die "cannot unpack $name.tar.gz"
[ -x "$tmp/$name/goplz" ] || die "$name.tar.gz has no goplz binary"
# mv replaces the file in one step, so a running goplz keeps its old binary.
cp "$tmp/$name/goplz" "$DIR/.goplz.new"
mv -f "$DIR/.goplz.new" "$DIR/goplz"
say "Installed $("$DIR/goplz" version 2>/dev/null || echo "goplz $version") in $DIR/goplz"

case ":$PATH:" in
*":$DIR:"*) ;;
*)
	say ""
	say "Add $DIR to your PATH:"
	case ${SHELL##*/} in
	fish) say "  fish_add_path $DIR" ;;
	zsh) say "  echo 'export PATH=\"$DIR:\$PATH\"' >> ~/.zshrc" ;;
	bash) say "  echo 'export PATH=\"$DIR:\$PATH\"' >> ~/.bashrc" ;;
	*) say "  export PATH=\"$DIR:\$PATH\"" ;;
	esac
	;;
esac
command -v go >/dev/null 2>&1 || say "goplz runs the go command. Install Go from https://go.dev/dl/."
exit 0
}
