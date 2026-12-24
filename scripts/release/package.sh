#!/bin/sh
# Builds the files of a release into build/release.
#
#   package.sh programs             the program, for all platforms
#   package.sh library [GOARCH]     the C library, for the system this runs on
#   package.sh notes                the changelog entry of this version
#
# The version comes from internal/version. The programs need no C compiler and
# are built for all systems at once. The library does need one, so every system
# builds its own.
set -eu
cd "$(dirname "$0")/../.."

version=v$(sed -n 's/^const Version = "\(.*\)"$/\1/p' internal/version/version.go)
[ "$version" != v ] || { echo "no version found" >&2; exit 1; }
out=$PWD/build/release
mkdir -p "$out"

# archive NAME packs the folder NAME.
archive() {
	(
		cd "$out"
		case $1 in
		*windows*) rm -f "$1.zip" && zip -qr "$1.zip" "$1" ;;
		*) tar czf "$1.tar.gz" "$1" ;;
		esac
		rm -r "$1"
	)
	echo "$1"
}

case ${1:-} in
programs)
	for target in darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64 windows/arm64; do
		os=${target%/*} arch=${target#*/}
		name=soldierdb_${version}_${os}_${arch}
		ext=
		[ "$os" != windows ] || ext=.exe
		mkdir -p "$out/$name"
		CGO_ENABLED=0 GOOS=$os GOARCH=$arch \
			go build -trimpath -ldflags '-s -w' -o "$out/$name/soldierdb$ext" ./cmd/soldierdb
		cp README.md CHANGELOG.md LICENSE "$out/$name/"
		archive "$name"
	done
	;;
library)
	os=$(go env GOOS)
	arch=${2:-$(go env GOARCH)}
	name=libsoldierdb_${version}_${os}_${arch}
	file=libsoldierdb.so
	mkdir -p "$out/$name"
	if [ "$os" = darwin ]; then
		file=libsoldierdb.dylib
		case $arch in
		amd64) export CC="xcrun clang -arch x86_64" ;;
		arm64) export CC="xcrun clang -arch arm64" ;;
		esac
	fi
	CGO_ENABLED=1 GOARCH=$arch \
		go build -trimpath -ldflags '-s -w' -buildmode=c-shared -o "$out/$name/$file" ./capi
	if [ "$os" = darwin ]; then
		install_name_tool -id "@rpath/$file" "$out/$name/$file"
		codesign --force --sign - "$out/$name/$file"
	fi
	cp capi/README.md LICENSE "$out/$name/"
	archive "$name"
	;;
notes)
	awk -v want="## ${version#v}" '$0 == want { on = 1; next } /^## / { on = 0 } on' CHANGELOG.md
	;;
*)
	sed -n '2,7p' "$0" >&2
	exit 2
	;;
esac
