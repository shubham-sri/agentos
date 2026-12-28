#!/bin/sh
# Builds one archive per system in dist/, each with the licences of what it contains.
set -eu
version=${1:?use: scripts/release.sh v1.2.3}
rm -rf dist
mkdir -p dist/licenses
go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' ./cmd/agentos ./cmd/pipe | sort -u |
while read -r path dir; do
  for file in "$dir"/LICENSE* "$dir"/COPYING*; do
    if [ -f "$file" ]; then cp "$file" "dist/licenses/$(echo "$path" | tr / _)_$(basename "$file")"; fi
  done
done
# Homebrew leaves this file out; golang.org/x/sys carries the same text.
cp "$(go env GOROOT)/LICENSE" dist/licenses/go_LICENSE 2>/dev/null || cp dist/licenses/golang.org_x_sys_LICENSE dist/licenses/go_LICENSE
chmod -R u+w dist
for os in darwin linux; do
  for arch in amd64 arm64; do
    dir=dist/${os}_$arch
    mkdir -p "$dir"
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$dir/agentos" ./cmd/agentos
    cp -R LICENSE README.md dist/licenses "$dir/"
    tar -czf "dist/agentos_${os}_$arch.tar.gz" -C "$dir" .
  done
done
cd dist
if command -v sha256sum >/dev/null; then sha256sum ./*.tar.gz; else shasum -a 256 ./*.tar.gz; fi | sed 's| \./| |' > checksums.txt
cat checksums.txt
