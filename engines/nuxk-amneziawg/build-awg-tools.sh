#!/bin/sh
# Build the upstream GPL utility from its src directory.
set -eu

arch=${1:?architecture required}
zig=${2:?path to Zig required}
out=${3:?output file required}
case "$arch" in
    x86_64) set -- -target x86_64-linux-musl ;;
    aarch64) set -- -target aarch64-linux.3.10-musl ;;
    mips) set -- -target mips-linux.3.4-musleabi -march=mips32r2 -msoft-float ;;
    mipsel) set -- -target mipsel-linux.3.4-musleabi -march=mips32r2 -msoft-float ;;
    *) echo "Unsupported awg architecture: $arch" >&2; exit 1 ;;
esac

test "$("$zig" version)" = "0.15.2"
exec "$zig" cc "$@" -static -O2 -std=gnu99 -D_GNU_SOURCE \
    '-DRUNSTATEDIR="/var/run"' -I uapi/linux -o "$out" ./*.c
