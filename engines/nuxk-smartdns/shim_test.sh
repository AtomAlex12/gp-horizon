#!/bin/sh
# Tests S53smartdns-nuxk against a fake smartdns under a temp root.
#   sh engines/nuxk-smartdns/shim_test.sh
set -eu

HERE=$(cd "$(dirname "$0")" && pwd)
SHIM="$HERE/S53smartdns-nuxk"
ROOT=$(mktemp -d)
export NUXK_ROOT="$ROOT"
export SMARTDNS_BIN="$ROOT/bin/smartdns"
export SMARTDNS_RUN="$ROOT/run"
export SMARTDNS_WAIT=3
trap 'sh "$SHIM" down >/dev/null 2>&1 || true; rm -rf "$ROOT"' EXIT
mkdir -p "$ROOT/bin"

# fake smartdns: -v prints its version; otherwise it daemonizes like the real
# one (the child writes the pid file); a config with "dies" makes it exit
# right after, "nostart" refuses at once
if [ -n "${SMARTDNS_TEST_BINARY:-}" ]; then
    cp "$SMARTDNS_TEST_BINARY" "$SMARTDNS_BIN"
else
    "${CC:-cc}" -o "$SMARTDNS_BIN" "$HERE/testdata/smartdns.c"
fi

fail=0
check() { # check NAME COND...
    name=$1
    shift
    if "$@"; then echo "ok   $name"; else
        echo "FAIL $name"
        fail=1
    fi
}
running() { sh "$SHIM" info | grep -q '^service.running 1'; }
DIR="$ROOT/opt/etc/smartdns-nuxk"

# off: Entware's rc start at boot does nothing
sh "$SHIM" start
check "boot start while off: nothing" sh -c "! sh '$SHIM' info | grep -q '^service.running 1'"

# up without a configuration: a plain error
if sh "$SHIM" up 2>"$ROOT/err"; then check "up without config fails" false; else
    check "up without config fails" grep -q "нет конфигурации" "$ROOT/err"
fi

# set-config: written, started, on
printf 'bind 192.168.1.1:53053\nserver-https https://1.1.1.1/dns-query -interface opkgtun0\n' | sh "$SHIM" set-config >"$ROOT/out"
check "set-config applied" grep -qx applied "$ROOT/out"
check "running" running
check "on for the next boot" test -f "$DIR/on"
check "version" sh -c "sh '$SHIM' info | grep -qx 'version 1.2026.08.05-0921'"
check "audit file reported" sh -c "sh '$SHIM' info | grep -qx 'audit.file $ROOT/run/audit.log'"

# the same again: nothing restarted
pid1=$(cat "$ROOT/opt/var/run/smartdns-nuxk.pid")
printf 'bind 192.168.1.1:53053\nserver-https https://1.1.1.1/dns-query -interface opkgtun0\n' | sh "$SHIM" set-config >"$ROOT/out"
check "same config: unchanged" grep -qx unchanged "$ROOT/out"
check "same pid" test "$pid1" = "$(cat "$ROOT/opt/var/run/smartdns-nuxk.pid")"

# An old process kept the listener but lost its PID file.
rm "$ROOT/opt/var/run/smartdns-nuxk.pid"
check "orphan still detected" running
if printf 'bind 192.168.1.1:53053\nserver-https https://9.9.9.9/dns-query -interface opkgtun0\n' | sh "$SHIM" set-config >"$ROOT/out" 2>"$ROOT/err"; then
    check "orphan replaced for new configuration" grep -qx applied "$ROOT/out"
else
    cat "$ROOT/err"
    check "orphan replaced for new configuration" false
    kill "$pid1" 2>/dev/null || true
    exit 1
fi
check "new resolver configured" grep -Fq 'https://9.9.9.9/' "$DIR/smartdns.conf"
check "new process tracked" sh -c "test '$pid1' != \$(cat '$ROOT/opt/var/run/smartdns-nuxk.pid')"

# A stale PID may belong to an unrelated live process.
sleep 60 &
foreign=$!
printf '%s\n' "$foreign" >"$ROOT/opt/var/run/smartdns-nuxk.pid"
sh "$SHIM" restart
check "stale PID did not stop the unrelated process" kill -0 "$foreign"
kill "$foreign" 2>/dev/null || true
wait "$foreign" 2>/dev/null || true

