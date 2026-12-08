#!/bin/sh
# Tests S51nfqws2-nuxk against a fake stock nfqws2-keenetic under a temp root.
#   sh engines/nuxk-nfqws2/shim_test.sh
set -eu

HERE=$(cd "$(dirname "$0")" && pwd)
SHIM="$HERE/S51nfqws2-nuxk"
ROOT=$(mktemp -d)
trap 'kill "$SLEEPER" 2>/dev/null || true; rm -rf "$ROOT"' EXIT
export NUXK_ROOT="$ROOT"

mkdir -p "$ROOT/opt/etc/init.d" "$ROOT/opt/etc/nfqws2/lists" "$ROOT/opt/var/run" "$ROOT/opt/usr/bin" "$ROOT/bin"
if [ -n "${NUXK_NFQWS2_TEST_CORE:-}" ]; then
    ln -s "$NUXK_NFQWS2_TEST_CORE" "$ROOT/opt/usr/bin/nuxk-core"
else
    cat >"$ROOT/opt/usr/bin/nuxk-core" <<'EOF'
#!/bin/sh
[ "$1" = -nfqws2-lock ] || exit 2
shift
# The minimal Entware test image already provides Python for the installer
# fixtures. Use the same kernel lock without assuming util-linux is present.
exec python3 -c '
import fcntl
import os
import sys
import time

path = os.path.join(os.environ["NUXK_ROOT"], "opt/var/run/nuxk-nfqws2.lock")
fd = os.open(path, os.O_CREAT | os.O_RDWR, 0o600)
deadline = time.monotonic() + 5
while True:
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        break
    except BlockingIOError:
        if time.monotonic() >= deadline:
            sys.exit(1)
        time.sleep(0.05)
os.dup2(fd, 9)
os.set_inheritable(9, True)
os.environ["NUXK_NFQWS2_LOCKED"] = "1"
os.execvp("sh", ["sh", *sys.argv[1:]])
' "$@"
EOF
    chmod +x "$ROOT/opt/usr/bin/nuxk-core"
fi
cat >"$ROOT/bin/iptables" <<'EOF'
#!/bin/sh
if [ -f "$NUXK_ROOT/foreign-rules" ]; then
    printf '%s\n' '-A POSTROUTING -j nfqws_post' '-A nfqws_post -j NFQUEUE --queue-num 400 --queue-bypass'
    exit 0
fi
if [ -f "$NUXK_ROOT/firewall" ]; then
    printf '%s\n' '-A POSTROUTING -j nfqws_post' '-A nfqws_post -j NFQUEUE --queue-num 300 --queue-bypass'
    if [ ! -f "$NUXK_ROOT/missing-incoming" ]; then
        printf '%s\n' '-A INPUT -j nfqws_pre' '-A FORWARD -j nfqws_pre' '-A nfqws_pre -j NFQUEUE --queue-num 300 --queue-bypass'
    fi
fi
EOF
chmod +x "$ROOT/bin/iptables"
ln -s iptables "$ROOT/bin/ip6tables"
export PATH="$ROOT/bin:$PATH"
cat >"$ROOT/opt/etc/nfqws2/nfqws2.conf" <<'EOF'
ISP_INTERFACE="eth3"
NFQUEUE_NUM=300
NFQWS_EXTRA_ARGS="$MODE_AUTO"
EOF
echo 'ISP_INTERFACE="ppp0"' >"$ROOT/opt/etc/nfqws2/nfqws2.conf.run"
printf 'a.com\nb.com\n' >"$ROOT/opt/etc/nfqws2/lists/user.list"

fail=0
check() { # check DESC ACTUAL EXPECTED
    if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1: got '$2', want '$3'"; fail=1; fi
}
kv() { sh "$SHIM" info | sed -n "s/^$1 //p"; }
mode() { LC_ALL=C ls -ld "$1" | cut -c1-10; }

check "stopped when no pidfile" "$(kv service.running)" "0"
check "runtime WAN wins over conf" "$(kv config.iface)" "ppp0"
check "queue from conf" "$(kv config.nfqueue_num)" "300"
check "mode parsed" "$(kv config.mode)" "auto"
check "desync count" "$(kv lists.desync_count)" "2"
check "items listed" "$(sh "$SHIM" info | grep -c '^item ')" "2"

sleep 60 &
SLEEPER=$!
export SLEEPER

