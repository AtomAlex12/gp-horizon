#!/bin/sh
# Build the AWG release assets on Linux x86_64.
set -eu
umask 022

here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
out=${1:?release output directory required}
mkdir -p "$out"
out=$(CDPATH= cd -- "$out" && pwd)
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

daemon=github.com/amnezia-vpn/amneziawg-go
daemon_version=v0.2.20-0.20260709022233-c1e9bb3758e7
daemon_sum='h1:OfKNgJiE0RnUv7gicBPe9bUm4ZEJDyPlb7MuLvQQHOg='
tools_version=3.1.20260812
tools_dir=amneziawg-tools-$tools_version
zig_dir=zig-x86_64-linux-0.15.2
export GOTOOLCHAIN=go1.25.12 GOWORK=off GOENV=off GOFLAGS= GOSUMDB=sum.golang.org
export ZIG_GLOBAL_CACHE_DIR="$work/zig-global" ZIG_LOCAL_CACHE_DIR="$work/zig-local"

fetch() {
    url=$1
    file=$2
    hash=$3
    if [ -n "${AWG_INPUT_DIR:-}" ]; then
        cp "${AWG_INPUT_DIR%/}/$file" "$work/$file"
    else
        curl --fail --location --silent --show-error --retry 2 --output "$work/$file" "$url"
    fi
    (cd "$work" && printf '%s  %s\n' "$hash" "$file" | sha256sum --check --quiet)
}

fetch "https://ziglang.org/download/0.15.2/$zig_dir.tar.xz" "$zig_dir.tar.xz" \
    02aa270f183da276e5b5920b1dac44a63f1a49e55050ebde3aecc9eb82f93239
fetch "https://codeload.github.com/amnezia-vpn/amneziawg-tools/tar.gz/refs/tags/v$tools_version" "$tools_dir.tar.gz" \
    dbd8ce0748d835d18f30bb76720246b7bfc80bd09cd17c379b1c59f683a18493
tar -C "$work" -xf "$work/$zig_dir.tar.xz"
tar -C "$work" -xzf "$work/$tools_dir.tar.gz"

cd "$work"
go mod download -json "$daemon@$daemon_version" > daemon.json
module=$(python3 -c '
import json
import sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
if d.get("Sum") != sys.argv[2] or not d.get("Dir"):
    sys.exit("AmneziaWG Go module checksum mismatch")
print(d["Dir"])
' daemon.json "$daemon_sum")
cp -R "$module" "$work/daemon-mips"
chmod -R u+rwX "$work/daemon-mips"
patch --fuzz=0 -p1 -d "$work/daemon-mips" < "$here/mips-ifreq-alignment.patch"

mkdir -p "$work/release" "$work/notices/dependencies"
: > "$work/dependencies"
for arch in x86_64 aarch64 mips mipsel; do
    source=$module
    case "$arch" in
        x86_64) goarch=amd64 ;;
        aarch64) goarch=arm64 ;;
        mips) goarch=mips; source="$work/daemon-mips" ;;
        mipsel) goarch=mipsle; source="$work/daemon-mips" ;;
    esac
    echo "Building AmneziaWG for $arch"
    (
        cd "$source"
        export GOOS=linux GOARCH="$goarch" GOAMD64=v1 GOARM64=v8.0 GOMIPS=softfloat CGO_ENABLED=0
        go build -mod=readonly -trimpath -buildvcs=false -o "$work/amneziawg-go" .
        go list -mod=readonly -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}|{{.Version}}|{{.Dir}}{{end}}{{end}}' . \
            >> "$work/dependencies"
    )
    (
        cd "$work/$tools_dir/src"
        sh "$here/build-awg-tools.sh" "$arch" "$work/$zig_dir/zig" "$work/awg"
    )
    python3 "$here/package-awg.py" "$arch" "$work/amneziawg-go" "$work/awg" "$work/release"
done

cp "$module/LICENSE" "$work/notices/amneziawg-go.LICENSE"
goroot=$(go env GOROOT)
cp "$goroot/LICENSE" "$work/notices/go.LICENSE"
cp "$goroot/PATENTS" "$work/notices/go.PATENTS"
cp "$work/$tools_dir/COPYING" "$work/notices/amneziawg-tools.COPYING"
cp "$work/$zig_dir/LICENSE" "$work/notices/zig.LICENSE"
cp "$work/$zig_dir/lib/libc/musl/COPYRIGHT" "$work/notices/musl.COPYRIGHT"
cp "$here/mips-ifreq-alignment.patch" "$work/notices/"
printf 'amneziawg-go %s\namneziawg-tools v%s\nGo %s\nZig 0.15.2\n' \
    "$daemon_version" "$tools_version" "$GOTOOLCHAIN" > "$work/notices/VERSIONS"
sort -u "$work/dependencies" > "$work/dependencies-unique"
while IFS='|' read -r path version dir; do
    [ -n "$path" ] || continue
    notice="$work/notices/dependencies/$path@$version"
    mkdir -p "$notice"
    for file in "$dir"/LICENSE* "$dir"/LICENCE* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do
        [ -f "$file" ] || continue
        cp "$file" "$notice/"
    done
done < "$work/dependencies-unique"
tar -C "$work/notices" -czf "$work/release/nuxk-awg-notices.tar.gz" .
cp "$here/build-awg-tools.sh" "$work/"
tar -C "$work" -czf "$work/release/nuxk-awg-tools-source.tar.gz" "$tools_dir" build-awg-tools.sh
cp "$work/release/"*.tar.gz "$out/"
