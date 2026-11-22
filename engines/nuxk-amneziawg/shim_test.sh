#!/bin/sh
set -eu

dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT HUP INT TERM
export PATH="$scratch:$PATH"
export AWG_TEST_TRACE="$scratch/trace"

cat > "$scratch/ip" <<'EOF'
#!/bin/sh
case "$*" in
    '-4 rule show') printf '%s\n' "${AWG_TEST_RULE:-}"; exit 0 ;;
    '-4 route show table 28278') exit 0 ;;
    'link show dev awg0') exit 1 ;;
esac
printf 'ip %s\n' "$*" >> "$AWG_TEST_TRACE"
EOF
cat > "$scratch/iptables" <<'EOF'
#!/bin/sh
case "$*" in *' -C '*) exit 1 ;; esac
printf 'iptables %s\n' "$*" >> "$AWG_TEST_TRACE"
EOF
cat > "$scratch/ipset" <<'EOF'
#!/bin/sh
printf 'ipset %s\n' "$*" >> "$AWG_TEST_TRACE"
EOF
chmod +x "$scratch/ip" "$scratch/ipset" "$scratch/iptables"

# Load the functions without the command dispatcher and simulate the
# firmware match already being available.
sed '/^case "${1:-}" in/,$d' "$dir/warp-awg-device" > "$scratch/functions"
enable() (
    . "$scratch/functions"
    addrtype_loaded() { return 0; }
    route_enable
)
printf '%s\n' block | enable
grep -q '^ip -4 route replace blackhole default metric 32767 table 28278$' "$AWG_TEST_TRACE"
grep -q '^ip -4 rule add pref 28278 fwmark 0x3a4e0000/0xffffffff table 28278$' "$AWG_TEST_TRACE"
grep -q 'PREROUTING .*--match-set NUXK_WARP_AWG4 dst .*--mark 0x0/0xffffffff' "$AWG_TEST_TRACE"
grep -q 'PREROUTING .*--match-set NUXK_WARP_AWG4 dst .*--mark 0xffffaaa/0xffffffff' "$AWG_TEST_TRACE"
grep -q 'POSTROUTING .* -o awg0 -j MASQUERADE$' "$AWG_TEST_TRACE"

: > "$AWG_TEST_TRACE"
export AWG_TEST_RULE='28278: from all fwmark 0x10 lookup 50'
if printf '%s\n' block | enable > "$scratch/out" 2>&1; then
    echo 'reserved rule priority was occupied' >&2
    exit 1
fi
test ! -s "$AWG_TEST_TRACE"

cat > "$scratch/curl" <<'EOF'
#!/bin/sh
if [ "$#" -ne 11 ] || [ "$5" != '--interface' ] || [ "$6" != 'awg0' ] ||
    [ "$9" != '--resolve' ] || [ "${10}" != 'one.one.one.one:443:1.1.1.1' ] ||
    [ "${11}" != 'https://one.one.one.one/cdn-cgi/trace' ]; then
    exit 1
fi
printf 'ip=192.0.2.2\nwarp=on\ncolo=TST\n'
EOF
chmod +x "$scratch/curl"
# The fake curl rejects unexpected operands in the real probe.
(
    . "$scratch/functions"
    owned() { return 0; }
    link_exists() { return 0; }
    probe
) > "$scratch/probe"
grep -qx 'warp on' "$scratch/probe"
grep -qx 'ok 1' "$scratch/probe"

cat > "$scratch/awg" <<'EOF'
#!/bin/sh
case "$*" in
    'show awg0 public-key') exit 0 ;;
    'show awg0 latest-handshakes') printf 'peer-a 0\npeer-b 1795280000\npeer-c 1795281000\n' ;;
    'setconf awg0 /proc/self/fd/0') grep -qx '\[Interface\]' "$3" ;;
    *) exit 1 ;;