# The queue belongs to the daemon child, whose PID differs from the port ID.
PROC="$ROOT/proc"
export PROC
fixture="$ROOT/daemon"
mkdir -p "$fixture/fd" "$PROC/net/netfilter"
printf '%s\n' nfqws2 >"$fixture/comm"
ln -s /opt/usr/bin/nfqws2 "$fixture/exe"
printf '%s\000' /opt/usr/bin/nfqws2 --daemon --pidfile=/opt/var/run/nfqws2.pid --qnum=300 >"$fixture/cmdline"
printf '%s (nfqws2) S 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 123\n' "$SLEEPER" >"$fixture/stat"
ln -s 'socket:[12345]' "$fixture/fd/6"
printf 'socket protocol port groups rmem wmem dump locks drops inode\n0 12 765 0 0 0 0 0 0 12345\n' >"$PROC/net/netlink"
cat >"$ROOT/opt/etc/init.d/S51nfqws2" <<'EOF'
#!/bin/sh
root=$NUXK_ROOT
pidfile="$root/opt/var/run/nfqws2.pid"
table="$PROC/net/netfilter/nfnetlink_queue"
echo "stock $1" >>"$root/stock.log"
case "$1" in
start)
    if [ -e "$root/pause-stock" ]; then
        touch "$root/stock-entered"
        attempts=0
        until [ -e "$root/release-stock" ] || [ "$attempts" -ge 10 ]; do
            attempts=$((attempts + 1))
            sleep 1
        done
    fi
    [ ! -s "$table" ] || exit 1
    ! grep -q 'lua-desync=broken' "$root/opt/etc/nfqws2/nfqws2.conf" || exit 1
    conf="$root/opt/etc/nfqws2/nfqws2.conf"
    if [ -f "$root/refuse-excluded" ] && grep -q '^POLICY_EXCLUDE=1' "$conf"; then exit 1; fi
    cp -PR "$root/daemon" "$PROC/$SLEEPER"
    printf '%s\n' "$SLEEPER" >"$pidfile"
    printf '300 765 0 2 65531 0 0 0 1\n' >"$table"
    if grep -Eq '^POLICY_NAME="(nuxk-nfqws2-scope|Horizon)"' "$conf"; then
        printf 'POLICY_MARK="0xd/0x0fffffff"\n' >"$conf.run"
    fi
    if [ ! -e "$root/block-firewall" ]; then touch "$root/firewall"; fi
    ;;
stop)
    [ "$(cat "$pidfile")" = "$SLEEPER" ] || exit 1
    rm -rf "$PROC/$SLEEPER"
    rm -f "$pidfile" "$root/firewall" "$root/opt/etc/nfqws2/nfqws2.conf.run"
    if [ -e "$root/delay-release" ]; then
        (sleep 1; : >"$table") </dev/null >/dev/null 2>&1 &
    else
        : >"$table"
    fi
    ;;
reload) [ ! -e "$root/reload-fails" ] ;;
firewall_iptables | firewall_ip6tables) touch "$root/firewall"; rm -f "$root/missing-incoming" ;;
firewall_stop) rm -f "$root/firewall" ;;
*) exit 1 ;;
esac
EOF
chmod +x "$ROOT/opt/etc/init.d/S51nfqws2"
check "first start" "$(sh "$SHIM" start && kv service.running)" "1"
check "pid reported" "$(kv service.pid)" "$SLEEPER"
check "rule and hook reported" "$(kv firewall.installed)" "1"
touch "$ROOT/missing-incoming"
check "partial firewall is marked for repair" "$(kv service.needs_repair)" "1"
check "start restores incoming rules" "$(sh "$SHIM" start && kv firewall.installed)" "1"
check "partial firewall repair keeps the daemon" "$(tail -n 1 "$ROOT/stock.log")" "stock firewall_iptables"
rm -f "$ROOT/opt/var/run/nfqws2.pid"
check "orphan owning the queue is reported" "$(kv service.pid)" "$SLEEPER"
check "start adopts orphan without opening a second instance" "$(sh "$SHIM" start && cat "$ROOT/opt/var/run/nfqws2.pid")" "$SLEEPER"
check "start is idempotent" "$(grep -c '^stock start$' "$ROOT/stock.log")" "1"
printf '300 -4097 0 2 65531 0 0 0 1\n' >"$PROC/net/netfilter/nfnetlink_queue"
printf '0 12 4294963199 0 0 0 0 0 0 12345\n' >"$PROC/net/netlink"
check "signed old-kernel port resolves to the same daemon" "$(kv service.pid)" "$SLEEPER"
printf '300 765 0 2 65531 0 0 0 1\n' >"$PROC/net/netfilter/nfnetlink_queue"
printf '0 12 765 0 0 0 0 0 0 12345\n' >"$PROC/net/netlink"
rm -f "$ROOT/firewall" "$ROOT/opt/var/run/nfqws2.pid"
mkdir "$PROC/987654"
printf 'opkg\n' >"$PROC/987654/comm"
printf '%s\000' /opt/bin/opkg upgrade nfqws2-keenetic >"$PROC/987654/cmdline"
check "package upgrade marks the orphan for repair" "$(kv service.needs_repair)" "1"
if sh "$SHIM" start 2>"$ROOT/err"; then check "upgrade defers Horizon start" 0 1; fi
check "upgrade refusal names opkg" "$(grep -c 'opkg' "$ROOT/err")" "1"
rm -rf "$PROC/987654"
check "after update adopts the old process and restores rules" "$(sh "$SHIM" start && kv firewall.installed)" "1"
check "package recovery still has a single process start" "$(grep -c '^stock start$' "$ROOT/stock.log")" "1"
ln -sfn '/opt/usr/bin/nfqws2 (deleted)' "$PROC/$SLEEPER/exe"
check "replaced binary requires recovery" "$(kv service.needs_repair)" "1"
check "recovery starts the new binary" "$(sh "$SHIM" start && readlink "$PROC/$SLEEPER/exe")" "/opt/usr/bin/nfqws2"
touch "$ROOT/delay-release"
check "restart waits for the daemon socket to release" "$(sh "$SHIM" restart && kv service.running)" "1"
rm -f "$ROOT/delay-release"
printf '300 766 0 2 65531 0 0 0 1\n' >"$PROC/net/netfilter/nfnetlink_queue"
old_calls=$(wc -l <"$ROOT/stock.log")
if sh "$SHIM" restart 2>"$ROOT/err"; then check "foreign queue refuses restart" 0 1; fi
check "foreign queue reports the Netlink port" "$(grep -c 'Netlink Port ID 766' "$ROOT/err")" "1"
check "foreign queue does not call the package lifecycle" "$(wc -l <"$ROOT/stock.log")" "$old_calls"
printf '300 765 0 2 65531 0 0 0 1\n' >"$PROC/net/netfilter/nfnetlink_queue"

