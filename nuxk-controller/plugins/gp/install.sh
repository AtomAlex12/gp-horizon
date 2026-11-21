#!/bin/sh
# nuxk plugin recipe: GP Plane core (balbomush/GP-plane, formerly
# GP-access-control-plane) + the zapret2 it drives.
#
#   install.sh <gp-tag|commit> <dest>     (run by `nuxk-controller supervise`)
#
# Everything is fetched on this device from the projects' own releases — nuxk
# ships none of their code. Runs as root without any capability: it can
# download and write <dest>, nothing else.
#   GP:       the pinned release source for supported API 2 versions; on a
#             legacy volume, other tags or full SHAs retain their archive path.
#             Python deps pinned by hash in requirements/a5-transport.lock.
#   zapret2:  the release tarball, every binary checked against its sha256sum.txt
set -eu
V="$1"
D="$2"
Z="${ZAPRET_REF:?ZAPRET_REF is not set}"
recipe_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
cd "$D"
D=$(pwd -P)
say() { printf '== %s\n' "$*"; }
get() { curl -fsSL --retry 3 --retry-delay 2 -o "$1" "$2"; }

say "GP $V"
state=state
state_mode=fresh
release_tag=
case "$V" in
    v0.5.0-alpha.4|8748e6c39248ddda5ee8ce7f32d3b5049f2432b8)
        release_tag=v0.5.0-alpha.4
        release_commit=8748e6c39248ddda5ee8ce7f32d3b5049f2432b8
        release_hash=78c089bd1071fab245ffef101113cf89454f877e72bb49cc2f95270724fd1f84
        ;;
    v0.5.0-alpha.5|0f05cf164d6ab9bcb25b330ccb56ae9988732f2f)
        release_tag=v0.5.0-alpha.5
        release_commit=0f05cf164d6ab9bcb25b330ccb56ae9988732f2f
        release_hash=4c3ab95bfe7b50a89ab2924495982e96a0dbcb9362bcedd4c46dc15bc03acf18
        ;;
esac

# The supervisor stages in <plugin>/versions/.<version>.* while Core is still
# running. No PLUGIN_DATA is supplied to the staged recipe.
plugin_dir="${D%/versions/*}"
if [ "$plugin_dir" != "$D" ] || [ -n "$release_tag" ]; then
    state_mode=$(python3 "$recipe_dir/check-state.py" "$plugin_dir" "$V")
fi

if [ -n "$release_tag" ]; then
    state=state-api2
    get gp.tar.gz "https://github.com/balbomush/GP-plane/releases/download/$release_tag/core-$release_commit.tar.gz"
    printf '%s  gp.tar.gz\n' "$release_hash" | sha256sum -c -
    strip=0
else
    ref="refs/tags/$V"
    if [ ${#V} -eq 40 ] && ! printf %s "$V" | grep -q '[^0-9a-f]'; then
        ref="$V"
    fi
    get gp.tar.gz "https://github.com/balbomush/GP-plane/archive/$ref.tar.gz"
    strip=1
fi
mkdir gp
tar -xzf gp.tar.gz -C gp --strip-components="$strip"
rm gp.tar.gz
[ -f gp/src/gp_control_plane/cli.py ] || { echo "в $V нет ядра GP (src/gp_control_plane)" >&2; exit 1; }
[ -f gp/scripts/gp-root-helper.sh ] || { echo "в $V нет scripts/gp-root-helper.sh" >&2; exit 1; }

say "Python-зависимости по хешам из lock-файла GP"
# the core's runtime lock by name: GP Plane's other locks (tests, builds) are not for this
lock=gp/requirements/a5-transport.lock
[ -f "$lock" ] || { echo "в $V нет requirements/a5-transport.lock — без хешей не ставлю" >&2; exit 1; }
python3 -m venv venv
venv/bin/pip install --no-cache-dir --disable-pip-version-check --require-hashes --only-binary=:all: -r "$lock"

say "zapret2 $Z"
get "zapret2-$Z.tar.gz" "https://github.com/bol-van/zapret2/releases/download/$Z/zapret2-$Z.tar.gz"
get sha256sum.txt "https://github.com/bol-van/zapret2/releases/download/$Z/sha256sum.txt"
tar -xzf "zapret2-$Z.tar.gz"
sha256sum --quiet -c sha256sum.txt
mv "zapret2-$Z" zapret2
rm -f "zapret2-$Z.tar.gz" sha256sum.txt
(cd zapret2 && ./install_bin.sh)
[ -x zapret2/nfq2/nfqws2 ] && [ -x zapret2/blockcheck2.sh ] || { echo "zapret2: нет nfqws2 или blockcheck2.sh для этой архитектуры" >&2; exit 1; }
zapret2/nfq2/nfqws2 --version 2>/dev/null | head -n 1 || true

install -m 0755 gp/scripts/gp-root-helper.sh gp-root-helper
if [ -n "$release_tag" ]; then
    # Stock executes its generated runner. The controller's /tmp is noexec.
    sed -i 's@mktemp -d /tmp/gp-api2-stock\.XXXXXX@mktemp -d "${TMPDIR:-/tmp}/gp-api2-stock.XXXXXX"@' gp-root-helper
    grep -Fq 'mktemp -d "${TMPDIR:-/tmp}/gp-api2-stock.XXXXXX"' gp-root-helper
fi

say "bin/run"
mkdir -p bin
cat >bin/run <<EOF
#!/bin/sh
# GP core, API only, on the plugin's loopback port. Started by the nuxk
# supervisor with PLUGIN_DIR / PLUGIN_DATA set and only the plugin's caps.
set -eu
D="\$PLUGIN_DIR"
state="\$PLUGIN_DATA/$state"
if [ "$state_mode" = reuse ] && [ ! -f "\$state/strategy-finder/state.sqlite3" ]; then
    echo "GP: отсутствует ожидаемая база \$state/strategy-finder/state.sqlite3" >&2
    exit 1
fi
if [ "$state" = state-api2 ] && [ ! -d "\$state" ]; then
    if [ "$state_mode" = legacy ] && [ ! -f "\$PLUGIN_DATA/state/strategy-finder/state.sqlite3" ]; then
        echo "GP: отсутствует база прежней установки \$PLUGIN_DATA/state/strategy-finder/state.sqlite3" >&2
        exit 1
    fi
    staging=\$(mktemp -d "\$PLUGIN_DATA/.state-api2.XXXXXX")
    trap 'rm -rf "\$staging"' 0
    if [ "$state_mode" != fresh ] && [ -d "\$PLUGIN_DATA/state" ]; then
        cp -a "\$PLUGIN_DATA/state/." "\$staging/"
    fi
    mv "\$staging" "\$state"
    trap - 0
fi
mkdir -p "\$state"
export GP_INSTALL_DIR="\$D/gp" GP_STATE_DIR="\$state" GP_INSTALL_WEB=off GP_INSTALLED_REF="$V" \\
  ZAPRET_DIR="\$D/zapret2" GP_ROOT_HELPER="\$D/gp-root-helper" GP_BLOCKCHECK2D="\$D/zapret2/blockcheck2.d" \\
  PYTHONPATH="\$D/gp/src" PATH="\$D/zapret2:\$D/zapret2/nfq2:\$D/venv/bin:/usr/sbin:/usr/bin:/sbin:/bin"
exec "\$D/venv/bin/python" -c 'import sys; from gp_control_plane.cli import main; sys.exit(main(sys.argv[1:]))' core --host 127.0.0.1 --port 8081
EOF
chmod 0755 bin/run
say "готово: GP $V, zapret2 $Z"
