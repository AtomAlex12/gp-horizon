#!/bin/sh
set -eu
umask 022
out=${1:?укажите каталог релиза}
mkdir -p "$out"
out=$(CDPATH= cd -- "$out" && pwd)
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

module=github.com/vernette/warpscout
version=v0.16.1
sum='h1:3+qYANQgSZPXGmBz/GxzLIsdNoG8x3y5siE/hL/HapY='
export GOTOOLCHAIN=go1.26.3 GOWORK=off GOENV=off GOFLAGS= GOSUMDB=sum.golang.org
cd "$work"
go mod download -json "$module@$version" > module.json
source=$(python3 -c '
import json, sys
info = json.load(open(sys.argv[1], encoding="utf-8"))
if info.get("Sum") != sys.argv[2] or not info.get("Dir"):
    sys.exit("Контрольная сумма исходников WARPSCOUT не совпала")
print(info["Dir"])
' module.json "$sum")

mkdir -p "$work/notices/dependencies"
: > "$work/modules"
cd "$source"
# Upstream requires Go 1.26.3, which cannot run on Keenetic's MIPS Linux 3.4.
for target in x86_64:amd64 aarch64:arm64; do
    arch=${target%:*}
    export GOOS=linux GOARCH=${target#*:} CGO_ENABLED=0
    go build -mod=readonly -trimpath -buildvcs=false -ldflags "-s -w -X main.version=${version#v}" \
        -o "$work/warpscout-$arch" .
    go list -mod=readonly -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}|{{.Version}}|{{.Dir}}{{end}}{{end}}' . >> "$work/modules"
done

cp LICENSE "$work/notices/WARPSCOUT.LICENSE"
goroot=$(go env GOROOT)
cp "$goroot/LICENSE" "$work/notices/Go.LICENSE"
cp "$goroot/PATENTS" "$work/notices/Go.PATENTS"
printf '%s %s\n' "$module" "$version" > "$work/notices/VERSIONS"
sort -u "$work/modules" > "$work/modules.unique"
while IFS='|' read -r path rev dir; do
    [ -n "$path" ] || continue
    dest="$work/notices/dependencies/$path@$rev"
    mkdir -p "$dest"
    for file in "$dir"/LICENSE* "$dir"/LICENCE* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do
        [ -f "$file" ] || continue
        cp "$file" "$dest/"
    done
done < "$work/modules.unique"
tar -C "$work/notices" -czf "$work/warpscout-notices.tar.gz" .
cp "$work/warpscout-x86_64" "$work/warpscout-aarch64" "$work/warpscout-notices.tar.gz" "$out/"