check "apply-desync output" "$(umask 077; printf 'x.com\ny.com\nz.com' | sh "$SHIM" apply-desync)" "applied 3"
check "user.list replaced" "$(cat "$ROOT/opt/etc/nfqws2/lists/user.list" | tr '\n' ',')" "x.com,y.com,z.com,"
check "user.list readable by daemon under a private umask" "$(mode "$ROOT/opt/etc/nfqws2/lists/user.list")" "-rw-r--r--"
check "reload sent while running" "$(tail -n 1 "$ROOT/stock.log")" "stock reload"
check "no temp file left" "$(ls -A "$ROOT/opt/etc/nfqws2/lists" | grep -c nuxk || true)" "0"

(umask 077; printf '162.159.198.2\n203.0.113.9\n' | sh "$SHIM" apply-endpoints >/dev/null)
check "endpoints written" "$(kv lists.endpoints_count)" "2"
check "endpoints.list readable by daemon under a private umask" "$(mode "$ROOT/opt/etc/nfqws2/lists/endpoints.list")" "-rw-r--r--"
printf '' | sh "$SHIM" apply-endpoints >/dev/null
check "empty input clears endpoints" "$(kv lists.endpoints_count)" "0"

# --- apply-strategies: NFQWS_ARGS_CUSTOM + nuxk-sN.list, restart, restore ---
C="$ROOT/opt/etc/nfqws2/nfqws2.conf"
L="$ROOT/opt/etc/nfqws2/lists"
echo 'NFQWS_ARGS_CUSTOM=""' >>"$C"
good='--filter-tcp=443 --filter-l7=tls --hostlist=/opt/etc/nfqws2/lists/nuxk-s1.list --payload=tls_client_hello --lua-desync=multisplit:pos=1'
spec="list nuxk-s1.list
rutracker.org
browserleaks.com
.
custom $good"
check "apply-strategies" "$(umask 077; printf '%s\n' "$spec" | sh "$SHIM" apply-strategies)" "applied"
check "strategy hostlist" "$(tr '\n' , <"$L/nuxk-s1.list")" "rutracker.org,browserleaks.com,"
check "strategy hostlist readable by daemon under a private umask" "$(mode "$L/nuxk-s1.list")" "-rw-r--r--"
check "custom args written" "$(grep '^NFQWS_ARGS_CUSTOM=' "$C")" "NFQWS_ARGS_CUSTOM=\"$good\""
check "untouched original kept" "$(grep -c '^NFQWS_ARGS_CUSTOM=""' "$C.nuxk-orig")" "1"
check "other lines kept" "$(grep -c '^NFQUEUE_NUM=300' "$C")" "1"
check "nfqws2 restarted" "$(tail -n 2 "$ROOT/stock.log" | tr '\n' ',')" "stock stop,stock start,"
check "same args: lists only" "$(printf '%s\n' "$spec" | sh "$SHIM" apply-strategies)" "lists updated"
check "lists-only change reloads" "$(tail -n 1 "$ROOT/stock.log")" "stock reload"

# nfqws2 didn't re-read the lists: the old ones come back, and it says so
touch "$ROOT/reload-fails"
if printf 'list nuxk-s1.list\nother.com\n.\ncustom %s\n' "$good" | sh "$SHIM" apply-strategies 2>"$ROOT/err"; then
    check "failed reload fails" "exit 0" "exit 1"
fi
check "failed reload reported" "$(grep -c 'не перечитал' "$ROOT/err")" "1"
check "lists back after a failed reload" "$(tr '\n' , <"$L/nuxk-s1.list")" "rutracker.org,browserleaks.com,"
rm -f "$ROOT/reload-fails"

# the conf can't be written (as on a full flash): nothing changes, and no "applied"
mkdir "$C.nuxk-tmp"
if printf 'list nuxk-s1.list\nnew.com\n.\ncustom %s\n' "$good --out-range=-d10" | sh "$SHIM" apply-strategies 2>"$ROOT/err"; then
    check "unwritable conf fails" "exit 0" "exit 1"
fi
check "unwritable conf reported" "$(grep -c 'не записался' "$ROOT/err")" "1"
check "conf unchanged" "$(grep '^NFQWS_ARGS_CUSTOM=' "$C")" "NFQWS_ARGS_CUSTOM=\"$good\""
check "lists unchanged" "$(tr '\n' , <"$L/nuxk-s1.list")" "rutracker.org,browserleaks.com,"
rm -rf "$C.nuxk-tmp"

if printf 'list nuxk-s1.list\na.com\n.\ncustom --lua-desync=broken\n' | sh "$SHIM" apply-strategies 2>"$ROOT/err"; then
    check "broken strategy fails" "exit 0" "exit 1"
fi
check "broken strategy reported" "$(grep -c 'не запустился' "$ROOT/err")" "1"
check "old conf restored" "$(grep '^NFQWS_ARGS_CUSTOM=' "$C")" "NFQWS_ARGS_CUSTOM=\"$good\""
check "old hostlist restored too" "$(tr '\n' , <"$L/nuxk-s1.list")" "rutracker.org,browserleaks.com,"
check "no staging left" "$(ls -A "$L" | grep -c '^\.nuxk' || true)" "0"
check "running again" "$(kv service.running)" "1"

