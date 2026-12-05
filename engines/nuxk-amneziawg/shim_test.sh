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
case "$*" in
    *' PREROUTING '*)
        case "$*" in
            *'--mark 0x0/0xffffffff'*) branch=0 ;;
            *'--mark 0xffffaaa/0xffffffff'*) branch=1 ;;
            *'--match-set NUXK_HORIZON_SELECTED src'*) branch=selected ;;
            *) exit 1 ;;
        esac
        case "$*" in
            *'--match-set NUXK_HORIZON_AWG_MODE'*) rule="$AWG_TEST_RULES/policy.$branch" ;;
            *'NUXK_HORIZON_BYPASS'*) rule="$AWG_TEST_RULES/guarded.$branch" ;;
            *) rule="$AWG_TEST_RULES/legacy.$branch" ;;
        esac
        case "$*" in
            *' -C '*) test -f "$rule"; exit $? ;;
            *' -A '*) touch "$rule" ;;
            *' -D '*) rm -f "$rule" ;;
        esac
        ;;
    *' -C '*) exit 1 ;;
esac
printf 'iptables %s\n' "$*" >> "$AWG_TEST_TRACE"
EOF
cat > "$scratch/ipset" <<'EOF'
#!/bin/sh
case "$*" in
    'create NUXK_HORIZON_BYPASS hash:mac maxelem 4096 -exist') test -z "${AWG_TEST_NO_MAC:-}" || exit 1 ;;
    'create NUXK_HORIZON_AWG_MODE hash:net family inet maxelem 2 -exist') test -z "${AWG_TEST_NO_MODE:-}" || exit 1 ;;
    'list -n') printf '%s\n' "${AWG_TEST_SET_NAME:-}"; exit 0 ;;
esac
printf 'ipset %s\n' "$*" >> "$AWG_TEST_TRACE"
EOF
chmod +x "$scratch/ip" "$scratch/ipset" "$scratch/iptables"
export AWG_TEST_RULES="$scratch/rules"
mkdir "$AWG_TEST_RULES"

# Load the functions without the command dispatcher and simulate the
# firmware match already being available.
sed '/^case "${1:-}" in/,$d' "$dir/warp-awg-device" > "$scratch/functions"
enable() (
    . "$scratch/functions"
    addrtype_loaded() { return 0; }
    route_enable
)
touch "$AWG_TEST_RULES/legacy.0" "$AWG_TEST_RULES/legacy.1"
touch "$AWG_TEST_RULES/guarded.0" "$AWG_TEST_RULES/guarded.1"
printf '%s\n' block | enable
grep -q '^ip -4 route replace blackhole default metric 32767 table 28278$' "$AWG_TEST_TRACE"
grep -q '^ip -4 rule add pref 28278 fwmark 0x3a4e0000/0xffffffff table 28278$' "$AWG_TEST_TRACE"
grep -q ' -A PREROUTING .*--match-set NUXK_WARP_AWG4 dst .*--mark 0x0/0xffffffff .* ! --match-set NUXK_HORIZON_BYPASS src .* ! --match-set NUXK_HORIZON_AWG_MODE dst -j MARK ' "$AWG_TEST_TRACE"
grep -q ' -A PREROUTING .*--match-set NUXK_WARP_AWG4 dst .*--mark 0xffffaaa/0xffffffff .* ! --match-set NUXK_HORIZON_BYPASS src .* ! --match-set NUXK_HORIZON_AWG_MODE dst -j MARK ' "$AWG_TEST_TRACE"
selected_line=$(grep ' -A PREROUTING .* -m set --match-set NUXK_HORIZON_AWG_MODE dst -m set --match-set NUXK_HORIZON_SELECTED src -j MARK ' "$AWG_TEST_TRACE")
case "$selected_line" in *' --mark '*) exit 1 ;; esac
test ! -e "$AWG_TEST_RULES/legacy.0"
test ! -e "$AWG_TEST_RULES/legacy.1"
test ! -e "$AWG_TEST_RULES/guarded.0"
test ! -e "$AWG_TEST_RULES/guarded.1"
grep -q 'POSTROUTING .* -o awg0 -j MASQUERADE$' "$AWG_TEST_TRACE"

: > "$AWG_TEST_TRACE"
printf '%s\n' block | enable
! grep -q ' -A PREROUTING ' "$AWG_TEST_TRACE"
(
    . "$scratch/functions"
    route_disable
)
test ! -e "$AWG_TEST_RULES/guarded.0"
test ! -e "$AWG_TEST_RULES/guarded.1"
test ! -e "$AWG_TEST_RULES/policy.0"
test ! -e "$AWG_TEST_RULES/policy.1"
test ! -e "$AWG_TEST_RULES/policy.selected"
! grep -q 'ipset destroy NUXK_HORIZON_BYPASS' "$AWG_TEST_TRACE"
! grep -q 'ipset destroy NUXK_HORIZON_AWG_MODE\|ipset destroy NUXK_HORIZON_SELECTED' "$AWG_TEST_TRACE"

: > "$AWG_TEST_TRACE"
export AWG_TEST_NO_MAC=1
printf '%s\n' block | enable
grep -q ' -A PREROUTING .*--mark 0x0/0xffffffff .* -j MARK ' "$AWG_TEST_TRACE"
! grep -q -- '--match-set NUXK_HORIZON_BYPASS' "$AWG_TEST_TRACE"
export AWG_TEST_SET_NAME=NUXK_HORIZON_BYPASS
: > "$AWG_TEST_TRACE"
if printf '%s\n' block | enable > "$scratch/out" 2>&1; then
    echo 'accepted an incompatible reserved set' >&2
    exit 1
fi
test ! -s "$AWG_TEST_TRACE"
unset AWG_TEST_NO_MAC AWG_TEST_SET_NAME

: > "$AWG_TEST_TRACE"
export AWG_TEST_NO_MODE=1
printf '%s\n' block | enable
grep -q ' -A PREROUTING .* ! --match-set NUXK_HORIZON_BYPASS src -j MARK ' "$AWG_TEST_TRACE"
! grep -q -- '--match-set NUXK_HORIZON_AWG_MODE' "$AWG_TEST_TRACE"
export AWG_TEST_SET_NAME=NUXK_HORIZON_AWG_MODE
: > "$AWG_TEST_TRACE"
if printf '%s\n' block | enable > "$scratch/out" 2>&1; then
    echo 'accepted an incompatible reserved selection mode' >&2
    exit 1
fi
! grep -q '^iptables\|^ip ' "$AWG_TEST_TRACE"
unset AWG_TEST_NO_MODE AWG_TEST_SET_NAME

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
echo 'AmneziaWG route shim: OK'