esac
EOF
cat > "$scratch/amneziawg-go" <<'EOF'
#!/bin/sh
exit 0
EOF
chmod +x "$scratch/awg" "$scratch/amneziawg-go"
(
    . "$scratch/functions"
    owned() { pid=1; device_tool="$scratch/awg"; }
    link_exists() { return 0; }
    info
) > "$scratch/info"
grep -qx 'tunnel.handshake_unix 1795281000' "$scratch/info"
(
    . "$scratch/functions"
    pidfile="$scratch/stale-pid"
    touch "$pidfile"
    owned() { return 1; }
    link_exists() { return 0; }
    stop() { printf 'stop\n'; }
    stop_if_owned
    link_exists() { return 1; }
    stop_if_owned
) > "$scratch/retire"
test "$(cat "$scratch/retire")" = stop
(
    . "$scratch/functions"
    install_lock="$scratch/start-lock"
    rundir="$scratch/start"
    pidfile="$rundir/pid"
    check() { return 0; }
    owned() { return 1; }
    link_exists() { return 0; }
    stop() { return 0; }
    unset AWG_TEST_RULE
    printf '192.0.2.2/32 1280\n[Interface]\n' | start
)

if sh "$dir/warp-awg-device" check > "$scratch/out" 2>&1; then
    echo 'accepted an ip binary without iproute2 version information' >&2
    exit 1
fi
grep -q 'ip-full' "$scratch/out"

: > "$AWG_TEST_TRACE"
(
    . "$scratch/functions"
    export AWG_TEST_RULE='28277: from all oif awg0 [detached] lookup 28277 '
    remove_probe_route
    export AWG_TEST_RULE='28278: from all fwmark 0x3a4e0000 lookup 28278 '
    route_check
)
grep -qx 'ip -4 rule del pref 28277 oif awg0 table 28277' "$AWG_TEST_TRACE"

(
    . "$scratch/functions"
    addrtype_loaded() { test -f "$scratch/addrtype"; }
    load_addrtype() { touch "$scratch/addrtype"; }
    require_addrtype
    test -f "$scratch/addrtype"
)
# A private pair takes precedence, a partial pair leaves the manual pair intact.
mkdir "$scratch/bundle"
cp "$scratch/amneziawg-go" "$scratch/bundle/amneziawg-go"
cat > "$scratch/bundle/awg" <<'EOF'
#!/bin/sh
case "$*" in
    'show awg0 public-key') exit 0 ;;
    'setconf awg0 /proc/self/fd/0') echo 'bundled awg selected' >> "$AWG_TEST_TRACE" ;;
    *) exit 1 ;;
esac
EOF
chmod +x "$scratch/bundle/awg"
(
    . "$scratch/functions"
    bundle_dir="$scratch/bundle"
    install_lock="$scratch/bundled-start-lock"
    rundir="$scratch/bundled-start"
    pidfile="$rundir/pid"
    check() { return 0; }
    owned() { return 1; }
    link_exists() { return 0; }
    stop() { return 0; }
    unset AWG_TEST_RULE
    printf '192.0.2.2/32 1280\n[Interface]\n' | start
)
grep -qx 'bundled awg selected' "$AWG_TEST_TRACE"
(
    . "$scratch/functions"
    bundle_dir="$scratch/bundle"
    procdir="$scratch/proc"
    pidfile="$scratch/legacy-pid"
    mkdir -p "$procdir/42"
    printf '42\n' > "$pidfile"
    expected_legacy=$(command -v amneziawg-go)
    readlink() {
        case "$1" in
            "$procdir/42/exe") printf '%s\n' "$expected_legacy" ;;
            *) command readlink "$@" ;;
        esac
    }
    printf '%s\000-f\000awg0\000' "$expected_legacy" > "$procdir/42/cmdline"
    owned
    test "$device_tool" = "$scratch/awg"
    link_exists() { return 0; }
    info | grep -qx 'tunnel.handshake_unix 1795281000'
    printf '%s\000-f\000someone-elses-device\000' "$expected_legacy" > "$procdir/42/cmdline"
    if owned; then
        echo 'accepted a process using the same executable for another interface' >&2
        exit 1
    fi
)
# While the installer owns the activation lock, a scheduled start must leave
# the process and probing routes alone.
(
    . "$scratch/functions"
    install_lock="$scratch/installer-lock"
    mkdir "$install_lock"
    check() { echo 'unexpected route or dependency check' >> "$AWG_TEST_TRACE"; return 1; }
    : > "$AWG_TEST_TRACE"
    if (start) > "$scratch/out" 2>&1; then
        echo 'started during package activation' >&2
        exit 1
    fi
    test ! -s "$AWG_TEST_TRACE"
    test -d "$install_lock"
)
test ! -e "$scratch/start-lock"
test ! -e "$scratch/bundled-start-lock"
echo 'AmneziaWG route shim: OK'
