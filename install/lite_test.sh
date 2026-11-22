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
trap 'rm -rf "$ROOT"' EXIT
PY=""
for p in python3 python; do "$p" -c 1 >/dev/null 2>&1 && PY=$(command -v "$p") && break; done
[ -n "$PY" ] || { echo "need python3"; exit 1; }
command -v ssh-keygen >/dev/null 2>&1 || { echo "need ssh-keygen"; exit 1; }
REAL_CURL=$(command -v curl)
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
release() { # release VERSION [broken] [SCOUT_VERSION]
    v=$1
    rm -rf "${REL:?}"/*
    cat >"$REL/nuxk-core-x86_64" <<EOF
#!/bin/sh
# ${2:+BROKEN}
case "\$1" in
-version) echo "nuxk-core $v abc123" ;;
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
restart | start) mkdir -p "$(dirname "$M")"; touch "$M"; env | grep '^NUXK_' | grep -v -e '^NUXK_ROOT=' -e '^NUXK_TEST_WAIT=' | sort >"$M.env"; echo "Started nuxk-core" ;;
stop) rm -f "$M" ;;
status) [ -f "$M" ] && echo "nuxk-core is running" || echo "nuxk-core is stopped" ;;
esac
EOF
    cp "$TOP/engines/nuxk-nfqws2/S51nfqws2-nuxk" "$TOP/engines/nuxk-xray/S52xray-nuxk" "$REL/"
    echo "# release $v" >>"$REL/S52xray-nuxk" # which release's adapter is on the router
    cp "$TOP/engines/nuxk-smartdns/S53smartdns-nuxk" "$REL/"
    echo "# release $v" >>"$REL/S53smartdns-nuxk"
    printf '#!/bin/sh\n# release %s\n' "$v" >"$REL/warp-awg-device"
    sed "s/^VERSION=\"@VERSION@\"/VERSION=\"$v\"/" "$LITE" >"$REL/nuxk-lite.sh"
    mkdir -p "$ROOT/web/assets" && echo "<!doctype html><title>nuxk $v</title>" >"$ROOT/web/index.html" && echo 1 >"$ROOT/web/assets/app.js"
    tar -C "$ROOT/web" -czf "$REL/nuxk-web-lite-$v.tar.gz" .
    echo "fake ipk" >"$REL/usque-keenetic-x86_64.ipk"
    if [ -n "${3:-}" ]; then
        printf '#!/bin/sh\n[ "$1" = version ] || exit 1\necho %s\n' "$3" >"$REL/warpscout-x86_64"
    fi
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
print-architecture) echo "arch all 1"; echo "arch noarch 1"; echo "arch x64-3.2 10" ;;
list-installed) [ -n "\${2:-}" ] && grep "^\$2 " "$STATE" || cat "$STATE" ;;
update) echo "Downloading ..." ;;
install) shift; for p in "\$@"; do case "\$p" in --*) continue ;; esac; echo "Installing \$p"
  case "\$p" in
  *.ipk)
    [ "\$(cat "\$p")" = "fake ipk" ] || exit 1
    echo "usque-keenetic - 0.4.0" >>"$STATE"
    mkdir -p "\$NUXK_ROOT/opt/etc/usque" "\$NUXK_ROOT/opt/etc/init.d"; echo 'IFACE="opkgtun0"' >"\$NUXK_ROOT/opt/etc/usque/usque.conf"
    printf '#!/bin/sh\n[ "\$1" = info ] && { echo "service.running 1"; echo "tunnel.state connected"; }\ntrue\n' >"\$NUXK_ROOT/opt/etc/init.d/S51usque"
    chmod +x "\$NUXK_ROOT/opt/etc/init.d/S51usque"; continue ;;
  nfqws2-keenetic)
    mkdir -p "\$NUXK_ROOT/opt/etc/init.d"; printf '#!/bin/sh\necho stock \$1\n' >"\$NUXK_ROOT/opt/etc/init.d/S51nfqws2"; chmod +x "\$NUXK_ROOT/opt/etc/init.d/S51nfqws2" ;;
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
"show version") echo '   release: 5.01'; echo '     model: Keenetic Test' ;;
"show interface "*) f="\$D/\${2#show interface }"; [ -f "\$f" ] || exit 1; echo "  description: \$(cat "\$f")" ;;
"interface "*" description "*) r=\${2#interface }; mkdir -p "\$D"; echo "\${r#* description }" >"\$D/\${r%% *}" ;;
"no interface "*) rm -f "\$D/\${2#no interface }" ;;
"interface "*) [ -f "$ROOT/ndm.refuse" ] && { echo "Command::Base error[7405600]: Cannot create NDM interface"; exit 1; }
  i=\${2#interface }; mkdir -p "\$D"; [ -f "\$D/\$i" ] || echo - >"\$D/\$i" ;;
"system configuration save") echo saved >>"$ROOT/ndm.saved" ;;
esac
EOF
cat >"$BIN/ip" <<EOF
#!/bin/sh
case "\$*" in
-V) grep -q '^ip-full ' "$STATE" || exit 1; echo 'ip utility, iproute2-test' ;;
"link show dev awg0") [ -f "$ROOT/awg0.occupied" ] ;;
*) echo "5: br0    inet 192.168.9.1/24 brd 192.168.9.255 scope global br0" ;;
esac
EOF
printf '#!/bin/sh\nexit 0\n' >"$BIN/iptables"
printf '#!/bin/sh\nexit 0\n' >"$BIN/ipset"
printf '#!/bin/sh\nfor m in nfnetlink_queue xt_NFQUEUE xt_connbytes xt_multiport; do echo "$m 1 0"; done\n' >"$BIN/lsmod"
# curl: the real one for file://; the agent's healthz (not a broken one's) and
# the router's RCI answer here
cat >"$BIN/curl" <<EOF
#!/bin/sh
case "\$*" in
*/api/v1/healthz*) grep -q BROKEN "\$NUXK_ROOT/opt/usr/bin/nuxk-core" 2>/dev/null && exit 7; echo '{"status":"ok"}'; exit 0 ;;
*:79/rci/*) echo "\$*" >>"$ROOT/rci.log"; echo '{}'; exit 0 ;;
esac
exec "$REAL_CURL" "\$@"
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
export NUXK_TEST_WAIT=2 # a dead agent: 2 s, not 15

fail=0
check() { # check DESC ACTUAL EXPECTED
    if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1: got '$2', want '$3'"; fail=1; fi
}
has() { grep -c -- "$2" "$1" 2>/dev/null || true; } # has FILE TEXT → count
f() { echo "$NUXK_ROOT$1"; }
SH="${SH:-sh}" # the shell under test: SH="busybox sh" is the router's
lite() { $SH "$LITE" "$@" >"$ROOT/out" 2>&1; }

resign() { (cd "$REL" && rm -f SHA256SUMS SHA256SUMS.sig &&
    sha256sum -- * >SHA256SUMS && ssh-keygen -Y sign -f "$ROOT/key" -n nuxk-release SHA256SUMS 2>/dev/null); }

SCOUT=$(f /opt/libexec/nuxk/warpscout)
SCOUT_ASSET=warpscout-x86_64
scout_version() { if [ -x "$SCOUT" ]; then "$SCOUT" version; else echo absent; fi; }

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
lite --yes || { cat "$ROOT/out"; exit 1; }
[ -n "${SHOW:-}" ] && cat "$ROOT/out" # SHOW=1: what a person sees
check "installed agent" "$("$(f /opt/usr/bin/nuxk-core)" -version)" "nuxk-core 0.3.0 abc123"
check "install: WARPSCOUT ships with the agent" "$(scout_version)" "0.16.0"
check "deps installed" "$(has "$ROOT/opkg.log" 'install ca-certificates ipset')" "1"
check "nfqws2 feed" "$(has "$(f /opt/etc/opkg/nfqws2-keenetic.conf)" 'nfqws2-keenetic https://nfqws.github.io')" "1"
check "web unpacked" "$(has "$(f /opt/share/www/nuxk/index.html)" 'nuxk 0.3.0')" "1"
check "adapter" "$(has "$(f /opt/etc/nuxk/engines/S51nfqws2-nuxk)" 'nuxk adapter shim over the STOCK')" "1"
check "nuxk command" "$(has "$(f /opt/bin/nuxk)" 'VERSION="0.3.0"')" "1"
C=$(f /opt/etc/nuxk/nuxk.conf)
check "conf: LAN address" "$(has "$C" 'LISTEN="192.168.9.1:4141"')" "1"
check "conf: nfqws2 wired" "$(has "$C" 'ENGINE_NFQWS2="/opt/etc/nuxk/engines/S51nfqws2-nuxk"')" "1"
check "conf: no WARP" "$(has "$C" 'ENGINE_USQUE=""')" "1"
check "conf: plan only" "$(has "$C" '^PLANE_APPLY="0"')" "1"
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

# 3. again: nothing to do — but a router set up before this installer gets
# the nuxk command; the agent now there checks the release's signature
rm -f "$(f /opt/bin/nuxk)"
lite --yes
check "rerun: nothing to install" "$(has "$ROOT/out" 'всё уже стоит')" "1"
check "rerun: the command comes back" "$(has "$(f /opt/bin/nuxk)" 'VERSION="0.3.0"')" "1"
check "rerun: signature checked by the agent" "$(has "$ROOT/out" 'подпись релиза ✓ SHA256:test-key')" "1"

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
SCOUT_STATE=$(f /opt/etc/nuxk/warpscout)
mkdir -p "$SCOUT_STATE"
printf 'local profile\n' >"$SCOUT_STATE/profile"
release 0.3.1 '' 0.16.1
panel 0.3.0 || { cat "$ROOT/out"; exit 1; }
[ -n "${SHOW:-}" ] && cat "$ROOT/out"
check "update: new agent" "$(agent)" "0.3.1"
check "update: ships target WARPSCOUT" "$(scout_version)" "0.16.1"
check "update: WARPSCOUT state kept" "$(cat "$SCOUT_STATE/profile")" "local profile"
check "update: signature checked" "$(has "$ROOT/out" 'подпись релиза ✓')" "1"
check "update: the old version kept" "$("$(f /opt/var/lib/nuxk/prev/nuxk-core)" -version)" "nuxk-core 0.3.0 abc123"
check "update: the old web kept" "$(has "$(f /opt/var/lib/nuxk/prev/web/index.html)" 'nuxk 0.3.0')" "1"
check "update: new web" "$(has "$(f /opt/share/www/nuxk/index.html)" 'nuxk 0.3.1')" "1"
check "update: new command" "$(has "$(f /opt/bin/nuxk)" 'VERSION="0.3.1"')" "1"
check "update: config as it was" "$(has "$C" "API_TOKEN=\"$TOKEN\"")/$(has "$C" 'PLANE_IFACE_VLESS="OpkgTun2"')" "1/1"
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
check "rollback: restores matching WARPSCOUT" "$(scout_version)" "0.16.0"
check "rollback: old web" "$(has "$(f /opt/share/www/nuxk/index.html)" 'nuxk 0.3.0')" "1"
check "rollback: the command stays new" "$(has "$(f /opt/bin/nuxk)" 'VERSION="0.3.1"')" "1"
check "rollback: old xray adapter" "$(has "$(f /opt/etc/init.d/S52xray-nuxk)" '# release 0.3.0')" "1"
check "rollback: old SmartDNS adapter" "$(has "$(f /opt/etc/init.d/S53smartdns-nuxk)" '# release 0.3.0')" "1"
check "rollback: previous AWG driver restored" "$(has "$(f /opt/libexec/nuxk/warp-awg-device)" '# release 0.3.0')" "1"
check "rollback: nuxk DNS out of the DNS proxy first" "$(has "$ROOT/rci.log" '"parse":"no ip name-server 192.168.9.1:53053"')" "1"
release 0.3.1 '' 0.16.1
nuxk update --yes || { cat "$ROOT/out"; exit 1; }
check "and forward again" "$(agent)" "0.3.1"

# 10. a new version that won't answer: the old one back by itself
release 0.3.2 broken 0.16.2
panel 0.3.1 && check "broken: fails" "exit 0" "exit 1"
[ -n "${SHOW:-}" ] && cat "$ROOT/out"
check "broken: rolled back" "$(agent)" "0.3.1"
check "broken: rolls WARPSCOUT back too" "$(scout_version)" "0.16.1"
check "broken: WARPSCOUT state kept" "$(cat "$SCOUT_STATE/profile")" "local profile"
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
$SH "$(f /opt/bin/nuxk)" uninstall --yes >"$ROOT/out" 2>&1 || { cat "$ROOT/out"; exit 1; }
check "uninstall: agent gone" "$(ls "$(f /opt/usr/bin)" | wc -l | tr -d ' ')" "0"
check "uninstall: managed WARPSCOUT gone" "$(scout_version)" "absent"
check "uninstall: WARPSCOUT state aside" "$(cat "$(f /opt/etc/nuxk.removed/warpscout/profile)")" "local profile"
check "uninstall: the kept version gone" "$([ -e "$(f /opt/var/lib/nuxk/prev)" ] && echo left || echo gone)" "gone"
check "uninstall: command gone" "$([ -e "$(f /opt/bin/nuxk)" ] && echo left || echo gone)" "gone"
check "uninstall: config aside" "$(has "$(f /opt/etc/nuxk.removed/nuxk.conf)" 'API_TOKEN')" "1"
check "uninstall: nuxk routes dropped" "$(has "$ROOT/rci.log" '"group":"nuxk-vless","interface":"OpkgTun2","no":true')" "1"
check "uninstall: nuxk DNS taken out of the DNS proxy" "$(has "$ROOT/rci.log" '"parse":"no ip name-server 192.168.9.1:53053"')" "1"
check "uninstall: xray kept by default" "$([ -x "$(f /opt/sbin/xray)" ] && echo kept || echo gone)" "kept"
check "uninstall: SmartDNS goes with nuxk" "$([ -e "$(f /opt/sbin/smartdns)" ] || [ -e "$(f /opt/etc/init.d/S53smartdns-nuxk)" ] && echo left || echo gone)" "gone"
check "uninstall: nfqws2's list stays" "$(has "$(f /opt/etc/nfqws2/lists/user.list)" 'youtube.com')" "1"

# 14. an xray that dies at start (Go 1.26 on a 3.4 kernel): a whole install
# skips VLESS and goes on; asked for by name, it's a failure
release 0.3.4
rm -f "$(f /opt/sbin/xray)"
BADX="$ROOT/xtls-bad"
mkdir -p "$BADX/v26.3.27"
printf '#!/bin/sh\necho "futexwakeup addr=0x486032c returned -89" >&2\nexit 2\n' >"$ROOT/xray-bad"
"$PY" -c "import zipfile,sys; z=zipfile.ZipFile(sys.argv[1],'w'); z.write(sys.argv[2],'xray'); z.close()" \
    "$BADX/v26.3.27/Xray-linux-64.zip" "$ROOT/xray-bad"
BADSUM=$(sha256sum "$BADX/v26.3.27/Xray-linux-64.zip" | cut -d' ' -f1)
XRAY_BASE_URL=$(furl "$BADX") XRAY_TEST_SUM=$BADSUM lite --yes --with-vless || { cat "$ROOT/out"; exit 1; }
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
NUXK_STATUS="$ROOT/run-status" lite --yes --with-vless || { cat "$ROOT/out"; exit 1; }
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
$SH "$(f /opt/bin/nuxk)" warp --yes >"$ROOT/out" 2>&1 || { cat "$ROOT/out"; exit 1; }
check "warp, no interface: installed again" "$(has "$ROOT/opkg.log" 'usque-keenetic-x86_64.ipk')/$(has "$ROOT/out" 'WARP уже стоит')" "1/0"
check "warp, no interface: said so" "$(has "$ROOT/out" 'интерфейса OpkgTun0 в Keenetic нет')" "1"
echo usque >"$ROOT/ndm/OpkgTun0"
$SH "$(f /opt/bin/nuxk)" warp --yes >"$ROOT/out" 2>&1
check "warp, interface back: already there" "$(has "$ROOT/out" 'WARP уже стоит')" "1"

# 17. installing Horizon's own AWG does not restart or select a tunnel.
# The fixture represents the TUN character-device prerequisite only.
if [ -c /dev/null ] && command -v ln >/dev/null 2>&1; then
    AWG=$(f /opt/libexec/nuxk/amneziawg)
    AWG_ASSET=nuxk-awg-x86_64.tar.gz
    AWG_FILES=$ROOT/awg-bundle
    mkdir -p "$AWG_FILES" "$(f /dev/net)"
    printf '#!/bin/sh\n[ "$1" = --version ] && echo "amneziawg-go fixture"\n' >"$AWG_FILES/amneziawg-go"
    printf '#!/bin/sh\n[ "$1" = --version ] && echo "amneziawg-tools fixture"\n' >"$AWG_FILES/awg"
    chmod 755 "$AWG_FILES/"*
    release 0.3.4
    if [ -n "${AWG_TEST_PACKAGE:-}" ]; then
        cp "$AWG_TEST_PACKAGE" "$REL/$AWG_ASSET"
        echo "AWG fixture archive SHA-256: $(sha256sum "$REL/$AWG_ASSET" | awk '{print $1}')"
    else
        tar -C "$AWG_FILES" -czf "$REL/$AWG_ASSET" amneziawg-go awg
    fi
    resign
    [ "$(agent)" = 0.3.4 ] || exit 1
    NUXK_VERSION=0.3.4 lite awg --yes && check "awg, missing TUN: fails" "exit 0" "exit 1"
    check "awg, missing TUN: says why" "$(has "$ROOT/out" '/dev/net/tun')" "1"
    check "awg, missing TUN: no pair" "$([ -e "$AWG" ] && echo present || echo absent)" "absent"
    if ln -s /dev/null "$(f /dev/net/tun)" && [ -c "$(f /dev/net/tun)" ]; then
        NUXK_VERSION=0.3.3 lite awg --yes && check "awg, wrong release: fails" "exit 0" "exit 1"
        check "awg, wrong release: says why" "$(has "$ROOT/out" 'версия пакета должна совпадать')" "1"
        check "awg, wrong release: no pair" "$([ -e "$AWG" ] && echo present || echo absent)" "absent"
        touch "$ROOT/awg0.occupied"
        NUXK_VERSION=0.3.4 lite awg --yes && check "awg, occupied interface: fails" "exit 0" "exit 1"
        check "awg, occupied interface: says why" "$(has "$ROOT/out" 'awg0 занят')" "1"
        rm -f "$ROOT/awg0.occupied"
        cp "$REL/$AWG_ASSET" "$ROOT/awg-clean.tar.gz"
        printf 'corrupt' >>"$REL/$AWG_ASSET"
        NUXK_VERSION=0.3.4 lite awg --yes && check "awg, wrong hash: fails" "exit 0" "exit 1"
        check "awg, wrong hash: says why" "$(has "$ROOT/out" 'не совпал с SHA256SUMS')" "1"
        cp "$ROOT/awg-clean.tar.gz" "$REL/$AWG_ASSET"
        "$PY" -c 'import sys,tarfile; t=tarfile.open(sys.argv[1],"w:gz"); t.add(sys.argv[2],arcname="amneziawg-go"); i=tarfile.TarInfo("awg"); i.type=tarfile.SYMTYPE; i.linkname="/bin/sh"; t.addfile(i); t.close()' "$REL/$AWG_ASSET" "$AWG_FILES/amneziawg-go"
        resign
        NUXK_VERSION=0.3.4 lite awg --yes && check "awg, linked member: fails" "exit 0" "exit 1"
        check "awg, linked member: no pair" "$([ -e "$AWG" ] && echo present || echo absent)" "absent"
        cp "$ROOT/awg-clean.tar.gz" "$REL/$AWG_ASSET"
        resign
        rm "$REL/SHA256SUMS.sig"
        NUXK_VERSION=0.3.4 lite awg --yes && check "awg, unsigned release: fails" "exit 0" "exit 1"
        check "awg, unsigned release: no pair" "$([ -e "$AWG" ] && echo present || echo absent)" "absent"
        resign
        mkdir "$AWG"
        printf 'existing\n' >"$AWG/awg"
        NUXK_VERSION=0.3.4 lite awg --yes && check "awg, existing unowned pair: fails" "exit 0" "exit 1"
        check "awg, existing unowned pair: untouched" "$(cat "$AWG/awg")" existing
        rm "$AWG/awg"
        rmdir "$AWG"
        # A restart would rewrite .env. USQUE must still be byte-identical.
        touch "$(f /opt/var/run/nuxk.running.env)"
        echo keep >"$(f /opt/var/run/nuxk.running.env)"
        usque_before=$(sha256sum "$(f /opt/etc/init.d/S51usque)")
        conf_before=$(sha256sum "$(f /opt/etc/nuxk/nuxk.conf)")
        : >"$ROOT/opkg.log"
        NUXK_VERSION=0.3.4 NUXK_STATUS="$ROOT/awg-install-status" NUXK_TASK=awg lite awg --yes ||
            { cat "$ROOT/out"; check "awg install" failed installed; }
        check "awg: both binaries published" "$([ -x "$AWG/amneziawg-go" ] && [ -x "$AWG/awg" ] && echo yes)" "yes"
        for binary in amneziawg-go awg; do
            expected=$(tar -xzOf "$ROOT/awg-clean.tar.gz" "$binary" | sha256sum | awk '{print $1}')
            actual=$(sha256sum "$AWG/$binary" 2>/dev/null | awk '{print $1}')
            check "awg: $binary payload unchanged" "$actual" "$expected"
        done
        check "awg: the panel sees it done" "$(sed -n 's/^state //p' "$ROOT/awg-install-status")" "done"
        check "awg: installed ip-full" "$(has "$ROOT/opkg.log" '^opkg install ip-full$')" "1"
        check "awg: agent untouched" "$(cat "$(f /opt/var/run/nuxk.running.env)")" "keep"
        check "awg: USQUE untouched" "$(sha256sum "$(f /opt/etc/init.d/S51usque)")" "$usque_before"
        check "awg: routing config untouched" "$(sha256sum "$(f /opt/etc/nuxk/nuxk.conf)")" "$conf_before"
        check "awg: global paths untouched" "$([ ! -e "$(f /opt/bin/awg)" ] && [ ! -e "$(f /opt/bin/amneziawg-go)" ] && echo yes)" "yes"
        NUXK_BASE_URL=file:///nonexistent lite awg --yes || { cat "$ROOT/out"; check "awg repeat offline" failed installed; }
        check "awg: repeat leaves dependency install alone" "$(has "$ROOT/opkg.log" '^opkg install ip-full$')" "1"
    fi
fi

check "legacy install: releases without WARPSCOUT still work" "$(agent)/$(scout_version)" "0.3.4/absent"
release 0.3.4 '' 0.16.0
lite scout --yes || { cat "$ROOT/out"; exit 1; }
release 0.3.5 '' 0.16.1
printf 'tampered' >>"$REL/$SCOUT_ASSET"
nuxk update --yes && check "scout update: wrong hash refused" "exit 0" "exit 1"
check "scout update: identifies the checksum mismatch" "$(has "$ROOT/out" 'хеш warpscout-x86_64 не совпал')" "1"
check "scout update: wrong hash leaves Horizon intact" "$(agent)/$(scout_version)" "0.3.4/0.16.0"
release 0.3.5 '' 0.16.1
printf '#!/bin/sh\necho 0.16.1\nexit 1\n' >"$REL/$SCOUT_ASSET"
resign
nuxk update --yes && check "scout update: nonfunctional binary refused" "exit 0" "exit 1"
check "scout update: identifies activation preflight failure" "$(has "$ROOT/out" 'WARPSCOUT не запускается')" "1"
check "scout update: preflight failure leaves Horizon intact" "$(agent)/$(scout_version)" "0.3.4/0.16.0"
rm -f "$SCOUT"
release 0.3.5 broken 0.16.1
nuxk update --yes && check "scout update: unhealthy agent refused" "exit 0" "exit 1"
check "scout update: rolls back to a release without WARPSCOUT" "$(agent)/$(scout_version)" "0.3.4/absent"
release 0.3.4 '' 0.16.1
lite --yes || { cat "$ROOT/out"; exit 1; }
check "scout reinstall: fills a missing bundled binary" "$(agent)/$(scout_version)" "0.3.4/0.16.1"
rm -f "$SCOUT"
cat >"$REL/$SCOUT_ASSET" <<'EOF'
#!/bin/sh
[ "$1" = version ] || exit 1
echo 0.16.1
EOF
resign
scout_init_before=$(sha256sum "$(f /opt/var/run/nuxk.running.env)")
NUXK_STATUS="$ROOT/scout-install-status" NUXK_TASK=scout lite scout --yes ||
    { cat "$ROOT/out"; check "scout install" failed installed; }
check "scout: verifies and installs the pinned binary" "$("$SCOUT" version)" "0.16.1"
check "scout: the panel sees it done" "$(sed -n 's/^state //p' "$ROOT/scout-install-status")" "done"
check "scout: agent untouched" "$(sha256sum "$(f /opt/var/run/nuxk.running.env)")" "$scout_init_before"
NUXK_BASE_URL=file:///nonexistent lite scout --yes ||
    { cat "$ROOT/out"; check "scout repeat offline" failed installed; }

if [ -f "$ROOT/awg-clean.tar.gz" ]; then
    bundle_release() {
        release "$1" '' 0.16.1
        cp "$ROOT/awg-clean.tar.gz" "$REL/$AWG_ASSET"
        resign
    }
    awg_version() {
        if [ -x "$AWG/amneziawg-go" ] && [ -x "$AWG/awg" ]; then cat "$AWG/.release"; else echo absent; fi
    }
    release 0.3.5 '' 0.16.1
    panel 0.3.4 || { cat "$ROOT/out"; exit 1; }
    check "historical update keeps installed AWG" "$(agent)/$(awg_version)" "0.3.5/0.3.4"

    # A missing bundle is repaired by update. The existing transport and profile stay in place.
    mv "$AWG" "$ROOT/awg-old"
    WARP_PROFILE=$(f /opt/etc/nuxk/warp-awg.conf)
    WARP_PLANE=$(f /opt/etc/nuxk/plane.json)
    printf 'local WARP profile\n' >"$WARP_PROFILE"
    printf '{"on_down":"direct","lists":[],"warp_transport":"usque"}\n' >"$WARP_PLANE"
    transport_before=$(sha256sum "$WARP_PROFILE" "$WARP_PLANE" "$(f /opt/etc/init.d/S51usque)" "$C")
    bundle_release 0.3.6
    printf 'corrupt' >>"$REL/$AWG_ASSET"
    panel 0.3.5 || { cat "$ROOT/out"; check "update: AWG hash failure isolated" failed continued; }
    check "update: missing AWG checksum failure leaves Horizon and Scout usable" "$(agent)/$(scout_version)/$(awg_version)" "0.3.6/0.16.1/absent"
    check "update: panel sees Horizon done and AWG retry available" "$(sed -n 's/^state //p' "$RUN")/$(has "$RUN" 'nuxk awg')" "done/1"
    cp "$ROOT/awg-clean.tar.gz" "$REL/$AWG_ASSET"
    lite awg --yes || { cat "$ROOT/out"; check "update: pinned AWG retry" failed installed; }
    check "update: AWG can be retried at installed release" "$(awg_version)" "0.3.6"
    check "update and repair keep transport and profile" "$(sha256sum "$WARP_PROFILE" "$WARP_PLANE" "$(f /opt/etc/init.d/S51usque)" "$C")" "$transport_before"

    mv "$AWG" "$ROOT/awg-repaired"
    bundle_release 0.3.7
    panel 0.3.6 || { cat "$ROOT/out"; check "update: automatic AWG" failed installed; }
    check "update: installs the missing AWG automatically" "$(agent)/$(awg_version)" "0.3.7/0.3.7"
    installed_awg=$(sha256sum "$AWG/amneziawg-go" "$AWG/awg" "$AWG/.release" 2>/dev/null || :)
    bundle_release 0.3.8
    rm "$SCOUT"
    printf 'corrupt' >>"$REL/$SCOUT_ASSET"
    panel 0.3.7 || { cat "$ROOT/out"; check "update: missing Scout hash failure isolated" failed continued; }
    check "update: missing Scout checksum failure leaves Horizon usable" "$(agent)/$(scout_version)" "0.3.8/absent"
    check "update: existing AWG stays byte-identical" "$(sha256sum "$AWG/amneziawg-go" "$AWG/awg" "$AWG/.release" 2>/dev/null || :)" "$installed_awg"
    check "update: panel sees Horizon done and Scout retry available" "$(sed -n 's/^state //p' "$RUN")/$(has "$RUN" 'nuxk scout')" "done/1"
    bundle_release 0.3.8
    lite scout --yes || { cat "$ROOT/out"; check "update: pinned Scout retry" failed installed; }
    check "update: Scout can be retried at installed release" "$(scout_version)" "0.16.1"

    (
        # Independent fresh router with no existing release verifier.
        NUXK_ROOT="$ROOT/fresh-router"
        SCOUT=$(f /opt/libexec/nuxk/warpscout)
        AWG=$(f /opt/libexec/nuxk/amneziawg)
        mkdir -p "$(f /dev/net)"
        ln -s /dev/null "$(f /dev/net/tun)"
        bundle_release 0.3.9
        NUXK_STATUS="$RUN" lite --yes || { cat "$ROOT/out"; exit 1; }
        [ "$(agent)/$(scout_version)/$(awg_version)" = "0.3.9/0.16.1/0.3.9" ] || exit 1
        for binary in amneziawg-go awg; do
            expected=$(tar -xzOf "$ROOT/awg-clean.tar.gz" "$binary" | sha256sum | awk '{print $1}')
            actual=$(sha256sum "$AWG/$binary" | awk '{print $1}')
            [ "$actual" = "$expected" ] || exit 1
        done
        [ "$(sed -n 's/^state //p' "$RUN")" = done ]
    ) && check "fresh install: both verified components ship by default" installed installed ||
        check "fresh install: both verified components ship by default" failed installed
fi

[ "$fail" = 0 ] && echo "all lite installer tests passed"
exit "$fail"
