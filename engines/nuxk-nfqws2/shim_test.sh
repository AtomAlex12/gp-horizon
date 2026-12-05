#!/bin/sh
# Tests S51nfqws2-nuxk against a fake stock nfqws2-keenetic under a temp root.
#   sh engines/nuxk-nfqws2/shim_test.sh
set -eu

HERE=$(cd "$(dirname "$0")" && pwd)
SHIM="$HERE/S51nfqws2-nuxk"
ROOT=$(mktemp -d)
trap 'kill "$SLEEPER" 2>/dev/null || true; rm -rf "$ROOT"' EXIT
export NUXK_ROOT="$ROOT"

mkdir -p "$ROOT/opt/etc/init.d" "$ROOT/opt/etc/nfqws2/lists" "$ROOT/opt/var/run"
cat >"$ROOT/opt/etc/init.d/S51nfqws2" <<EOF
#!/bin/sh
echo "stock \$1" >>"$ROOT/stock.log"
EOF
chmod +x "$ROOT/opt/etc/init.d/S51nfqws2"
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
echo "$SLEEPER" >"$ROOT/opt/var/run/nfqws2.pid"
check "running with live pid" "$(kv service.running)" "1"
check "pid reported" "$(kv service.pid)" "$SLEEPER"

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
export NUXK_SETTLE=0
echo 'NFQWS_ARGS_CUSTOM=""' >>"$C"
# stock restart "fails" (no pidfile after it) when the conf holds a broken strategy
cat >"$ROOT/opt/etc/init.d/S51nfqws2" <<EOF
#!/bin/sh
echo "stock \$1" >>"$ROOT/stock.log"
if [ "\$1" = reload ] && [ -e "$ROOT/reload-fails" ]; then exit 1; fi
if [ "\$1" = restart ]; then
  if grep -q 'lua-desync=broken' "$C"; then rm -f "$ROOT/opt/var/run/nfqws2.pid"; else echo "$SLEEPER" >"$ROOT/opt/var/run/nfqws2.pid"; fi
fi
EOF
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
check "nfqws2 restarted" "$(tail -n 1 "$ROOT/stock.log")" "stock restart"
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
        printf 'interface ISP\n    ip global 700\n!\nip hotspot\n    host b8:27:eb:07:b6:b6 conform\n'
        if [ -f "$d/managed-tunnels" ]; then
            printf '!\ninterface OpkgTun0\n    description usque\n    ip global auto\n!\ninterface OpkgTun1\n    ip global auto\n    description nuxk-vless\n!\ninterface Wireguard2\n    description Horizon-WARP-Managed\n    ip global auto\n'
        fi
        if [ -f "$d/foreign-uplink" ]; then
            printf '!\ninterface OpkgTun3\n    description site-uplink\n    ip global auto\n'
        fi
        if [ -f "$d/managed" ]; then
            printf '!\nip policy PolicyNuxk\n    description %s\n    permit global ISP\n' "$(cat "$d/policy-name")"
            [ ! -f "$d/managed-tunnels" ] || printf '    no permit global OpkgTun0\n    no permit global OpkgTun1\n'
            [ ! -f "$d/scoped-route" ] || printf '    permit global OpkgTun0\n    dns-proxy route object-group nuxk-warp OpkgTun0 auto\n'
        fi
        ;;
    'show ip route') printf '0.0.0.0/0 192.0.2.1 ISP U 1000\n' ;;
    'show ipv6 route') ;;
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
    'ip policy PolicyNuxk permit global ISP')
        [ -f "$d/managed" ] || exit 1
        ;;
    'no ip policy PolicyNuxk') rm -f "$d/managed" ;;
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
cat > "$ROOT/opt/etc/init.d/S51nfqws2" <<EOF
#!/bin/sh
case "\$1" in
    stop) rm -f "$ROOT/opt/var/run/nfqws2.pid" "$C.run" ;;
    start)
        if [ -f "$ROOT/refuse-excluded" ] && grep -q '^POLICY_EXCLUDE=1' "$C"; then exit 1; fi
        echo "$SLEEPER" > "$ROOT/opt/var/run/nfqws2.pid"
        if grep -Eq '^POLICY_NAME="(nuxk-nfqws2-scope|Horizon)"' "$C"; then echo 'POLICY_MARK="0xd/0x0fffffff"' > "$C.run"; fi
        ;;
esac
EOF
scope() { printf '%s\n%s\n' "$1" "${2:-}" | sh "$SHIM" apply-device-scope; }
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
check "apply selected device" "$(scope selected "$mac_a")" "applied"
check "selected native binding" "$(cat "$ROOT/binding-$mac_a")" "PolicyNuxk"
check "selected control client has no native binding" "$(test ! -f "$ROOT/binding-$mac_b" && echo yes)" "yes"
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

sh "$SHIM" restart >/dev/null
check "lifecycle passes through" "$(tail -n 1 "$ROOT/stock.log")" "stock restart"

rm "$ROOT/opt/etc/init.d/S51nfqws2"
if sh "$SHIM" start 2>/dev/null; then check "missing stock fails" "exit 0" "exit 1"; else check "missing stock fails" "exit 1" "exit 1"; fi

[ "$fail" = 0 ] && echo "all shim tests passed"
exit "$fail"
