#!/bin/sh
# Build release archives for every supported platform into dist/.
#   scripts/build.sh VERSION
set -eu
cd "$(dirname "$0")/.."
version=${1:?usage: scripts/build.sh VERSION}
targets="darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64 windows/arm64"

rm -rf dist
mkdir -p dist
for target in $targets; do
	os=${target%/*}
	arch=${target#*/}
	name=bambuctl_${version}_${os}_${arch}
	dir=dist/$name
	exe=bambuctl
	[ "$os" = windows ] && exe=bambuctl.exe
	mkdir -p "$dir"
	echo "building $name"
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
		-ldflags "-s -w -X main.version=$version" -o "$dir/$exe" .
	cp README.md LICENSE config.example.yaml "$dir/"
	if [ "$os" = windows ]; then
		(cd dist && zip -qr "$name.zip" "$name")
	else
		tar -C dist -czf "dist/$name.tar.gz" "$name"
	fi
	rm -rf "$dir"
done
(cd dist && sha256sum ./*.tar.gz ./*.zip | sed 's# \./# #' > SHA256SUMS)
ls -l dist
