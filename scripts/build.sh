#!/bin/sh
# Build release archives into dist/:
#   bambuctl_VERSION_OS_ARCH        the client commands, for every platform
#   bambuctl-serve_VERSION_OS_ARCH  the client commands and serve (Linux)
#   scripts/build.sh VERSION
set -eu
cd "$(dirname "$0")/.."
version=${1:?usage: scripts/build.sh VERSION}
client_targets="darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64 windows/arm64"
serve_targets="linux/amd64 linux/arm64"

# build PRODUCT TAGS OS/ARCH
build() {
	product=$1
	tags=$2
	os=${3%/*}
	arch=${3#*/}
	name=${product}_${version}_${os}_${arch}
	dir=dist/$name
	exe=bambuctl
	[ "$os" = windows ] && exe=bambuctl.exe
	mkdir -p "$dir"
	echo "building $name"
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -tags "$tags" \
		-ldflags "-s -w -X main.version=$version" -o "$dir/$exe" .
	cp README.md LICENSE config.example.yaml "$dir/"
	if [ "$os" = windows ]; then
		(cd dist && zip -qr "$name.zip" "$name")
	else
		tar -C dist -czf "dist/$name.tar.gz" "$name"
	fi
	rm -rf "$dir"
}

rm -rf dist
mkdir -p dist
for target in $client_targets; do
	build bambuctl "" "$target"
done
for target in $serve_targets; do
	build bambuctl-serve serve "$target"
done
(cd dist && sha256sum ./*.tar.gz ./*.zip | sed 's# \./# #' > SHA256SUMS)
ls -l dist