printf 'custom\n' | sh "$SHIM" apply-strategies >/dev/null
check "cleared" "$(grep '^NFQWS_ARGS_CUSTOM=' "$C")" 'NFQWS_ARGS_CUSTOM=""'
check "strategy lists removed" "$(ls "$L" | grep -c '^nuxk-s' || true)" "0"

check "bad list name refused" "$(printf 'list ../../x\n.\n' | sh "$SHIM" apply-strategies 2>&1 | grep -c 'bad list name')" "1"
sed -i 's/^NFQWS_ARGS_CUSTOM=.*/NFQWS_ARGS_CUSTOM="--filter-tcp=5222 --lua-desync=mine"/' "$C"
if printf '%s\n' "$spec" | sh "$SHIM" apply-strategies 2>"$ROOT/err"; then
    check "own custom args refused" "exit 0" "exit 1"
fi
check "own custom args kept" "$(grep '^NFQWS_ARGS_CUSTOM=' "$C")" 'NFQWS_ARGS_CUSTOM="--filter-tcp=5222 --lua-desync=mine"'
check "refusal says why" "$(grep -c 'ваши собственные' "$ROOT/err")" "1"

# A missing or unsuitable native policy must never become an all-traffic scope.
before=$(cat "$C")
if printf 'selected\n12:43:bb:57:5c:ea\n' | NUXK_NDMC=/nonexistent sh "$SHIM" apply-device-scope 2>"$ROOT/err"; then
    check "scope without Keenetic backend fails" "exit 0" "exit 1"
fi
check "scope unavailable is reported" "$(grep -c 'Keenetic' "$ROOT/err")" "1"
check "unsupported scope leaves stock config untouched" "$(cat "$C")" "$before"
check "all scope with no managed configuration is a no-op" "$(printf 'all\n\n' | sh "$SHIM" apply-device-scope)" "applied"

export SCOPE_TEST_ROOT="$ROOT" NUXK_NDMC="$ROOT/ndmc"
mac_a=12:43:bb:57:5c:ea
mac_b=b8:27:eb:07:b6:b6
cat > "$NUXK_NDMC" <<'EOF'
#!/bin/sh
d="$SCOPE_TEST_ROOT"
case "$2" in
    'show running-config')
        if [ -f "$d/wan-config" ]; then
            cat "$d/wan-config"
        else
            printf 'interface ISP\n    ip global 700\n'
        fi
        printf '!\nip hotspot\n    host b8:27:eb:07:b6:b6 conform\n'
        if [ -f "$d/managed-tunnels" ]; then
            printf '!\ninterface OpkgTun0\n    description usque\n    ip global auto\n!\ninterface OpkgTun1\n    ip global auto\n    description nuxk-vless\n!\ninterface Wireguard2\n    description Horizon-WARP-Managed\n    ip global auto\n'
        fi
        if [ -f "$d/foreign-uplink" ]; then
            printf '!\ninterface OpkgTun3\n    description site-uplink\n    ip global auto\n'
        fi
        if [ -f "$d/managed" ]; then
            printf '!\nip policy PolicyNuxk\n    description %s\n' "$(cat "$d/policy-name")"
            if [ -f "$d/wan-permit" ]; then
                printf '    permit global %s\n' "$(cat "$d/wan-permit")"
            elif [ -f "$d/active-wan-permits" ]; then
                sed 's/^/    permit global /' "$d/active-wan-permits"
            fi
            [ ! -f "$d/managed-tunnels" ] || printf '    no permit global OpkgTun0\n    no permit global OpkgTun1\n'
            [ ! -f "$d/scoped-route" ] || printf '    permit global OpkgTun0\n    dns-proxy route object-group nuxk-warp OpkgTun0 auto\n'
        fi
        ;;
    'show ip route')
        if [ -f "$d/wan-routes" ]; then
            cat "$d/wan-routes"
        else
            printf '0.0.0.0/0 192.0.2.1 ISP U 1000\n'
        fi
        ;;
    'show ipv6 route')
        if [ -f "$d/wan-routes6" ]; then cat "$d/wan-routes6"; fi
        ;;
    'show ip policy')
        [ ! -f "$d/managed" ] || printf 'policy, description = %s:\n     mark: d\n' "$(cat "$d/policy-name")"
        [ ! -f "$d/foreign" ] || printf 'policy, description = User policy:\n     mark: e\n'
        ;;
    'show ip hotspot')
        for mac in 12:43:bb:57:5c:ea b8:27:eb:07:b6:b6; do
            p=$(cat "$d/binding-$mac" 2>/dev/null) || p=
            access=permit
            [ ! -f "$d/deny-$mac" ] || access=deny
            printf 'mac: %s\nregistered: yes\naccess: %s\npolicy: %s\n' "$mac" "$access" "$p"
        done
        ;;
    'ip policy PolicyNuxk') touch "$d/managed" ;;
    'ip policy PolicyNuxk description '*)
        [ -f "$d/managed" ] || exit 1
        printf '%s\n' "${2##* }" > "$d/policy-name"
        ;;
    'ip policy PolicyNuxk permit global '*)
        [ -f "$d/managed" ] || exit 1
        if [ -f "$d/reject-backup-permit" ] && [ "${2##* }" = WifiMaster1/WifiStation0 ]; then exit 1; fi
        printf '%s\n' "${2##* }" >> "$d/active-wan-permits"
        ;;
    'no ip policy PolicyNuxk') rm -f "$d/managed" "$d/active-wan-permits" ;;
    'system configuration save') : ;;
    'ip hotspot host '*)
        set -- $2
        case "$5" in
            policy) printf '%s\n' "$6" > "$d/binding-$4" ;;
            no) [ "$6" = policy ] && rm -f "$d/binding-$4" ;;
            permit|conform)
                printf '%s %s\n' "$4" "$5" >> "$d/restored"
                rm -f "$d/binding-$4"
                ;;
            *) exit 1 ;;
        esac
        ;;
    *) exit 1 ;;
