#!/usr/bin/env bash
# Builds the files of a release into dist/: an archive of bealerted and one of ba-utils for
# each platform, and their packages for some of them. "make dist" runs it.
#
#   packaging/dist.sh <version> [linux|darwin|freebsd|netbsd|openbsd]
set -euo pipefail

VERSION=${1:?usage: dist.sh <version> [system]}
SYSTEM=${2:-}
# System, architecture, name in the archives, and architecture of the packages. Go has neither
# 386 nor arm for darwin.
PLATFORMS="
linux   386   386   386
linux   amd64 amd64 amd64
linux   arm64 arm64 arm64
linux   arm/5 armv5 -
linux   arm/6 armv6 -
linux   arm/7 armv7 arm7
darwin  amd64 amd64 -
darwin  arm64 arm64 -
$(for system in freebsd netbsd openbsd; do
	printf "$system %s -\n" "386 386" "amd64 amd64" "arm64 arm64" "arm/5 armv5" "arm/6 armv6" "arm/7 armv7"
done)"

cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p dist

archive() { # <directory> <name>
	tar --owner=0 --group=0 --numeric-owner -czf "dist/$2" -C "$1" .
}

built=0
while read -r system arch name package; do
	[ -n "$system" ] || continue
	[ -z "$SYSTEM" ] || [ "$SYSTEM" = "$system" ] || continue
	built=$((built + 1))
	echo "== $system/$arch"
	export GOOS=$system GOARCH=${arch%/*} GOARM=
	case $arch in */*) GOARM=${arch#*/} ;; esac
	make --no-print-directory build licenses VERSION="$VERSION"

	rm -rf "$work/bealerted" "$work/ba-utils"
	mkdir -p "$work/bealerted" "$work/ba-utils/deploy"/{systemd,sysusers,docker}
	cp -R bin/bealerted bin/THIRD_PARTY_LICENSES README.md CHANGELOG.md LICENSE deploy "$work/bealerted/"
	for directory in systemd sysusers docker; do
		mv "$work/bealerted/deploy/$directory"/ba-* "$work/ba-utils/deploy/$directory/"
	done
	cp bin/ba-* README.md CHANGELOG.md LICENSE "$work/ba-utils/"
	cp bin/THIRD_PARTY_LICENSES.ba-utils "$work/ba-utils/THIRD_PARTY_LICENSES"
	archive "$work/bealerted" "bealerted_v${VERSION}_${system}_$name.tar.gz"
	archive "$work/ba-utils" "ba-utils_v${VERSION}_${system}_$name.tar.gz"
	[ "$package" = - ] || make --no-print-directory package VERSION="$VERSION" PACKAGE_ARCH="$package"
done <<<"$PLATFORMS"
# The packages of a pre-release have a "~" in their names, which GitHub replaces by a point: the
# checksums must have the names of the downloads.
for file in dist/*~*; do
	[ ! -e "$file" ] || mv -- "$file" "${file//\~/.}"
done
[ "$built" -gt 0 ] || { echo "unknown system: $SYSTEM" >&2; exit 2; }
