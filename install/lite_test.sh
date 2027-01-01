#!/bin/sh
# Tests nuxk-lite.sh end to end on a fake router: a temp root (NUXK_ROOT),
# fake opkg / ndmc / ip / lsmod, a release served as file:// and signed with a
# throwaway key, a fake XTLS archive and a fake SmartDNS binary. Needs curl, sha256sum, tar, ssh-keygen
# (OpenSSH 8.1+, to sign) and python3 (to make the zip).
#   sh install/lite_test.sh
set -eu

HERE=$(cd "$(dirname "$0")" && pwd)
TOP=$(cd "$HERE/.." && pwd)
LITE="$HERE/nuxk-lite.sh"
ROOT=$(mktemp -d)
STUCK_PID=""
trap '[ -z "$STUCK_PID" ] || kill "$STUCK_PID" 2>/dev/null || true; rm -rf "$ROOT"' EXIT
PY=""
for p in python3 python; do "$p" -c 1 >/dev/null 2>&1 && PY=$(command -v "$p") && break; done
[ -n "$PY" ] || { echo "need python3"; exit 1; }
command -v ssh-keygen >/dev/null 2>&1 || { echo "need ssh-keygen"; exit 1; }
REAL_CURL=$(command -v curl)
REAL_FIND=$(command -v find)
REAL_DATE=$(command -v date)
REAL_SLEEP=$(command -v sleep)
# file:// URLs for curl; a Windows-native curl (Git Bash) wants D:/… paths
furl() { if command -v cygpath >/dev/null 2>&1; then echo "file:///$(cygpath -m "$1")"; else echo "file://$1"; fi; }

export NUXK_ROOT="$ROOT/router"
BIN="$ROOT/bin"
REL="$ROOT/release"
XTLS="$ROOT/xtls"
mkdir -p "$NUXK_ROOT/opt/tmp" "$NUXK_ROOT/opt/etc/nfqws2/lists" "$BIN" "$REL" "$XTLS/v26.3.27"
printf 'youtube.com\n# mine\nrutracker.org\n' >"$NUXK_ROOT/opt/etc/nfqws2/lists/user.list"

# the release key for these tests: the fake agent checks signatures with it,
# the way nuxk-core -verify does with the real one
ssh-keygen -q -t ed25519 -N "" -C "test release key" -f "$ROOT/key"
printf 'release@nuxk-horizon namespaces="nuxk-release" %s\n' "$(cut -d' ' -f1,2 "$ROOT/key.pub")" >"$ROOT/signers"

