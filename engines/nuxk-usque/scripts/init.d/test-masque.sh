#!/bin/sh
# Runs the init-script fragments with a dummy USQUE and no network commands.
set -eu
src=$(CDPATH= cd -- "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"
export work

cat >"$work/bin/start-stop-daemon" <<'EOF'
#!/bin/sh
while [ $# -gt 1 ]; do
    if [ "$1" = "-x" ]; then
        exec "$2"
    fi
    shift
done
exit 1
EOF
cat >"$work/bin/usque" <<'EOF'
#!/bin/sh
if [ "$2" = "--help" ]; then
    cat "$work/help"
    exit 0
fi
printf '%s\n' "$@" >"$work/argv"
EOF
chmod 700 "$work/bin/start-stop-daemon" "$work/bin/usque"
cat >"$work/help" <<'EOF'
  -P, --connect-port int
  -s, --sni-address string
      --http2
  -6, --ipv6
EOF
cat >"$work/usque.conf" <<'EOF'
IFACE=OpkgTun0
SNI=legacy.fixture.test
HTTP2_ENABLE=1
EOF

# Substitute only the environment of the installed script. Registration, the
# real daemon and TUN operations are observable stubs.
{
    cat "$src/entware-head"
    cat <<'EOF'
PATH="$work/bin:$PATH"
USQUE_BIN="$work/bin/usque"
CONFIG_FILE="$work/usque.conf"
SESSION_FILE="$work/session.conf"
MASQUE_PROFILE_FILE="$work/horizon-masque.json"
RUN_WRAPPER="$work/run-usque"
LOG_FILE="$work/log"
EOF
    cat "$src/_shared"
    cat <<'EOF'
fn_is_running() { return 1; }
fn_hooks_active() { return 1; }
fn_resolve_tun_interface_config() { return 0; }
fn_check_tun_interface() { return 0; }
fn_create_session_if_required() { touch "$work/legacy-registration"; }
fn_acquire_tun_inerface() { return 0; }
fn_setup_tun_interface() { return 0; }
fn_ensure_hooks() { return 0; }
fn_write_state() { return 0; }
EOF
    cat "$src/entware-tail"
} >"$work/S51usque"

helper() { sh "$work/S51usque" "$@"; }
fail() { echo "$1" >&2; exit 1; }
capability=$(helper masque-profile-capability)
[ "$capability" = "masque.profile 1" ] || fail "helper did not return the MASQUE capability"
cp "$work/help" "$work/help.full"
sed '/--http2/d' "$work/help.full" >"$work/help"
if helper masque-profile-capability >"$work/cap"; then
    fail "helper accepted a legacy binary without --http2"
fi
[ ! -s "$work/cap" ] || fail "legacy binary yielded capability output"
mv "$work/help.full" "$work/help"

check_argv() {
    expected="$work/expected-argv"
    cat >"$expected"
    diff -u "$expected" "$work/argv"
}
helper start
[ -f "$work/legacy-registration" ] || fail "legacy registration was skipped"
check_argv <<EOF
nativetun
--config
$work/session.conf
--interface-name
opkgtun0
--no-iproute2
-s
legacy.fixture.test
--http2
EOF
rm "$work/legacy-registration"

profile="$work/horizon-masque.json"
write_profile() {
    (umask 077; printf '{"horizon-masque-v1":"%s",\n"private_key":"test-only-key"}\n' "$1" >"$profile")
}
write_profile "case-quic quic.fixture.test 18443 quic 4"
helper start
[ ! -f "$work/legacy-registration" ] || fail "QUIC called legacy registration"
check_argv <<EOF
nativetun
--config
$profile
--interface-name
opkgtun0
--no-iproute2
-s
quic.fixture.test
-P
18443
EOF
write_profile "case-h2 h2.fixture.test 18444 http2 6"
helper start
[ ! -f "$work/legacy-registration" ] || fail "HTTP/2 called legacy registration"
check_argv <<EOF
nativetun
--config
$profile
--interface-name
opkgtun0
--no-iproute2
-s
h2.fixture.test
-P
18444
--http2
-6
EOF
if grep -q 'test-only-key' "$work/log"; then
    fail "private profile value reached daemon log"
fi
rm "$work/argv"
write_profile "case-unsafe example.test;touch 443 quic 4"
if helper start; then
    fail "invalid SNI reached the daemon"
fi
[ ! -e "$work/argv" ] || fail "daemon ran after invalid metadata"
write_profile "case-unsafe example.test 65536 quic 4"
if helper start; then
    fail "out-of-range port reached the daemon"
fi
write_profile "case-unsafe example.test 443 quic 4"
chmod 644 "$profile"
if helper start; then
    fail "nonprivate profile reached the daemon"
fi
mv "$profile" "$work/other"
chmod 600 "$work/other"
ln -s "$work/other" "$profile"
if helper start; then
    fail "symlink reached the daemon"
fi
[ ! -e "$work/argv" ] || fail "daemon ran after invalid profile"

echo "MASQUE helper tests passed"