esac
EOF
chmod +x "$NUXK_NDMC"
mkdir "$ROOT/scope-bin"
cat > "$ROOT/scope-bin/iptables" <<'EOF'
#!/bin/sh
case "$5" in
    '')
        [ ! -f "$SCOPE_TEST_ROOT/firewall" ] || printf '%s\n' \
            '-A POSTROUTING -j nfqws_post' '-A nfqws_post -j NFQUEUE --queue-num 300 --queue-bypass' \
            '-A INPUT -j nfqws_pre' '-A FORWARD -j nfqws_pre' '-A nfqws_pre -j NFQUEUE --queue-num 300 --queue-bypass'
        ;;
    nfqws_post)
        if [ -f "$SCOPE_TEST_ROOT/rebuilding" ]; then
            rm "$SCOPE_TEST_ROOT/rebuilding"
            exit 1
        fi
        if [ -f "$SCOPE_TEST_ROOT/early-queue" ] && grep -q '^POLICY_EXCLUDE=1' "$SCOPE_TEST_ROOT/opt/etc/nfqws2/nfqws2.conf"; then
            echo '-A nfqws_post -j NFQUEUE --queue-num 300'
        fi
        if [ ! -f "$SCOPE_TEST_ROOT/wrong-outgoing" ] && grep -q '^POLICY_EXCLUDE=1' "$SCOPE_TEST_ROOT/opt/etc/nfqws2/nfqws2.conf"; then
            echo '-A nfqws_post -m mark --mark 0xd/0xfffffff -j RETURN'
        else
            echo '-A nfqws_post -m mark ! --mark 0xd/0xfffffff -j RETURN'
        fi
        echo '-A nfqws_post -j NFQUEUE --queue-num 300'
        ;;
    nfqws_pre)
        if grep -q '^POLICY_EXCLUDE=1' "$SCOPE_TEST_ROOT/opt/etc/nfqws2/nfqws2.conf"; then
            echo '-A nfqws_pre -m mark --mark 0xd/0xfffffff -j RETURN'
        else
            echo '-A nfqws_pre -m connmark --mark 0x20000000/0x20000000 -j RETURN'
        fi
        echo '-A nfqws_pre -j NFQUEUE --queue-num 300'
        ;;
esac
EOF
chmod +x "$ROOT/scope-bin/iptables"
BEFORE_SCOPE_PATH="$PATH"
export PATH="$ROOT/scope-bin:$PATH"
scope() { printf '%s\n%s\n' "$1" "${2:-}" | sh "$SHIM" apply-device-scope; }
check_horizon() { printf 'selected\n%s\n' "$mac_a" | sh "$SHIM" check-horizon-scope; }
reject_horizon() {
    if check_horizon >"$ROOT/out" 2>"$ROOT/err"; then
        check "$1" "exit 0" "exit 1"
    else
        check "$1" "$(grep -c "$2" "$ROOT/err")" "1"
    fi
}
printf 'interface PPPoE0\n    ip global 700\n' >"$ROOT/wan-config"
printf '0.0.0.0/0 0.0.0.0 PPPoE0 U 1000\n' >"$ROOT/wan-routes"
check "active PPPoE WAN without a next hop supports Horizon" "$(check_horizon)" "checked"
printf '0.0.0.0/0 0.0.0.0 PPPoE0 ! 1000\n' >"$ROOT/wan-routes"
reject_horizon "scope rejects an unusable PPPoE default route" "один обычный WAN"

printf 'interface WifiMaster1/WifiStation0\n    ip global 700\n' >"$ROOT/wan-config"
printf '0.0.0.0/0 192.0.2.1 WifiMaster1/WifiStation0 U 1000\n' >"$ROOT/wan-routes"
check "scope accepts a WAN with a hierarchical interface name" "$(check_horizon)" "checked"
printf '    rename Uplink\n' >>"$ROOT/wan-config"
check "scope matches a full route interface name to its configured alias" "$(check_horizon)" "checked"
printf '0.0.0.0/0 192.0.2.1 Uplink U 1000\n' >"$ROOT/wan-routes"
check "scope accepts a route using the renamed WAN" "$(check_horizon)" "checked"