# --- a release, as `make release` lays it out and release.yml signs it -------------------
release() { # release VERSION [broken] [scout] — broken: an agent that never answers
    v=$1
    rm -rf "${REL:?}"/*
    cat >"$REL/nuxk-core-x86_64" <<EOF
#!/bin/sh
# ${2:+BROKEN}
case "\$1" in
-version) echo "nuxk-core $v abc123" ;;
-config)
    [ "\$3" = -cleanup-horizon ] || exit 1
    [ ! -f "$ROOT/cleanup-unsupported" ] || { echo 'flag provided but not defined: -cleanup-horizon' >&2; exit 2; }
    [ ! -f "$ROOT/cleanup-fails" ] || { echo 'managed policy conflict' >&2; exit 1; }
    [ ! -f "$NUXK_ROOT/opt/var/run/nuxk.running" ] || exit 1
    [ -f "\$2" ] && [ -x "$NUXK_ROOT/opt/etc/nuxk/engines/S51nfqws2-nuxk" ] || exit 1
    rm -f "$ROOT/native-owned"
    echo cleaned >>"$ROOT/cleanup.log"
    ;;
-verify)
    ssh-keygen -Y verify -f "$ROOT/signers" -I release@nuxk-horizon -n nuxk-release -s "\$2.sig" <"\$2" >/dev/null 2>&1 ||
        { echo "подпись не сходится" >&2; exit 1; }
    echo "release@nuxk-horizon SHA256:test-key" ;;
esac
true
EOF
    # the init: restart marks it running, status says so (like the real one)
    cat >"$REL/S99nuxk-core" <<'EOF'
#!/bin/sh
M="$NUXK_ROOT/opt/var/run/nuxk.running"
case "$1" in
restart | start) mkdir -p "$(dirname "$M")"; rm -f "$NUXK_ROOT/opt/var/run/core-health-ready"; touch "$M"; env | grep '^NUXK_' | grep -v -e '^NUXK_ROOT=' -e '^NUXK_TEST_WAIT=' -e '^NUXK_TEST_STOP_WAIT=' | sort >"$M.env"; echo "Started nuxk-core" ;;
stop) [ ! -f "$NUXK_ROOT/stop-fails" ] || exit 1; rm -f "$M" "$NUXK_ROOT/opt/var/run/nuxk-core.pid" ;;
status) [ -f "$M" ] && echo "nuxk-core is running" || echo "nuxk-core is stopped" ;;
esac
EOF
    cp "$TOP/engines/nuxk-nfqws2/S51nfqws2-nuxk" "$TOP/engines/nuxk-xray/S52xray-nuxk" "$REL/"
    cp "$TOP/engines/nuxk-xray/S50nuxk-vless-masque" "$REL/"
    echo "# release $v" >>"$REL/S52xray-nuxk" # which release's adapter is on the router
    cp "$TOP/engines/nuxk-smartdns/S53smartdns-nuxk" "$REL/"
    echo "# release $v" >>"$REL/S53smartdns-nuxk"
    printf '#!/bin/sh\n# release %s\n' "$v" >"$REL/warp-awg-device"
    case "${3:-}" in
        '') ;;
        unusable) printf '#!/bin/sh\nexit 1\n' >"$REL/warpscout-x86_64" ;;
        *) printf '#!/bin/sh\n[ "$1" = version ] || exit 1\necho %s\n' "$3" >"$REL/warpscout-x86_64" ;;
    esac
    if [ "${4:-}" = mipsel ]; then cp "$REL/warpscout-x86_64" "$REL/warpscout-mipsel"; fi
    cp "$REL/nuxk-core-x86_64" "$REL/nuxk-core-mipsel"
    sed "s/^VERSION=\"@VERSION@\"/VERSION=\"$v\"/" "$LITE" >"$REL/nuxk-lite.sh"
    mkdir -p "$ROOT/web/assets" && echo "<!doctype html><title>nuxk $v</title>" >"$ROOT/web/index.html" && echo 1 >"$ROOT/web/assets/app.js"
    tar -C "$ROOT/web" -czf "$REL/nuxk-web-lite-$v.tar.gz" .
    echo "fake ipk" >"$REL/usque-keenetic-x86_64.ipk"
    printf 'version %s\ncommit abc123\n' "$v" >"$REL/BUILD"
    (cd "$REL" && sha256sum -- * >SHA256SUMS && ssh-keygen -Y sign -f "$ROOT/key" -n nuxk-release SHA256SUMS 2>/dev/null)
}

# --- XTLS: a zip with a script for xray ---------------------------------------------------
printf '#!/bin/sh\n[ "$1" = version ] && echo "Xray 26.3.27 (Xray, Penetrates Everything.) test"\ntrue\n' >"$ROOT/xray"
"$PY" -c "import zipfile,sys; z=zipfile.ZipFile(sys.argv[1],'w'); z.write(sys.argv[2],'xray'); z.writestr('geoip.dat', b'0'*1000); z.close()" \
    "$XTLS/v26.3.27/Xray-linux-64.zip" "$ROOT/xray"
export XRAY_TEST_SUM
XRAY_TEST_SUM=$(sha256sum "$XTLS/v26.3.27/Xray-linux-64.zip" | cut -d' ' -f1)
export XRAY_BASE_URL=$(furl "$XTLS")

# --- pymumu: SmartDNS's static binary --------------------------------------------------------
SDNS="$ROOT/smartdns"
mkdir -p "$SDNS/Release48.4"
printf '#!/bin/sh
[ "$1" = -v ] && echo "smartdns 1.2026.08.05-0921"
true
' >"$SDNS/Release48.4/smartdns-x86_64"
export SMARTDNS_TEST_SUM
SMARTDNS_TEST_SUM=$(sha256sum "$SDNS/Release48.4/smartdns-x86_64" | cut -d' ' -f1)
export SMARTDNS_BASE_URL=$(furl "$SDNS")

# --- the router's tools --------------------------------------------------------------------
STATE="$ROOT/opkg.installed"
echo "curl - 8.9.1-1" >"$STATE"
cat >"$BIN/opkg" <<EOF
#!/bin/sh
echo "opkg \$*" >>"$ROOT/opkg.log"
case "\$1" in
print-architecture) echo "arch all 1"; echo "arch noarch 1"; echo "arch \${TEST_OPKG_ARCH:-x64-3.2} 10" ;;
list-installed) [ -n "\${2:-}" ] && grep "^\$2 " "$STATE" || cat "$STATE" ;;
update) echo "Downloading ..." ;;
install) shift; for p in "\$@"; do case "\$p" in --*) continue ;; esac; echo "Installing \$p"
  case "\$p" in
  *.ipk)
    [ "\$(cat "\$p")" = "fake ipk" ] || exit 1
    echo "usque-keenetic - 0.4.0" >>"$STATE"
    mkdir -p "$NUXK_ROOT/opt/etc/usque" "$NUXK_ROOT/opt/etc/init.d"; echo 'IFACE="opkgtun0"' >"$NUXK_ROOT/opt/etc/usque/usque.conf"
    if [ "\${TEST_USQUE_REPAIR_IFACE:-}" = 1 ]; then mkdir -p "$ROOT/ndm"; echo usque >"$ROOT/ndm/OpkgTun0"; fi
    rm -f "$NUXK_ROOT/opt/etc/usque/not-running"
    [ "\${TEST_USQUE_INITIAL_DOWN:-}" != 1 ] || touch "$NUXK_ROOT/opt/etc/usque/not-running"
    cat >"$NUXK_ROOT/opt/etc/init.d/S51usque" <<'USQUEINIT'
#!/bin/sh
case "\$1" in
info)
    if [ -f "$NUXK_ROOT/opt/etc/usque/not-running" ]; then echo 'service.running 0'
    else echo 'service.running 1'; fi
    echo 'tunnel.state connected'
    ;;
start)
    echo start >>"$ROOT/usque-starts"
    [ -f "$NUXK_ROOT/opt/var/run/core-health-ready" ] || { echo before-health >>"$ROOT/usque-starts"; exit 1; }
    [ "\${TEST_USQUE_RETRY_FAIL:-}" != 1 ] || exit 1
    rm -f "$NUXK_ROOT/opt/etc/usque/not-running"
    ;;
esac
USQUEINIT
    chmod +x "$NUXK_ROOT/opt/etc/init.d/S51usque"; continue ;;
  nfqws2-keenetic)
    wget -q -O "$ROOT/package-download" https://test.invalid/nfqws2 || exit 1
    mkdir -p "$NUXK_ROOT/opt/etc/init.d"; printf '#!/bin/sh\necho stock \$1\n' >"$NUXK_ROOT/opt/etc/init.d/S51nfqws2"; chmod +x "$NUXK_ROOT/opt/etc/init.d/S51nfqws2" ;;
  esac
  echo "\$p - 1.0-test" >>"$STATE"; done ;;
esac
EOF
# like the firmware's: dies under Entware's LD_LIBRARY_PATH (a mipsel Keenetic)
cat >"$BIN/ndmc" <<EOF
#!/bin/sh
[ -n "\${LD_LIBRARY_PATH:-}" ] && { echo "[C] ndm: Cli::Main: failed to initialize." >&2; exit 1; }
echo "\$2" >>"$ROOT/ndmc.log"
D="$ROOT/ndm"
case "\$2" in
"show version")
    [ "\${TEST_KOS-}" != unavailable ] || exit 1
    echo "   release: \${TEST_KOS-5.02.C.0.0-2}"
    echo '     model: Keenetic Test' ;;
"show interface "*) f="\$D/\${2#show interface }"; [ -f "\$f" ] || exit 1; echo "  description: \$(cat "\$f")" ;;
"interface "*" description "*) r=\${2#interface }; mkdir -p "\$D"; echo "\${r#* description }" >"\$D/\${r%% *}" ;;
"no interface "*) rm -f "\$D/\${2#no interface }" ;;
"interface "*) [ -f "$ROOT/ndm.refuse" ] && { echo "Command::Base error[7405600]: Cannot create NDM interface"; exit 1; }
  i=\${2#interface }; mkdir -p "\$D"; [ -f "\$D/\$i" ] || echo - >"\$D/\$i" ;;
"system configuration save") echo saved >>"$ROOT/ndm.saved" ;;
esac
EOF
printf '#!/bin/sh\necho "5: br0    inet 192.168.9.1/24 brd 192.168.9.255 scope global br0"\n' >"$BIN/ip"
cat >"$BIN/pidof" <<EOF
#!/bin/sh
[ "\$1" = nuxk-core ] || exit 1
p=\$(cat "$NUXK_ROOT/opt/var/run/core-observed.pid" 2>/dev/null) || exit 1
kill -0 "\$p" 2>/dev/null || exit 1
printf '%s\n' "\$p"
EOF
cat >"$BIN/lsmod" <<'EOF'
#!/bin/sh
for m in nfnetlink_queue xt_NFQUEUE xt_connbytes xt_multiport; do
    [ "$m" != xt_multiport ] || [ "${TEST_BUILTIN_MULTIPORT:-}" != 1 ] || continue
    echo "$m 1 0"
done
EOF
cat >"$BIN/find" <<EOF
#!/bin/sh
case "\$*" in *xt_multiport.ko*) [ "\${TEST_BUILTIN_MULTIPORT:-}" != 1 ] || exit 0 ;; esac
exec "$REAL_FIND" "\$@"
EOF
# A real package postinst inherits the installer's PATH. Hopper's BusyBox
# wget shadows the HTTPS-capable Entware binary in /opt/bin.
mkdir -p "$NUXK_ROOT/opt/bin" "$NUXK_ROOT/proc/net"
printf '#!/bin/sh\necho "wget: not an http or ftp url" >&2\nexit 1\n' >"$BIN/wget"
printf '#!/bin/sh\nprintf "verified package download\\n" >"$3"\n' >"$NUXK_ROOT/opt/bin/wget"
chmod +x "$NUXK_ROOT/opt/bin/wget"
printf 'multiport\n' >"$NUXK_ROOT/proc/net/ip_tables_matches"
# curl: the real one for file://; the agent's healthz (not a broken one's) and
# the router's RCI answer here
cat >"$BIN/curl" <<EOF
#!/bin/sh
case "\$*" in
*socks5://127.0.0.1:39191*) echo "warp=\${TEST_MASQUE:-on}"; exit 0 ;;
*/api/v1/healthz*)
    grep -q BROKEN "$NUXK_ROOT/opt/usr/bin/nuxk-core" 2>/dev/null && exit 7
    if [ -n "\${TEST_HEALTH_DELAY:-}" ]; then
        [ "\$(cat "$ROOT/health-clock")" -ge "\$TEST_HEALTH_DELAY" ] || exit 7
    fi
    touch "$NUXK_ROOT/opt/var/run/core-health-ready"
    echo '{"status":"ok"}'; exit 0 ;;
