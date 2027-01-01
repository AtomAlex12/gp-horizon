#!/bin/sh
set -eu
umask 022
out=${1:?укажите каталог релиза}
mkdir -p "$out"
out=$(CDPATH= cd -- "$out" && pwd)
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

module=github.com/vernette/warpscout
version=v0.19.0
sum='h1:1Vai6j5tECXO9wr2XCjCoQU57mqNsIroKhaC+1F2L5M='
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
# Use the upstream MIPS little-endian archive, pinned independently of the module.
# The installer runs the staged binary before publishing it on each kernel.
archive="warpscout_${version#v}_linux_mipsle.tar.gz"
curl -fsSL --retry 3 "https://github.com/vernette/warpscout/releases/download/$version/$archive" -o "$work/$archive"
printf '%s  %s\n' 72746e84975aef433e714b5e34f978c60871e8140601d4c6cb52c33e73390b01 "$work/$archive" | sha256sum -c -
tar -xOzf "$work/$archive" warpscout >"$work/warpscout-mipsel"
chmod 755 "$work/warpscout-mipsel"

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
cp "$work/warpscout-mipsel" "$work/warpscout-x86_64" "$work/warpscout-aarch64" "$work/warpscout-notices.tar.gz" "$out/"