rm "$ROOT/wan-config"
printf '0.0.0.0/0 192.168.1.1 ISP U 1000\n' >"$ROOT/wan-routes"
check "active gateway WAN supports Horizon" "$(check_horizon)" "checked"
printf '::/0 fe80::1 ISP U 1000\n' >"$ROOT/wan-routes6"
reject_horizon "scope still rejects a global IPv6 default" "глобальным IPv6"
rm "$ROOT/wan-routes6"
printf 'interface ISP\n    ip global 700\n!\ninterface Backup\n    ip global 600\n' >"$ROOT/wan-config"
reject_horizon "scope still rejects a second global WAN with no default route" "один глобальный WAN"
rm "$ROOT/wan-config"
printf '0.0.0.0/0 192.0.2.1 ISP U 1100\n' >>"$ROOT/wan-routes"
reject_horizon "scope rejects multiple default routes" "один обычный WAN"
printf '0.0.0.0/0 192.0.2.1 Home U 1000\n' >"$ROOT/wan-routes"
reject_horizon "scope rejects a default through an interface outside the global WAN" "один глобальный WAN"
printf '0.0.0.0/0 192.0.2.1 ISP U! 1000\n' >"$ROOT/wan-routes"
reject_horizon "scope rejects a rejecting default with a nonzero gateway" "один обычный WAN"
printf '0.0.0.0/0 192.0.2.999 ISP U 1000\n' >"$ROOT/wan-routes"
reject_horizon "scope rejects a malformed default gateway" "один обычный WAN"
rm "$ROOT/wan-routes"
touch "$ROOT/foreign"
if scope selected "$mac_a" >"$ROOT/out" 2>"$ROOT/err"; then
    check "scope rejects foreign PBR" "exit 0" "exit 1"
fi
check "foreign PBR stays intact" "$(grep -c 'сторонних политик' "$ROOT/err")" "1"
rm "$ROOT/foreign"
touch "$ROOT/managed-tunnels" "$ROOT/foreign-uplink"
if scope selected "$mac_a" >"$ROOT/out" 2>"$ROOT/err"; then
    check "scope rejects a foreign global tunnel" "exit 0" "exit 1"
fi
check "foreign global tunnel is reported" "$(grep -c 'один глобальный WAN' "$ROOT/err")" "1"
rm "$ROOT/foreign-uplink"
rm -f "$ROOT/opt/var/run/nfqws2.pid"
touch "$ROOT/delay-release"
check "apply selected device" "$(scope selected "$mac_a")" "applied"
check "policy change stops the orphan and waits before starting" "$(tail -n 2 "$ROOT/stock.log" | tr '\n' ',')" "stock stop,stock start,"
rm "$ROOT/delay-release"
check "selected native binding" "$(cat "$ROOT/binding-$mac_a")" "PolicyNuxk"
check "selected control client has no native binding" "$(test ! -f "$ROOT/binding-$mac_b" && echo yes)" "yes"
printf '300 766 0 2 65531 0 0 0 1\n' >"$PROC/net/netfilter/nfnetlink_queue"
if scope selected "$mac_b" >"$ROOT/out" 2>"$ROOT/err"; then
    check "scope refuses a foreign queue" "exit 0" "exit 1"
fi
check "scope detects the foreign queue before moving devices" "$(grep -c 'Netlink Port ID 766' "$ROOT/err")" "1"
check "scope preserves current membership on queue conflict" "$(cat "$ROOT/binding-$mac_a")" "PolicyNuxk"
printf '300 765 0 2 65531 0 0 0 1\n' >"$PROC/net/netfilter/nfnetlink_queue"
touch "$ROOT/deny-$mac_a"
if scope all >"$ROOT/out" 2>"$ROOT/err"; then
    check "scope must not reset an externally denied client" "exit 0" "exit 1"
fi
check "scope reports the authorization conflict" "$(grep -c 'Разрешение устройства' "$ROOT/err")" "1"
check "authorization conflict leaves binding intact" "$(cat "$ROOT/binding-$mac_a")" "PolicyNuxk"
rm "$ROOT/deny-$mac_a"
touch "$ROOT/refuse-excluded"
if scope excluded "$mac_b" >"$ROOT/out" 2>"$ROOT/err"; then
    check "failed scope start fails" "exit 0" "exit 1"
fi
check "failed scope returns prior selected binding" "$(cat "$ROOT/binding-$mac_a")" "PolicyNuxk"
check "failed scope restores other client's original conform" "$(tail -n 1 "$ROOT/restored")" "$mac_b conform"
check "failed scope has rolled back to native inclusion" "$(grep '^POLICY_EXCLUDE=' "$C")" "POLICY_EXCLUDE=0"
rm "$ROOT/refuse-excluded"
for flaw in wrong-outgoing early-queue; do
    touch "$ROOT/$flaw"
    if scope excluded "$mac_b" >"$ROOT/out" 2>"$ROOT/err"; then
        check "reject excluded scope with $flaw" "exit 0" "exit 1"
    fi
    check "preserve selected mode after $flaw" "$(grep '^POLICY_EXCLUDE=' "$C")" "POLICY_EXCLUDE=0"
    rm "$ROOT/$flaw"