*:79/rci/*) echo "\$*" >>"$ROOT/rci.log"; echo '{}'; exit 0 ;;
*/warpscout-*) echo requested >>"$ROOT/scout-downloads" ;;
esac
[ "\${TEST_OFFLINE:-}" != 1 ] || { echo attempted >>"$ROOT/offline-downloads"; echo 'Network unreachable' >&2; exit 7; }
exec "$REAL_CURL" "\$@"
EOF
cat >"$BIN/date" <<EOF
#!/bin/sh
if [ -n "\${TEST_HEALTH_DELAY:-}" ] && [ "\$*" = +%s ]; then cat "$ROOT/health-clock"; exit 0; fi
exec "$REAL_DATE" "\$@"
EOF
cat >"$BIN/sleep" <<EOF
#!/bin/sh
if [ -n "\${TEST_HEALTH_DELAY:-}" ] && [ "\$*" = 1 ]; then
    n=\$(cat "$ROOT/health-clock")
    echo \$((n + 1)) >"$ROOT/health-clock"
    exit 0
fi
exec "$REAL_SLEEP" "\$@"
EOF
printf '#!/bin/sh\nexec "%s" -c "import zipfile,sys; sys.stdout.buffer.write(zipfile.ZipFile(sys.argv[2]).read(sys.argv[3]))" "$@"\n' "$PY" >"$BIN/unzip"
# KeeneticOS 5.01's BusyBox od knows neither -A nor -t: nothing may rest on it
cat >"$BIN/od" <<'EOF'
#!/bin/sh
echo "od: invalid option -- 'A'" >&2
exit 1
EOF
chmod +x "$BIN"/*
export PATH="$BIN:$PATH"
export NUXK_BASE_URL=$(furl "$REL")
export NO_COLOR=1
export LD_LIBRARY_PATH="$ROOT/opt-lib" # as in an Entware shell: /opt/lib first
export NUXK_TEST_WAIT=2 # dead-agent fixtures retain a short timeout
export NUXK_TEST_STOP_WAIT=2 # persistent-process fixtures also fail promptly

fail=0
check() { # check DESC ACTUAL EXPECTED
    if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1: got '$2', want '$3'"; fail=1; fi
}
has() { grep -c -- "$2" "$1" 2>/dev/null || true; } # has FILE TEXT → count
f() { echo "$NUXK_ROOT$1"; }
SH="${SH:-sh}" # the shell under test: SH="busybox sh" is the router's
lite() { $SH "$LITE" "$@" >"$ROOT/out" 2>&1; }
SCOUT=$(f /opt/libexec/nuxk/warpscout)
scout_version() { if [ -x "$SCOUT" ]; then "$SCOUT" version; else echo absent; fi; }
: >"$ROOT/scout-downloads"
scout_downloads() { has "$ROOT/scout-downloads" requested; }

forget_usque_fixture() {
    rm -f "$(f /opt/etc/init.d/S51usque)"
    sed '/^usque-keenetic /d' "$STATE" >"$ROOT/opkg-without-usque"
    mv "$ROOT/opkg-without-usque" "$STATE"
}

usque_retry_regressions() {
    # Earlier rollback scenarios deliberately retain a newer installed shell.
    # Move this block to one matching signed release before invoking it.
    release 0.3.10
    mkdir -p "$ROOT/ndm"
    echo usque >"$ROOT/ndm/OpkgTun0"
    : >"$ROOT/usque-starts"
    forget_usque_fixture
    TEST_USQUE_INITIAL_DOWN=1 lite --yes --with-warp || { cat "$ROOT/out"; return 1; }
    check "with-warp retries initial registration once after Core health" "$(cat "$ROOT/usque-starts")" "start"
    check "with-warp retry starts the tunnel" "$("$(f /opt/etc/init.d/S51usque)" info | head -n 1)" "service.running 1"
    check "with-warp removes the premature manual restart advice" "$(has "$ROOT/out" 'после запуска nuxk нажмите')" "0"
    : >"$ROOT/usque-starts"
    forget_usque_fixture
    lite --yes --with-warp || { cat "$ROOT/out"; return 1; }
    check "with-warp leaves a running new USQUE alone" "$(wc -l <"$ROOT/usque-starts" | tr -d ' ')" "0"
    forget_usque_fixture
    TEST_USQUE_INITIAL_DOWN=1 $SH "$(f /opt/bin/nuxk)" warp --yes >"$ROOT/out" 2>&1 || { cat "$ROOT/out"; return 1; }
    check "warp command retries once after Core health" "$(cat "$ROOT/usque-starts")" "start"
    : >"$ROOT/usque-starts"
    forget_usque_fixture
    TEST_USQUE_INITIAL_DOWN=1 TEST_USQUE_RETRY_FAIL=1 $SH "$(f /opt/bin/nuxk)" warp --yes >"$ROOT/out" 2>&1 || { cat "$ROOT/out"; return 1; }
    check "failed post-health retry is not repeated in a loop" "$(cat "$ROOT/usque-starts")" "start"
    check "failed post-health retry is reported in the final summary" "$(has "$ROOT/out" 'WARP не запущен после повторной попытки')" "1"
    : >"$ROOT/usque-starts"
    rm -f "$ROOT/ndm/OpkgTun0"
    TEST_USQUE_INITIAL_DOWN=1 TEST_USQUE_REPAIR_IFACE=1 $SH "$(f /opt/bin/nuxk)" warp --yes >"$ROOT/out" 2>&1 || { cat "$ROOT/out"; return 1; }
    check "repairing an existing broken package does not retry start" "$(wc -l <"$ROOT/usque-starts" | tr -d ' ')" "0"
    cp "$C" "$ROOT/usque-before-intent.conf"
    sed 's#^STATE_DIR=.*#STATE_DIR="/opt/etc/horizon-intent-test"#' "$C" >"$ROOT/usque-intent.conf"
    cp "$ROOT/usque-intent.conf" "$C"
    mkdir -p "$(f /opt/etc/horizon-intent-test/engines)"
    printf '{"warp_transport":"amneziawg","warp_native_iface":"Wireguard0"}\n' >"$(f /opt/etc/horizon-intent-test/plane.json)"
    : >"$ROOT/usque-starts"
    forget_usque_fixture
    TEST_USQUE_INITIAL_DOWN=1 $SH "$(f /opt/bin/nuxk)" warp --yes >"$ROOT/out" 2>&1 || { cat "$ROOT/out"; return 1; }
    check "new package preserves a saved native WARP transport" "$(wc -l <"$ROOT/usque-starts" | tr -d ' ')" "0"
    sed 's/^STATE_DIR=/ STATE_DIR = /' "$C" >"$ROOT/usque-ambiguous-state.conf"
    cp "$ROOT/usque-ambiguous-state.conf" "$C"
    : >"$ROOT/usque-starts"
    forget_usque_fixture
    TEST_USQUE_INITIAL_DOWN=1 $SH "$(f /opt/bin/nuxk)" warp --yes >"$ROOT/out" 2>&1 || { cat "$ROOT/out"; return 1; }
    check "ambiguous StateDir never falls back to an unrelated default" "$(wc -l <"$ROOT/usque-starts" | tr -d ' ')" "0"
    cp "$ROOT/usque-intent.conf" "$C"
    rm "$(f /opt/etc/horizon-intent-test/plane.json)"
    printf '{"run":false}\n' >"$(f /opt/etc/horizon-intent-test/engines/usque.json)"
    : >"$ROOT/usque-starts"
    forget_usque_fixture
    TEST_USQUE_INITIAL_DOWN=1 $SH "$(f /opt/bin/nuxk)" warp --yes >"$ROOT/out" 2>&1 || { cat "$ROOT/out"; return 1; }
    check "new package preserves a saved user stop intent" "$(wc -l <"$ROOT/usque-starts" | tr -d ' ')" "0"
    check "saved user stop intent is unchanged" "$(cat "$(f /opt/etc/horizon-intent-test/engines/usque.json)")" '{"run":false}'
    cp "$ROOT/usque-before-intent.conf" "$C"
    rm -f "$(f /opt/etc/usque/not-running)"
}

lifecycle_regressions() {
    # The real Hopper needed 21 seconds before healthz became available.
    # A fixture clock exercises that delay without waiting in real time.
    release 0.4.0
    printf '0\n' >"$ROOT/health-clock"
    if NUXK_TEST_WAIT= TEST_HEALTH_DELAY=21 $SH "$(f /opt/bin/nuxk)" update --yes >"$ROOT/out" 2>&1; then
        check "slow startup: API readiness after 21 seconds permits the update" "updated" "updated"
    else
        check "slow startup: API readiness after 21 seconds permits the update" "rolled back" "updated"
    fi
    check "slow startup: new agent remains installed" "$("$(f /opt/usr/bin/nuxk-core)" -version)" "nuxk-core 0.4.0 abc123"
    check "slow startup: readiness returns before the timeout" "$(cat "$ROOT/health-clock")" "21"
    : >"$ROOT/offline-downloads"
    # S99 acknowledges SIGTERM and removes its pidfile before Core's HTTP
    # drain completes. Exercise a legitimate exit beyond the old stop gate.
    sleep 12 &
    STUCK_PID=$!
    printf '%s\n' "$STUCK_PID" >"$(f /opt/var/run/nuxk-core.pid)"
    printf '%s\n' "$STUCK_PID" >"$(f /opt/var/run/core-observed.pid)"
    if NUXK_TEST_STOP_WAIT= TEST_OFFLINE=1 $SH "$(f /opt/bin/nuxk)" uninstall --yes >"$ROOT/out" 2>&1; then
        check "offline uninstall succeeds with the installed Core" "removed" "removed"
    else
        check "offline uninstall succeeds with the installed Core" "failed" "removed"
    fi
    check "offline uninstall waits for the draining Core process to exit" "$(! kill -0 "$STUCK_PID" 2>/dev/null && echo exited)" "exited"
    kill "$STUCK_PID" 2>/dev/null || true
    wait "$STUCK_PID" 2>/dev/null || true
    STUCK_PID=""
    rm -f "$(f /opt/var/run/core-observed.pid)"
    check "offline uninstall attempts no release downloads" "$(wc -l <"$ROOT/offline-downloads" | tr -d ' ')" "0"
    check "offline uninstall removes the agent" "$([ ! -e "$(f /opt/usr/bin/nuxk-core)" ] && echo gone)" "gone"
    check "offline uninstall retains its configuration" "$(has "$(f /opt/etc/nuxk.removed/nuxk.conf)" 'API_TOKEN')" "1"
}

release 0.3.0 '' 0.16.0

# 1. a file that isn't the release's: refused before anything is written
cp "$REL/nuxk-core-x86_64" "$ROOT/good"
echo "evil" >>"$REL/nuxk-core-x86_64"
lite --yes && check "tampered: fails" "exit 0" "exit 1"
check "tampered: says why" "$(has "$ROOT/out" 'не совпал с SHA256SUMS')" "1"
check "tampered: nothing installed" "$(ls "$(f /opt/usr/bin)" 2>/dev/null | wc -l | tr -d ' ')" "0"
check "tampered: not even packages" "$(grep -c '^opkg install\|^opkg update' "$ROOT/opkg.log" 2>/dev/null || true)" "0"
cp "$ROOT/good" "$REL/nuxk-core-x86_64"

# 2. a fresh router, defaults: deps, nfqws2, agent, config — no WARP, no VLESS
TEST_BUILTIN_MULTIPORT=1 lite --yes || { cat "$ROOT/out"; exit 1; }
[ -n "${SHOW:-}" ] && cat "$ROOT/out" # SHOW=1: what a person sees
check "installed agent" "$("$(f /opt/usr/bin/nuxk-core)" -version)" "nuxk-core 0.3.0 abc123"
check "deps installed" "$(has "$ROOT/opkg.log" 'install ca-certificates ipset')" "1"
check "nfqws2 feed" "$(has "$(f /opt/etc/opkg/nfqws2-keenetic.conf)" 'nfqws2-keenetic https://nfqws.github.io')" "1"
check "package postinst uses Entware HTTPS wget ahead of BusyBox" "$(has "$ROOT/package-download" 'verified package download')" "1"
check "built-in multiport does not report a missing kernel module" "$(has "$ROOT/out" 'нет xt_multiport')" "0"
check "web unpacked" "$(has "$(f /opt/share/www/nuxk/index.html)" 'nuxk 0.3.0')" "1"
check "adapter" "$(has "$(f /opt/etc/nuxk/engines/S51nfqws2-nuxk)" 'nuxk adapter shim over the STOCK')" "1"
check "nuxk command" "$(has "$(f /opt/bin/nuxk)" 'VERSION="0.3.0"')" "1"
C=$(f /opt/etc/nuxk/nuxk.conf)
check "conf: LAN address" "$(has "$C" 'LISTEN="192.168.9.1:4141"')" "1"
check "conf: nfqws2 wired" "$(has "$C" 'ENGINE_NFQWS2="/opt/etc/nuxk/engines/S51nfqws2-nuxk"')" "1"
check "conf: no WARP" "$(has "$C" 'ENGINE_USQUE=""')" "1"
check "conf: routing applied by default" "$(has "$C" '^PLANE_APPLY="1"')" "1"
check "conf: active routing reported" "$(has "$ROOT/out" 'маршрутизация списков включена (PLANE_APPLY="1")')" "1"
check "conf: no plan-only warning" "$(has "$ROOT/out" 'Маршрутизация списков выключена')" "0"
TOKEN=$(sed -n 's/^API_TOKEN="\(.*\)"/\1/p' "$C")
check "conf: a 128-bit token" "${#TOKEN}" "32"
check "conf: the token is hex" "$(echo "$TOKEN" | grep -c '^[0-9a-f]*$')" "1"
check "no od errors on screen" "$(has "$ROOT/out" 'invalid option')" "0"
check "plane: DPI from user.list" "$(has "$(f /opt/etc/nuxk/plane.json)" '"youtube.com", "rutracker.org"')" "1"
check "plane: comments left out" "$(has "$(f /opt/etc/nuxk/plane.json)" 'mine')" "0"
check "started" "$(has "$ROOT/out" 'nuxk-core отвечает')" "1"
check "the panel's address" "$(has "$ROOT/out" 'Панель   http://192.168.9.1:4141')" "1"
check "no temp left" "$(ls "$(f /opt/tmp)" | wc -l | tr -d ' ')" "0"
check "first install: no agent to check the signature yet" "$(has "$ROOT/out" 'подпись релиза проверит уже установленный агент')" "1"
check "first install: WARPSCOUT from the signed bundle" "$(scout_version)" "0.16.0"
if [ "${LITE_TEST_LIFECYCLE_ONLY:-}" = 1 ]; then lifecycle_regressions; exit "$fail"; fi
if [ "${LITE_TEST_USQUE_ONLY:-}" = 1 ]; then usque_retry_regressions; exit "$fail"; fi

# S99 removes its pidfile after SIGTERM; status alone can report stopped
# while the process still owns the native settings we are about to clean.
sleep 60 &
STUCK_PID=$!
printf '%s\n' "$STUCK_PID" >"$(f /opt/var/run/nuxk-core.pid)"
printf '%s\n' "$STUCK_PID" >"$(f /opt/var/run/core-observed.pid)"
$SH "$(f /opt/bin/nuxk)" uninstall --yes >"$ROOT/out" 2>&1 &&
    check "uninstall refuses a live Core PID after the pidfile is removed" "exit 0" "exit 1"
check "live Core PID is reported as an incomplete stop" "$(has "$ROOT/out" 'Core не остановлен')" "1"
check "live Core PID retains the agent, command and configuration" "$([ -x "$(f /opt/usr/bin/nuxk-core)" ] && [ -x "$(f /opt/bin/nuxk)" ] && [ -f "$C" ] && echo kept)" "kept"
check "live Core PID prevents native cleanup" "$([ ! -f "$ROOT/cleanup.log" ] && echo skipped)" "skipped"
$SH "$(f /opt/bin/nuxk)" uninstall --yes >"$ROOT/out" 2>&1 &&
    check "uninstall refuses an orphan Core after the pidfile is gone" "exit 0" "exit 1"
check "orphan Core is still reported as running" "$(has "$ROOT/out" 'Core не остановлен')" "1"
check "orphan Core retains the agent and configuration" "$([ -x "$(f /opt/usr/bin/nuxk-core)" ] && [ -f "$C" ] && echo kept)" "kept"
# Exercise the exact uninstall function without an available pidof utility.
# No privileged commands are available through this isolated have() boundary.
(
    eval "$(sed '/^# --- main /,$d' "$LITE")"
    have() { case "$1" in pidof | ip6tables) return 1 ;; esac; command -v "$1" >/dev/null 2>&1; }
    YES=1
    CORE_STOP_WAIT=2
    TMP=$(mktemp -d "$NUXK_ROOT/opt/tmp/nuxk-no-pidof.XXXXXX")
    mode_uninstall
) >"$ROOT/out" 2>&1 && check "missing PID and pidof must not permit native cleanup" "exit 0" "exit 1"
check "missing process evidence is explicitly reported" "$(has "$ROOT/out" 'нет PID и pidof')" "1"
check "missing process evidence retains the agent and configuration" "$([ -x "$(f /opt/usr/bin/nuxk-core)" ] && [ -f "$C" ] && echo kept)" "kept"
kill "$STUCK_PID" 2>/dev/null || true
wait "$STUCK_PID" 2>/dev/null || true
STUCK_PID=""
rm -f "$(f /opt/var/run/core-observed.pid)"
[ ! -x "$(f /opt/etc/init.d/S99nuxk-core)" ] || "$(f /opt/etc/init.d/S99nuxk-core)" start >/dev/null
if [ "${LITE_TEST_STOP_ONLY:-}" = 1 ]; then exit "$fail"; fi

# 3. again: nothing to do — but a router set up before this installer gets
# the nuxk command; the agent now there checks the release's signature
rm -f "$(f /opt/bin/nuxk)"
lite --yes
check "rerun: nothing to install" "$(has "$ROOT/out" 'всё уже стоит')" "1"
check "rerun: the command comes back" "$(has "$(f /opt/bin/nuxk)" 'VERSION="0.3.0"')" "1"
check "rerun: signature checked by the agent" "$(has "$ROOT/out" 'подпись релиза ✓ SHA256:test-key')" "1"
check "rerun: automatic application kept" "$(has "$C" '^PLANE_APPLY="1"')" "1"

# 4. WARP and VLESS by name; usque sits on OpkgTun0, someone's own VPN on OpkgTun1
mkdir -p "$ROOT/ndm" && echo usque >"$ROOT/ndm/OpkgTun0" && echo my-vpn >"$ROOT/ndm/OpkgTun1"
# WARP the way the panel adds it: in the background, reporting into a file
NUXK_STATUS="$ROOT/component-run" NUXK_TASK=warp NUXK_STARTED=1700000000 \
    $SH "$(f /opt/bin/nuxk)" warp --yes >"$ROOT/out" 2>&1 || { cat "$ROOT/out"; exit 1; }
check "warp from the panel: reported" "$(grep -c -e '^state done$' -e '^task warp$' -e '^message WARP установлен *$' "$ROOT/component-run")" "3"
check "warp from the panel: no NUXK_ vars to the agent" "$(cat "$(f /opt/var/run/nuxk.running.env)")" ""
NUXK_STATUS="$ROOT/component-run" NUXK_TASK=nfqws2 $SH "$(f /opt/bin/nuxk)" nfqws2 --yes >"$ROOT/out" 2>&1 || { cat "$ROOT/out"; exit 1; }
check "nfqws2: already there, said to the panel" "$(grep -c -e '^state done$' -e '^message nfqws2-keenetic .* уже стоит *$' "$ROOT/component-run")" "2"
check "warp: wired" "$(has "$C" 'ENGINE_USQUE="/opt/etc/init.d/S51usque"')/$(has "$C" 'PLANE_IFACE_WARP="OpkgTun0"')" "1/1"
check "warp: hosts desynced" "$(has "$(f /opt/etc/nfqws2/lists/user.list)" 'cloudflareclient.com')" "1"
$SH "$(f /opt/bin/nuxk)" vless --yes >"$ROOT/out" 2>&1 || { cat "$ROOT/out"; exit 1; }
check "vless: xray" "$(has "$(f /opt/sbin/xray)" 'Penetrates')" "1"
check "vless: no geoip on the router" "$(ls "$(f /opt/sbin)")" "xray"
check "vless: init" "$(has "$(f /opt/etc/init.d/S52xray-nuxk)" 'S52xray-nuxk')" "1"
check "vless: a free OpkgTun, ours" "$(cat "$ROOT/ndm/OpkgTun2" 2>/dev/null)" "nuxk-vless"
check "vless: someone else's untouched" "$(cat "$ROOT/ndm/OpkgTun1")" "my-vpn"
check "vless: router config saved" "$(has "$ROOT/ndm.saved" saved)" "1"
check "vless: wired" "$(has "$C" 'ENGINE_XRAY="/opt/etc/init.d/S52xray-nuxk"')/$(has "$C" 'PLANE_IFACE_VLESS="OpkgTun2"')" "1/1"
check "token kept" "$(has "$C" "API_TOKEN=\"$TOKEN\"")" "1"

# Dedicated MASQUE service: root-only staged installation, no WAN or credentials.
proxy=$(f /opt/etc/init.d/S50nuxk-vless-masque)
if $SH "$(f /opt/bin/nuxk)" vless-masque --yes >"$ROOT/out" 2>&1; then echo "FAIL missing USQUE"; exit 1; fi
mkdir -p "$(f /opt/etc/usque)" "$(f /opt/usr/bin)"
printf 'fixture\n' >"$(f /opt/etc/usque/session.conf)"
cat >"$(f /opt/usr/bin/usque)" <<EOF
#!$PY
import socket, time
server = socket.socket()
server.bind(("127.0.0.1",39191))
server.listen(1)
time.sleep(60)
EOF
chmod +x "$(f /opt/usr/bin/usque)"
echo "custom" >"$proxy"
if $SH "$(f /opt/bin/nuxk)" vless-masque --yes >"$ROOT/out" 2>&1; then echo "FAIL custom helper"; exit 1; fi
check "custom MASQUE preserved" "$(cat "$proxy")" custom
rm "$proxy"
if TEST_MASQUE=off $SH "$(f /opt/bin/nuxk)" vless-masque --yes >"$ROOT/out" 2>&1; then echo "FAIL direct trace"; exit 1; fi
[ ! -e "$proxy" ] && [ ! -e "$(f /opt/var/run/nuxk-vless-masque.pid)" ] || exit 1
$SH "$(f /opt/bin/nuxk)" vless-masque --yes >"$ROOT/out" 2>&1 || { cat "$ROOT/out"; exit 1; }
"$proxy" status || exit 1
pp=$(cat "$(f /opt/var/run/nuxk-vless-masque.pid)")
"$proxy" start || exit 1
check "dedicated MASQUE starts once" "$(cat "$(f /opt/var/run/nuxk-vless-masque.pid)")" "$pp"
$SH "$(f /opt/bin/nuxk)" vless-direct --yes >/dev/null || exit 1
[ -d "${proxy%/*}/.nuxk-vless-direct" ] || exit 1
"$proxy" stop || exit 1
rmdir "${proxy%/*}/.nuxk-vless-direct"
rm "$proxy" "$(f /opt/usr/bin/usque)" "$(f /opt/etc/usque/session.conf)"

# 5. an archive that isn't XTLS's
XRAY_TEST_SUM=0000 $SH "$(f /opt/bin/nuxk)" vless --yes >"$ROOT/out" 2>&1 || true
check "vless: another archive refused" "$(has "$ROOT/out" 'хеш архива xray не совпал')" "1"

# 5a. SmartDNS: a binary that isn't pymumu's is refused; then installed, not started
SMARTDNS_TEST_SUM=0000 $SH "$(f /opt/bin/nuxk)" dns --yes >"$ROOT/out" 2>&1 || true
check "dns: another binary refused" "$(has "$ROOT/out" 'хеш SmartDNS не совпал')/$([ -e "$(f /opt/sbin/smartdns)" ] && echo there || echo none)" "1/none"
$SH "$(f /opt/bin/nuxk)" dns --yes >"$ROOT/out" 2>&1 || { cat "$ROOT/out"; exit 1; }
check "dns: smartdns" "$("$(f /opt/sbin/smartdns)" -v)" "smartdns 1.2026.08.05-0921"
check "dns: init" "$(has "$(f /opt/etc/init.d/S53smartdns-nuxk)" 'S53smartdns-nuxk')" "1"
check "dns: the release noted" "$(cat "$(f /opt/etc/smartdns-nuxk/.release)")" "Release48.4"
check "dns: not on until chosen in the panel" "$([ -e "$(f /opt/etc/smartdns-nuxk/on)" ] && echo on || echo off)" "off"
check "dns: the router's config untouched" "$(has "$ROOT/ndm.saved" saved)" "1"
$SH "$(f /opt/bin/nuxk)" dns --yes >"$ROOT/out" 2>&1
check "dns: again — already there" "$(has "$ROOT/out" 'уже стоит')" "1"

# 6. a newer release, the way the panel starts it: the new release's own
# script does it, the agent moves, the old version is kept aside, the config
# isn't touched, and the panel's status file says how it went
nuxk() { $SH "$(f /opt/bin/nuxk)" "$@" >"$ROOT/out" 2>&1; }
RUN="$ROOT/update-run"
panel() { NUXK_STATUS=$RUN NUXK_FROM=$1 NUXK_STARTED=1700000000 nuxk update --yes; }
agent() { "$(f /opt/usr/bin/nuxk-core)" -version | cut -d' ' -f2; }
# Explicit plan-only mode is a user choice: updates must keep it verbatim.
sed 's/^PLANE_APPLY="1"/PLANE_APPLY="0"/' "$C" >"$ROOT/plan-only.conf"
cp "$ROOT/plan-only.conf" "$C"
release 0.3.1 '' 0.16.1
panel 0.3.0 || { cat "$ROOT/out"; exit 1; }
[ -n "${SHOW:-}" ] && cat "$ROOT/out"
check "update: new agent" "$(agent)" "0.3.1"
check "update: signature checked" "$(has "$ROOT/out" 'подпись релиза ✓')" "1"
check "update: the old version kept" "$("$(f /opt/var/lib/nuxk/prev/nuxk-core)" -version)" "nuxk-core 0.3.0 abc123"
check "update: the old web kept" "$(has "$(f /opt/var/lib/nuxk/prev/web/index.html)" 'nuxk 0.3.0')" "1"
check "update: new web" "$(has "$(f /opt/share/www/nuxk/index.html)" 'nuxk 0.3.1')" "1"
check "update: new command" "$(has "$(f /opt/bin/nuxk)" 'VERSION="0.3.1"')" "1"
check "update: config as it was" "$(has "$C" "API_TOKEN=\"$TOKEN\"")/$(has "$C" 'PLANE_IFACE_VLESS="OpkgTun2"')" "1/1"
check "update: explicit plan-only kept" "$(has "$C" '^PLANE_APPLY="0"')" "1"
check "update: complete config unchanged" "$(cmp -s "$ROOT/plan-only.conf" "$C" && echo yes)" "yes"
check "update: explicit plan-only explained" "$(has "$ROOT/out" 'Маршрутизация списков выключена')" "1"
check "update: the agent started without the installer's variables" "$(cat "$(f /opt/var/run/nuxk.running.env)")" ""
check "update: the panel sees it done" "$(sed -n 's/^state //p' "$RUN")/$(sed -n 's/^from //p' "$RUN")/$(sed -n 's/^to //p' "$RUN")/$(sed -n 's/^started //p' "$RUN")" "done/0.3.0/0.3.1/1700000000"
check "update: no temp left" "$(ls "$(f /opt/tmp)" | wc -l | tr -d ' ')" "0"
check "update: router config not saved again" "$(has "$ROOT/ndm.saved" saved)" "1"
# the xray adapter moves with the agent that drives it (xray itself didn't change)
check "update: new xray adapter" "$(has "$(f /opt/etc/init.d/S52xray-nuxk)" '# release 0.3.1')" "1"
check "update: the old xray adapter kept" "$(has "$(f /opt/var/lib/nuxk/prev/S52xray-nuxk)" '# release 0.3.0')" "1"
check "update: xray itself not downloaded again" "$(has "$ROOT/out" 'Xray-linux')" "0"
check "update: new SmartDNS adapter" "$(has "$(f /opt/etc/init.d/S53smartdns-nuxk)" '# release 0.3.1')" "1"
check "update: signed AWG driver installed" "$(has "$(f /opt/libexec/nuxk/warp-awg-device)" '# release 0.3.1')" "1"
check "update: previous AWG driver kept" "$(has "$(f /opt/var/lib/nuxk/prev/warp-awg-device)" '# release 0.3.0')" "1"
check "update: WARPSCOUT follows the signed bundle" "$(scout_version)" "0.16.1"
check "update: the old SmartDNS adapter kept" "$(has "$(f /opt/var/lib/nuxk/prev/S53smartdns-nuxk)" '# release 0.3.0')" "1"
check "update: SmartDNS itself not downloaded again" "$(has "$ROOT/out" 'smartdns-x86_64')" "0"

# 7. releases the agent refuses: SHA256SUMS changed after signing, no
# signature at all — nothing on the router changes
release 0.3.2
echo "0000  nuxk-core-mips" >>"$REL/SHA256SUMS"
panel 0.3.1 && check "changed sums: fails" "exit 0" "exit 1"
check "changed sums: says why" "$(has "$ROOT/out" 'не подписан ключом GP Horizon')" "1"
check "changed sums: agent as it was" "$(agent)" "0.3.1"
check "changed sums: the panel sees it failed" "$(sed -n 's/^state //p' "$RUN")" "failed"
release 0.3.2
rm -f "$REL/SHA256SUMS.sig"
nuxk update --yes && check "no signature: fails" "exit 0" "exit 1"
check "no signature: says why" "$(has "$ROOT/out" 'не подписан ключом GP Horizon')" "1"
check "no signature: agent as it was" "$(agent)" "0.3.1"

# 8. the latest release is older than what runs: nothing to do
release 0.3.0
nuxk update --yes || { cat "$ROOT/out"; exit 1; }
check "older release: left alone" "$(has "$ROOT/out" 'новее последнего релиза 0.3.0')/$(agent)" "1/0.3.1"

# 9. nuxk rollback: the version kept aside comes back (offline)
NUXK_BASE_URL=file:///nonexistent nuxk rollback --yes || { cat "$ROOT/out"; exit 1; }
check "rollback: old agent" "$(agent)" "0.3.0"
check "rollback: old web" "$(has "$(f /opt/share/www/nuxk/index.html)" 'nuxk 0.3.0')" "1"
check "rollback: the command stays new" "$(has "$(f /opt/bin/nuxk)" 'VERSION="0.3.1"')" "1"
check "rollback: old xray adapter" "$(has "$(f /opt/etc/init.d/S52xray-nuxk)" '# release 0.3.0')" "1"
check "rollback: old SmartDNS adapter" "$(has "$(f /opt/etc/init.d/S53smartdns-nuxk)" '# release 0.3.0')" "1"
check "rollback: previous AWG driver restored" "$(has "$(f /opt/libexec/nuxk/warp-awg-device)" '# release 0.3.0')" "1"
check "rollback: previous WARPSCOUT restored" "$(scout_version)" "0.16.0"
check "rollback: nuxk DNS out of the DNS proxy first" "$(has "$ROOT/rci.log" '"parse":"no ip name-server 192.168.9.1:53053"')" "1"
release 0.3.1
nuxk update --yes || { cat "$ROOT/out"; exit 1; }
check "and forward again" "$(agent)" "0.3.1"

# 10. a new version that won't answer: the old one back by itself
release 0.3.2 broken
panel 0.3.1 && check "broken: fails" "exit 0" "exit 1"
[ -n "${SHOW:-}" ] && cat "$ROOT/out"
check "broken: rolled back" "$(agent)" "0.3.1"
check "broken: old web back" "$(has "$(f /opt/share/www/nuxk/index.html)" 'nuxk 0.3.1')" "1"
check "broken: says so" "$(has "$ROOT/out" 'Вернул прежнюю версию 0.3.1')" "1"
check "broken: the panel sees it rolled back" "$(sed -n 's/^state //p' "$RUN")/$(sed -n 's/^to //p' "$RUN")" "rolled_back/0.3.2"
check "broken: agent running" "$([ -f "$(f /opt/var/run/nuxk.running)" ] && echo yes)" "yes"
check "broken: xray adapter back" "$(has "$(f /opt/etc/init.d/S52xray-nuxk)" '# release 0.3.1')" "1"

# 11. the downloaded script run over an older nuxk (no `update`, as from a
# router set up before `nuxk` existed): the same safety net
release 0.3.3 broken
lite --yes && check "reinstall broken: fails" "exit 0" "exit 1"
check "reinstall broken: rolled back" "$(agent)" "0.3.1"
check "reinstall broken: says so" "$(has "$ROOT/out" 'Вернул прежнюю версию 0.3.1')" "1"
check "reinstall broken: xray adapter back" "$(has "$(f /opt/etc/init.d/S52xray-nuxk)" '# release 0.3.1')" "1"

# 12. status
$SH "$(f /opt/bin/nuxk)" >"$ROOT/out" 2>&1
check "status: running" "$(has "$ROOT/out" '0.3.1 · работает')" "1"

# 13. uninstall: agent gone, routing objects dropped, config and lists aside
: >"$ROOT/rci.log"
touch "$ROOT/native-owned" "$ROOT/native-foreign" "$NUXK_ROOT/stop-fails"
nuxk uninstall --yes && check "uninstall refuses to clean while core remains running" "exit 0" "exit 1"
check "failed stop retains the installed command and config" "$([ -x "$(f /opt/bin/nuxk)" ] && [ -f "$C" ] && echo kept)" "kept"
check "failed stop leaves native state alone" "$([ -f "$ROOT/native-owned" ] && echo kept)" "kept"
rm "$NUXK_ROOT/stop-fails"
touch "$ROOT/cleanup-fails"
nuxk uninstall --yes && check "uninstall fails when native cleanup fails" "exit 0" "exit 1"
check "cleanup failure retains agent, shim and config" "$([ -x "$(f /opt/usr/bin/nuxk-core)" ] && [ -x "$(f /opt/etc/nuxk/engines/S51nfqws2-nuxk)" ] && [ -f "$C" ] && echo kept)" "kept"
check "cleanup failure leaves native state alone" "$([ -f "$ROOT/native-owned" ] && echo kept)" "kept"
rm "$ROOT/cleanup-fails"
touch "$ROOT/cleanup-unsupported"
nuxk uninstall --yes && check "uninstall refuses an old core without cleanup CLI" "exit 0" "exit 1"
check "old core requires an explicit upgrade" "$(has "$ROOT/out" 'обновите')" "1"
check "old core retains configuration" "$([ -f "$C" ] && echo kept)" "kept"
rm "$ROOT/cleanup-unsupported"
$SH "$(f /opt/bin/nuxk)" uninstall --yes >"$ROOT/out" 2>&1 || { cat "$ROOT/out"; exit 1; }
check "uninstall: agent gone" "$([ ! -e "$(f /opt/usr/bin/nuxk-core)" ] && echo gone)" "gone"
check "uninstall: the kept version gone" "$([ -e "$(f /opt/var/lib/nuxk/prev)" ] && echo left || echo gone)" "gone"
check "uninstall: command gone" "$([ -e "$(f /opt/bin/nuxk)" ] && echo left || echo gone)" "gone"
check "uninstall: config aside" "$(has "$(f /opt/etc/nuxk.removed/nuxk.conf)" 'API_TOKEN')" "1"
check "uninstall: owned native state removed after stopping core" "$([ ! -f "$ROOT/native-owned" ] && echo gone)" "gone"
check "uninstall: foreign native state retained" "$([ -f "$ROOT/native-foreign" ] && echo kept)" "kept"
check "uninstall: does not issue unchecked legacy RCI deletions" "$(wc -l <"$ROOT/rci.log" | tr -d ' ')" "0"
check "uninstall: xray kept by default" "$([ -x "$(f /opt/sbin/xray)" ] && echo kept || echo gone)" "kept"
check "uninstall: SmartDNS goes with nuxk" "$([ -e "$(f /opt/sbin/smartdns)" ] || [ -e "$(f /opt/etc/init.d/S53smartdns-nuxk)" ] && echo left || echo gone)" "gone"
check "uninstall: nfqws2's list stays" "$(has "$(f /opt/etc/nfqws2/lists/user.list)" 'youtube.com')" "1"
check "uninstall: bundled WARPSCOUT gone" "$(scout_version)" "absent"

# 14. an xray that dies at start (Go 1.26 on a 3.4 kernel): a whole install
# skips VLESS and goes on; asked for by name, it's a failure
release 0.3.4 '' 0.16.0
rm -f "$(f /opt/sbin/xray)"
BADX="$ROOT/xtls-bad"
mkdir -p "$BADX/v26.3.27"
printf '#!/bin/sh\necho "futexwakeup addr=0x486032c returned -89" >&2\nexit 2\n' >"$ROOT/xray-bad"
"$PY" -c "import zipfile,sys; z=zipfile.ZipFile(sys.argv[1],'w'); z.write(sys.argv[2],'xray'); z.close()" \
    "$BADX/v26.3.27/Xray-linux-64.zip" "$ROOT/xray-bad"
BADSUM=$(sha256sum "$BADX/v26.3.27/Xray-linux-64.zip" | cut -d' ' -f1)
downloads=$(scout_downloads)
TEST_KOS=5.01.C.0.0-2 XRAY_BASE_URL=$(furl "$BADX") XRAY_TEST_SUM=$BADSUM lite --yes --with-vless || { cat "$ROOT/out"; exit 1; }
check "old firmware: fresh Horizon skips Scout download" "$(scout_version)/$(scout_downloads)" "absent/$downloads"
check "old firmware: installer explains the Scout requirement" "$(has "$ROOT/out" 'KeeneticOS 5.2.0 или новее')" "1"
check "bad xray: VLESS skipped, said why" "$(has "$ROOT/out" 'xray 26.3.27 не запускается на этом роутере (x64-3.2) — VLESS пропускаю')" "1"
check "bad xray: said again at the end" "$(has "$ROOT/out" 'VLESS пропущен: xray 26.3.27 не запускается на этом роутере — повторить: nuxk vless')" "1"
check "bad xray: the rest installed and started" "$(agent)/$(has "$ROOT/out" 'nuxk-core отвечает')" "0.3.4/1"
check "bad xray: nothing of it left" "$(ls "$(f /opt/sbin)" 2>/dev/null | wc -l | tr -d ' ')" "0"
check "bad xray: not wired" "$(has "$C" 'ENGINE_XRAY="/opt/etc/init.d/S52xray-nuxk"')" "0"
XRAY_BASE_URL=$(furl "$BADX") XRAY_TEST_SUM=$BADSUM $SH "$(f /opt/bin/nuxk)" vless --yes >"$ROOT/out" 2>&1 &&
    check "bad xray by name: fails" "exit 0" "exit 1"
check "bad xray by name: says why" "$(has "$ROOT/out" 'xray 26.3.27 не запускается на этом роутере')" "1"

# 15. a firmware that won't make an OpkgTun (seen on a mipsel Keenetic): a
# whole install skips VLESS and goes on; xray isn't counted as installed
grep -l nuxk-vless "$ROOT"/ndm/* | xargs rm -f # the router never had ours
rm -f "$(f /opt/sbin/xray)"
saved=$(has "$ROOT/ndm.saved" saved)
touch "$ROOT/ndm.refuse"
TEST_KOS=5.01.C.0.0-2 NUXK_STATUS="$ROOT/run-status" lite --yes --with-vless || { cat "$ROOT/out"; exit 1; }
[ -n "${SHOW:-}" ] && cat "$ROOT/out"
check "no OpkgTun: the panel told, next to done" "$(grep -c -e '^state done' -e '^message .* · VLESS пропущен: Keenetic не создал интерфейс OpkgTun' "$ROOT/run-status")" "2"
check "no OpkgTun: xray gone too (35 MB)" "$([ -e "$(f /opt/sbin/xray)" ] && echo there || echo gone)" "gone"
check "no OpkgTun: VLESS skipped, said why" "$(has "$ROOT/out" 'не создался: Command::Base error\[7405600\]: Cannot create NDM interface — VLESS пропускаю')" "1"
check "no OpkgTun: the rest installed and started" "$(has "$ROOT/out" 'nuxk-core отвечает')" "1"
check "no OpkgTun: no adapter, asked again next time" "$([ -e "$(f /opt/etc/init.d/S52xray-nuxk)" ] && echo there || echo gone)" "gone"
check "no OpkgTun: not wired, config not saved" "$(has "$C" 'ENGINE_XRAY="/opt/etc/init.d/S52xray-nuxk"')/$(has "$ROOT/ndm.saved" saved)" "0/$saved"
rm -f "$ROOT/ndm.refuse"

# 16. usque installed but its OpkgTun never made (its ndmc died): `nuxk warp`
# installs it again instead of "already there", and says the interface is missing
rm -f "$ROOT/ndm/OpkgTun0"
: >"$ROOT/opkg.log"
TEST_KOS=5.01.C.0.0-2 $SH "$(f /opt/bin/nuxk)" warp --yes >"$ROOT/out" 2>&1 || { cat "$ROOT/out"; exit 1; }
check "warp, no interface: installed again" "$(has "$ROOT/opkg.log" 'usque-keenetic-x86_64.ipk')/$(has "$ROOT/out" 'WARP уже стоит')" "1/0"
check "warp, no interface: said so" "$(has "$ROOT/out" 'интерфейса OpkgTun0 в Keenetic нет')" "1"
echo usque >"$ROOT/ndm/OpkgTun0"
$SH "$(f /opt/bin/nuxk)" warp --yes >"$ROOT/out" 2>&1
check "warp, interface back: already there" "$(has "$ROOT/out" 'WARP уже стоит')" "1"

# 17. a release with WARPSCOUT for another architecture is still installable.
release 0.3.5 '' 0.16.1
TEST_OPKG_ARCH=mipselsf-k3.4 nuxk update --yes || { cat "$ROOT/out"; exit 1; }
check "mipsel: core updates without a WARPSCOUT asset" "$(agent)/$(scout_version)" "0.3.5/absent"
TEST_OPKG_ARCH=mipselsf-k3.4 lite scout --yes && check "mipsel: named Scout install fails" "exit 0" "exit 1"
check "mipsel: named Scout install describes the alternative" "$(has "$ROOT/out" 'Импортируйте готовый профиль в KeeneticOS')" "1"

release 0.3.5 '' 0.19.0 mipsel
TEST_OPKG_ARCH=mipselsf-k3.4 lite scout --yes || { cat "$ROOT/out"; exit 1; }
check "mipsel: signed Scout installed" "$(scout_version)" "0.19.0"

# 18. An unavailable or incompatible optional Scout leaves core update usable.
release 0.3.6 '' 0.16.0
nuxk update --yes || { cat "$ROOT/out"; exit 1; }
check "scout update fixture installed" "$(agent)/$(scout_version)" "0.3.6/0.16.0"
release 0.3.7 '' unusable
nuxk update --yes || { cat "$ROOT/out"; exit 1; }
check "scout cannot start: core updated, old Scout kept" "$(agent)/$(scout_version)" "0.3.7/0.16.0"
check "scout cannot start: update explains the skip" "$(has "$ROOT/out" 'WARPSCOUT не обновлён')" "1"
release 0.3.8 '' 0.16.1
rm -f "$REL/warpscout-x86_64"
nuxk update --yes || { cat "$ROOT/out"; exit 1; }
check "scout download failed: core updated, old Scout kept" "$(agent)/$(scout_version)" "0.3.8/0.16.0"
check "scout download failed: no temporary files left" "$(ls "$(f /opt/tmp)" | wc -l | tr -d ' ')" "0"

# 19. Scout requires KeeneticOS 5.2. An older router still updates and rolls
# back the core with its existing config and Scout backup intact.
release 0.3.9 '' 0.17.0
downloads=$(scout_downloads)
cp "$C" "$ROOT/pre-scout-update.conf"
TEST_KOS=5.01.C.0.0-2 nuxk update --yes || { cat "$ROOT/out"; exit 1; }
check "old firmware: core updates without downloading or replacing Scout" "$(agent)/$(scout_version)/$(scout_downloads)" "0.3.9/0.16.0/$downloads"
check "old firmware: update explains the Scout requirement" "$(has "$ROOT/out" 'KeeneticOS 5.2.0 или новее')" "1"
TEST_KOS=5.01.C.0.0-2 nuxk scout --yes && check "old firmware: existing Scout reported unsupported" "exit 0" "exit 1"
check "old firmware: command retains existing Scout" "$(scout_version)" "0.16.0"
TEST_KOS=5.01.C.0.0-2 nuxk rollback --yes || { cat "$ROOT/out"; exit 1; }
check "old firmware: rollback keeps the Scout backup" "$(agent)/$(scout_version)" "0.3.8/0.16.0"
check "old firmware: original configuration unchanged" "$(cmp -s "$ROOT/pre-scout-update.conf" "$C" && echo yes)" "yes"

rm -f "$SCOUT"
release 0.3.8 '' 0.17.0
for kos in 5.01.C.0.0-2 unavailable 5.02broken; do
    TEST_KOS=$kos nuxk scout --yes && check "$kos: direct Scout install fails" "exit 0" "exit 1"
    check "$kos: command reports firmware requirement" "$(has "$ROOT/out" 'KeeneticOS 5.2.0 или новее')" "1"
    check "$kos: direct install skips Scout download" "$(scout_version)/$(scout_downloads)" "absent/$downloads"
done
TEST_KOS=5.02.C.0.0-2 nuxk scout --yes || { cat "$ROOT/out"; exit 1; }
check "Hopper firmware: direct Scout install succeeds" "$(scout_version)" "0.17.0"

usque_retry_regressions
lifecycle_regressions

[ "$fail" = 0 ] && echo "all lite installer tests passed"
exit "$fail"