# a configuration it dies with: the old one back, running
if printf 'bind 192.168.1.1:53053\ndies\n' | sh "$SHIM" set-config 2>"$ROOT/err"; then check "bad config refused" false; else
    check "bad config refused" grep -q "вернул прежнюю" "$ROOT/err"
fi
check "old config back" grep -q opkgtun0 "$DIR/smartdns.conf"
check "running again" running
if printf 'bind 192.168.1.1:53053\nnostart\n' | sh "$SHIM" set-config 2>"$ROOT/err"; then check "refused at start" false; else
    check "refused at start" grep -q "вернул прежнюю" "$ROOT/err"
fi
check "running after refusal" running

# shell in a configuration: refused before anything
if printf 'bind 1.2.3.4:53053\nconf-file $(reboot)\n' | sh "$SHIM" set-config 2>"$ROOT/err"; then check "shell refused" false; else
    check "shell refused" grep -q "недопустимые" "$ROOT/err"
fi
check "config untouched" grep -q opkgtun0 "$DIR/smartdns.conf"

# rc stop at shutdown keeps it on; the next boot starts it
sh "$SHIM" stop
check "stopped" sh -c "! sh '$SHIM' info | grep -q '^service.running 1'"
check "still on" test -f "$DIR/on"
sh "$SHIM" start
check "boot start while on" running

# down: off, and not at the next boot
sh "$SHIM" down
check "down stops" sh -c "! sh '$SHIM' info | grep -q '^service.running 1'"
check "down: off" test ! -f "$DIR/on"
sh "$SHIM" start
check "boot after down: nothing" sh -c "! sh '$SHIM' info | grep -q '^service.running 1'"

# up: on again with the kept configuration
sh "$SHIM" up
check "up" running

# A failed WARP-only configuration must not revive the direct resolver.
direct_conf() { printf 'bind 192.168.1.1:53053\nserver-https https://9.9.9.9/dns-query\n'; }
direct_conf | sh "$SHIM" set-config >"$ROOT/out"
if printf 'bind 1.2.3.4:53053\nconf-file $(reboot)\n' | sh "$SHIM" set-config warp-only >"$ROOT/out" 2>"$ROOT/err"; then
    check "invalid WARP-only config refused" false
fi
check "invalid WARP-only config stopped the direct resolver" sh -c "! sh '$SHIM' info | grep -q '^service.running 1'"
check "invalid WARP-only config disabled direct DNS at boot" test ! -f "$DIR/on"

direct_conf | sh "$SHIM" set-config >"$ROOT/out"
mkdir "$ROOT/fail-mv"
printf '#!/bin/sh\nexit 1\n' >"$ROOT/fail-mv/mv"
chmod +x "$ROOT/fail-mv/mv"
if printf 'bind 192.168.1.1:53053\nserver 127.0.0.1:1 -exclude-default-group\n' |
    PATH="$ROOT/fail-mv:$PATH" sh "$SHIM" set-config warp-only >"$ROOT/out" 2>"$ROOT/err"; then
    check "failed WARP-only config replacement refused" false
else
    check "WARP-only config replacement error reported" grep -q "не удалось заменить конфигурацию" "$ROOT/err"
fi
check "failed WARP-only replacement stopped the direct resolver" sh -c "! sh '$SHIM' info | grep -q '^service.running 1'"
check "failed WARP-only replacement disabled direct DNS at boot" test ! -f "$DIR/on"

direct_conf | sh "$SHIM" set-config >"$ROOT/out"
check "direct resolver initially running" running
if printf 'bind 192.168.1.1:53053\nnostart\n' | sh "$SHIM" set-config warp-only >"$ROOT/out" 2>"$ROOT/err"; then
    check "failed WARP-only config refused" false
fi
check "failed WARP-only config left no direct resolver" sh -c "! sh '$SHIM' info | grep -q '^service.running 1'"
check "old direct config not restored" test ! -f "$DIR/smartdns.conf"
check "old direct resolver not started on boot" test ! -f "$DIR/on"

exit $fail