done
touch "$ROOT/rebuilding"
check "apply excluded device" "$(scope excluded "$mac_b")" "applied"
check "excluded native binding" "$(cat "$ROOT/binding-$mac_b")" "PolicyNuxk"
check "excluded stock mode" "$(grep '^POLICY_EXCLUDE=' "$C")" "POLICY_EXCLUDE=1"
check "selected empty is valid" "$(scope selected)" "applied"
check "selected empty has no eligible binding" "$(test ! -f "$ROOT/binding-$mac_b" && echo yes)" "yes"
check "restore all scope" "$(scope all)" "applied"
check "restore all retains stock settings" "$(cat "$C")" "$before"
check "remove unused managed policy" "$(test ! -f "$ROOT/managed" && echo yes)" "yes"
check "empty Horizon group retains the native policy" "$(printf 'excluded\n\n' | sh "$SHIM" apply-horizon-scope)" "applied"
check "Horizon is the visible native policy name" "$(cat "$ROOT/policy-name")" "Horizon"
check "native policy exists with no assignments" "$(sh "$SHIM" read-horizon-scope)" "configured"
printf '%s\n' PolicyNuxk > "$ROOT/binding-$mac_b"
check "native policy reports an external assignment" "$(sh "$SHIM" read-horizon-scope | tail -n 1)" "$mac_b"
check "adopt a native assignment" "$(printf 'excluded\n%s\n' "$mac_b" | sh "$SHIM" adopt-horizon-scope)" "applied"
rm "$ROOT/binding-$mac_b"
check "adopt a native removal" "$(printf 'excluded\n\n' | sh "$SHIM" adopt-horizon-scope)" "applied"
check "Horizon stays in Keenetic after the final removal" "$(sh "$SHIM" read-horizon-scope)" "configured"
check "previous bypass policy is not reported as a positive selection" "$(sh "$SHIM" read-horizon-selection)" "unconfigured"
check "migrate to positive selection" "$(printf 'selected\n%s\n' "$mac_a" | sh "$SHIM" apply-horizon-scope)" "applied"
check "Horizon uses the selected stock mode" "$(grep '^POLICY_EXCLUDE=' "$C")" "POLICY_EXCLUDE=0"
check "native membership is the set of processed clients" "$(sh "$SHIM" read-horizon-selection | tail -n 1)" "$mac_a"
touch "$ROOT/scoped-route"
check "an empty included group keeps the Horizon policy" "$(printf 'selected\n\n' | sh "$SHIM" apply-horizon-scope)" "applied"
check "empty native selection is active" "$(sh "$SHIM" read-horizon-selection)" "configured"
printf 'interface GigabitEthernet0/Vlan2\n    rename ISP\n    ip global 700\n' >"$ROOT/wan-config"
printf '0.0.0.0/0 192.0.2.1 GigabitEthernet0/Vlan2 U 1000\n' >"$ROOT/wan-routes"
check "apply preserves a policy referring to the WAN by alias" "$(printf 'selected\n\n' | sh "$SHIM" apply-horizon-scope)" "applied"
printf 'GigabitEthernet0/Vlan2\n' >"$ROOT/wan-permit"
check "scope recognizes the full name in the existing policy" "$(check_horizon)" "checked"
printf 'OtherUplink\n' >"$ROOT/wan-permit"
reject_horizon "scope rejects a policy pointing at a different uplink" "изменена вне Horizon"
rm "$ROOT/wan-config" "$ROOT/wan-routes" "$ROOT/wan-permit"
rm "$ROOT/scoped-route"
check "clear previous scope before failover fixture" "$(scope all)" "applied"
cat > "$ROOT/wan-config" <<'EOF'
interface GigabitEthernet1
    rename ISP
    ip global 1000
!
interface WifiMaster1/WifiStation0
    ip global 500
!
interface Wireguard2
    description Manual-WARP
    ip global 65000
EOF
export NUXK_NATIVE_WARP_IFACE=Wireguard2
printf '0.0.0.0/0 192.0.2.1 ISP U 1000\n' >"$ROOT/wan-routes"
check "Horizon saves with a wired WAN, Wi-Fi backup and dedicated WireGuard" \
    "$(printf 'selected\n\n' | sh "$SHIM" apply-horizon-scope)" "applied"
check "Horizon permits both WANs and leaves the WireGuard permit to route management" \
    "$(sort "$ROOT/active-wan-permits" 2>/dev/null | tr '\n' ' ')" "ISP WifiMaster1/WifiStation0 "
printf '0.0.0.0/0 192.0.2.2 WifiMaster1/WifiStation0 U 1000\n' >"$ROOT/wan-routes"
check "Horizon accepts the existing policy after failover" "$(check_horizon)" "checked"
printf '0.0.0.0/0 192.0.2.1 ISP U 1000\n' >"$ROOT/wan-routes"
check "Horizon accepts the existing policy after failback" "$(check_horizon)" "checked"
unset NUXK_NATIVE_WARP_IFACE
reject_horizon "Horizon still refuses a WireGuard not dedicated to WARP" "один глобальный WAN"
check "clear failover scope" "$(scope all)" "applied"
export NUXK_NATIVE_WARP_IFACE=Wireguard2
touch "$ROOT/reject-backup-permit"
if printf 'selected\n%s\n' "$mac_a" | sh "$SHIM" apply-horizon-scope >"$ROOT/out" 2>"$ROOT/err"; then
    check "scope must fail when the backup permit is refused" "exit 0" "exit 1"
fi
check "backup permit failure rolls back the new policy and leaves devices alone" \
    "$(test ! -f "$ROOT/managed" && test ! -f "$ROOT/active-wan-permits" && test ! -f "$ROOT/binding-$mac_a" && echo yes)" "yes"
rm "$ROOT/reject-backup-permit"
unset NUXK_NATIVE_WARP_IFACE
rm "$ROOT/wan-config" "$ROOT/wan-routes"
unset NUXK_NDMC SCOPE_TEST_ROOT
export PATH="$BEFORE_SCOPE_PATH"

# --- probe: one line per site, where each broke (fake curl by site) ---
mkdir -p "$ROOT/bin"
cat >"$ROOT/bin/curl" <<'EOF'
#!/bin/sh
for a; do url=$a; done
case "$url" in
https://ok.test/) printf '200 0.010 0.020 0.050'; exit 0 ;;
https://sni.test/) printf '000 0.010 0.000 8.001'; exit 28 ;;
https://ip.test/) printf '000 0.000 0.000 8.001'; exit 28 ;;
https://slow.test/) printf '000 0.010 0.020 8.001'; exit 28 ;;
https://rst.test/) printf '000 0.010 0.000 0.030'; exit 56 ;;
https://nodns.test/) printf '000 0.000 0.000 0.001'; exit 6 ;;
https://cert.test/) printf '000 0.010 0.000 0.040'; exit 60 ;;
esac
printf '000 0.000 0.000 0.002'
exit 7
EOF
chmod +x "$ROOT/bin/curl"
probe_out=$(printf 'ok.test\r\nsni.test\nip.test\nslow.test\nrst.test\nnodns.test\ncert.test\nbad;name\n' |
    PATH="$ROOT/bin:$PATH" sh "$SHIM" probe | grep '^check ' | sort | tr '\n' '|')
check "probe per site" "$probe_out" "check cert.test 0 40 cert|check ip.test 0 8001 connect_timeout|check nodns.test 0 1 dns|check ok.test 1 50|check rst.test 0 30 reset|check slow.test 0 8001 slow|check sni.test 0 8001 tls_timeout|"
check "probe canary without sites" "$(PATH="$ROOT/bin:$PATH" sh "$SHIM" probe </dev/null | grep '^check ')" "check browserleaks.com 0 2 connect"
check "probe stamps ts" "$(PATH="$ROOT/bin:$PATH" sh "$SHIM" probe </dev/null | grep -c '^ts [0-9]')" "1"

touch "$ROOT/delay-release"
sh "$SHIM" restart >/dev/null &
first=$!
sh "$SHIM" restart >/dev/null &
second=$!
wait "$first"
wait "$second"
check "parallel restarts stop and start in pairs" "$(tail -n 4 "$ROOT/stock.log" | tr '\n' ',')" "stock stop,stock start,stock stop,stock start,"
rm -f "$ROOT/delay-release"
sh "$SHIM" stop
check "stop releases queue" "$(kv service.running)" "0"
check "stop removes firewall hooks" "$(kv firewall.installed)" "0"
touch "$ROOT/firewall" "$ROOT/missing-incoming"
sh "$SHIM" stop
check "stop cleans partial stock rules without a daemon" "$(tail -n 1 "$ROOT/stock.log")" "stock firewall_stop"
rm -f "$ROOT/missing-incoming"
touch "$ROOT/block-firewall"
if sh "$SHIM" start 2>"$ROOT/err"; then check "incomplete firewall refuses start" 0 1; fi
check "incomplete startup rolls back the process and queue" "$(kv service.running)" "0"
check "firewall failure is reported" "$(grep -c 'правила очереди 300 не подтверждены' "$ROOT/err")" "1"
rm -f "$ROOT/block-firewall"
starts=$(grep -c '^stock start$' "$ROOT/stock.log")
touch "$ROOT/pause-stock"
sh "$SHIM" start >"$ROOT/paused.log" 2>&1 &
paused=$!
for i in 1 2 3 4 5; do
    [ ! -e "$ROOT/stock-entered" ] || break
    sleep 1
done
[ -e "$ROOT/stock-entered" ]
kill -KILL "$paused"
wait "$paused" 2>/dev/null || true
sh "$SHIM" start >"$ROOT/followup.log" 2>&1 &
followup=$!
sleep 1
check "cancelled start holds the lock until the stock command exits" "$(grep -c '^stock start$' "$ROOT/stock.log")" "$((starts + 1))"
touch "$ROOT/release-stock"
if wait "$followup"; then check "concurrent start adopts the completed daemon" "$(kv service.running)" "1"; else check "concurrent start adopts the completed daemon" 0 1; fi
rm -f "$ROOT/pause-stock" "$ROOT/release-stock"
sh "$SHIM" stop
touch "$ROOT/foreign-rules"
calls=$(wc -l <"$ROOT/stock.log")
if sh "$SHIM" stop 2>"$ROOT/err"; then check "stop refuses to clear another queue's stock chains" 0 1; fi
if sh "$SHIM" start 2>"$ROOT/err"; then check "start refuses to replace another queue's stock chains" 0 1; fi
check "stock chain conflict leaves the package alone" "$(wc -l <"$ROOT/stock.log")" "$calls"
rm -f "$ROOT/foreign-rules"
sed -i 's/^NFQUEUE_NUM=300$/NFQUEUE_NUM=300 # stock queue/' "$C"
printf 'IPV6_ENABLED=""\n' >>"$C"
printf '1\n' >"$ROOT/opt/var/run/nfqws2.pid"
check "start accepts an annotated queue and ignores a recycled PID" "$(sh "$SHIM" start && kv service.pid)" "$SLEEPER"
printf 'IPV6_ENABLED=\n' >"$C.run"
check "stock-style blank runtime IPv6 remains disabled" "$(kv firewall.installed)" "1"

rm "$ROOT/opt/etc/init.d/S51nfqws2"
if sh "$SHIM" start 2>/dev/null; then check "missing stock fails" "exit 0" "exit 1"; else check "missing stock fails" "exit 1" "exit 1"; fi

[ "$fail" = 0 ] && echo "all shim tests passed"
exit "$fail"
