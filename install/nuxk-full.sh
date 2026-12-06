#!/bin/sh
# GP Horizon — full: the controller on a Raspberry Pi (or any 64-bit Linux
# with Docker) plus nuxk on the router.
#
#   curl -fsSLo nuxk-full.sh https://github.com/AtomAlex12/gp-horizon/releases/latest/download/nuxk-full.sh
#   sh nuxk-full.sh
#
#   sh nuxk-full.sh            install or update the controller, then (asks) the router
#   sh nuxk-full.sh router     install or update nuxk on the router, over SSH
#   sh nuxk-full.sh status     sh nuxk-full.sh uninstall [--purge]
#   nuxk-pi update             the newest release of the channel installed — a beta
#                              takes betas too — never an older one; the same as
#                              sh ~/nuxk/nuxk-full.sh update (a copy is kept there)
#
# The panel's «Обновить» leaves a request in ~/nuxk/update/inbox; a systemd
# unit (nuxk-update.path, installed once with sudo, with the nuxk-pi command)
# runs `nuxk-full.sh panel-update` for it — the controller never gets Docker
# itself. A new controller that doesn't answer is replaced by the old one.
#
# The controller is a prebuilt image from GitHub (ghcr.io), pulled by the
# digest the release lists — nothing is compiled here. The release's
# SHA256SUMS is checked against the GP Horizon release signature
# (ssh-keygen, the key below). The router gets nuxk-lite from the same
# release, checked against that SHA256SUMS, run on the router over SSH: its
# password goes to ssh only, never through this script.
#
# Options: --yes (defaults without questions), --no-router (skip the router).
# Env: NUXK_VERSION, NUXK_CHANNEL (stable|beta), NUXK_REPO, NUXK_DIR (default
#      ~/nuxk), NUXK_PORT (4200), NUXK_IMAGE (another image), NUXK_PULL=0 (a
#      local image: don't pull), NUXK_BASE_URL (a mirror of the release),
#      NUXK_API (GitHub's API), NO_COLOR.

VERSION="@VERSION@" # stamped by the release; unstamped = the latest release
REPO="${NUXK_REPO:-AtomAlex12/gp-horizon}"
DIR="${NUXK_DIR:-$HOME/nuxk}"
PORT="${NUXK_PORT:-4200}"
OLD_PROJECT="${NUXK_OLD_PROJECT:-nuxk-pi}" # deploy/pi (building from source, for development)

# The release key: the release workflow signs SHA256SUMS with it; nuxk-core
# carries the same (nuxk-core/internal/release/allowed_signers — a test
# checks they match). NUXK_SIGNERS: another allowed_signers file (tests).
RELEASE_KEY='release@nuxk-horizon namespaces="nuxk-release" ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOFUe/OQavfYPddqeudJtzQnJ5ndibBW9foQnKtSXo0P'

if [ -t 1 ] && [ -z "${NO_COLOR:-}" ]; then
    B=$(printf '\033[1m') D=$(printf '\033[2m') G=$(printf '\033[32m') Y=$(printf '\033[33m')
    E=$(printf '\033[31m') A=$(printf '\033[36m') N=$(printf '\033[0m')
else
    B="" D="" G="" Y="" E="" A="" N=""
fi
line() { printf '  %s────────────────────────────────────────────────────%s\n' "$D" "$N"; }
banner() {
    printf '\n  %s◆ GP Horizon%s  %sфул · %s%s\n' "$A$B" "$N" "$D" "$1" "$N"
    printf '    %sпанель на Raspberry Pi + агент на роутере Keenetic%s\n' "$D" "$N"
    line
}
section() { printf '\n  %s%s%s\n' "$B" "$1" "$N"; }
row() {
    case "$1" in
    ok) m="$G✓" ;; warn) m="$Y!" ;; bad) m="$E✗" ;; do) m="$A•" ;; *) m="$D·" ;;
    esac
    printf '    %s%s %s%s%s' "$m" "$N" "$B" "$2" "$N"
    [ -n "${3:-}" ] && printf '  %s%s%s' "$D" "$3" "$N"
    printf '\n'
}
ok() { printf '    %s✓%s %s\n' "$G" "$N" "$*"; }
warn() { printf '    %s!%s %s\n' "$Y" "$N" "$*"; }
note() { printf '    %s%s%s\n' "$D" "$*" "$N"; }
STEP=0 STEPS=0
step() {
    STEP=$((STEP + 1))
    printf '\n  %s▸%s %s%s%s  %s[%s/%s]%s\n' "$A" "$N" "$B" "$1" "$N" "$D" "$STEP" "$STEPS" "$N"
}
TMP=""
cleanup() { [ -n "$TMP" ] && rm -rf "$TMP"; }
trap cleanup EXIT INT TERM
die() {
    printf '\n  %s✗ %s%s\n' "$E" "$*" "$N" >&2
    report "${FAIL_STATE:-failed}" "$*"
    cleanup
    exit 1
}
# report STATE MESSAGE — progress for the panel, when it asked (NUXK_STATUS)
report() {
    [ -n "${NUXK_STATUS:-}" ] || return 0
    {
        echo "state $1"
        echo "from ${NUXK_FROM:-}"
        echo "to ${NUXK_TO:-$VERSION}"
        echo "pid $$"
        echo "started ${NUXK_STARTED:-}"
        echo "at $(date +%s)"
        echo "message $(echo "$2" | tr '\n' ' ')"
    } >"$NUXK_STATUS.tmp" 2>/dev/null && mv -f "$NUXK_STATUS.tmp" "$NUXK_STATUS"
}
YES=""
ask() { # ask QUESTION y|n
    if [ -n "$YES" ] || ! { [ -r /dev/tty ] && : </dev/tty; } 2>/dev/null; then
        [ "$2" = y ]
        return
    fi
    hint="[y/N]"
    [ "$2" = y ] && hint="[Y/n]"
    printf '\n  %s?%s %s %s%s%s ' "$A" "$N" "$1" "$D" "$hint" "$N"
    read -r ans </dev/tty || ans=""
    case "$ans" in
    [YyДд]*) return 0 ;;
    [NnНн]*) return 1 ;;
    *) [ "$2" = y ] ;;
    esac
}
# confirm QUESTION — an action asked for by name (uninstall): --yes confirms it
confirm() { [ -n "$YES" ] || ask "$1" n; }
input() { # input QUESTION DEFAULT → the answer on stdout
    if [ -n "$YES" ] || ! { [ -r /dev/tty ] && : </dev/tty; } 2>/dev/null; then
        echo "$2"
        return
    fi
    printf '  %s?%s %s %s[%s]%s ' "$A" "$N" "$1" "$D" "$2" "$N" >/dev/tty
    read -r v </dev/tty || v=""
    echo "${v:-$2}"
}
have() { command -v "$1" >/dev/null 2>&1; }

valid_ver() { echo "$1" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$'; }
# newer A B — A is a later version than B (a release after its pre-releases)
newer() {
    awk -v a="$1" -v b="$2" '
    function key(v,   i, n, p, c, x, s) {
        sub(/^v/, "", v); p = ""
        i = index(v, "-"); if (i) { p = substr(v, i + 1); v = substr(v, 1, i - 1) }
        split(v, c, "."); s = sprintf("%09d.%09d.%09d", c[1], c[2], c[3])
        if (p == "") return s "~"
        n = split(p, x, "."); s = s "-"
        for (i = 1; i <= n; i++) s = s (x[i] ~ /^[0-9]+$/ ? sprintf("0%09d", x[i]) : "1" x[i]) "."
        return s
    }
    BEGIN { exit !(key(a) > key(b)) }'
}
# installed_version — the controller's, from the image in its compose file
installed_version() {
    sed -n 's|^ *image: .*nuxk-horizon-controller:\([^@ ]*\).*|\1|p' "$DIR/docker-compose.yml" 2>/dev/null | head -n 1
}
# newest_release CHANNEL — NEWEST: the newest version GitHub lists for it,
# betas only on "beta" (the list: /releases/latest never shows a beta)
newest_release() {
    curl -fsSL --retry 2 --connect-timeout 15 -H 'Accept: application/vnd.github+json' \
        -o "$TMP/releases.json" "${NUXK_API:-https://api.github.com}/repos/$REPO/releases?per_page=30" 2>"$TMP/.curl" ||
        die "GitHub не ответил: $(tr '\n' ' ' <"$TMP/.curl")"
    best=""
    for t in $(tr ',{}' '\n\n\n' <"$TMP/releases.json" | awk -F'"' -v ch="$1" '
        $2 == "tag_name" { tag = $4 }
        $2 == "draft" { draft = ($3 ~ /true/) }
        $2 == "prerelease" { if (tag != "" && !draft && ($3 !~ /true/ || ch == "beta")) print tag; tag = "" }'); do
        t=${t#v}
        valid_ver "$t" || continue
        if [ -z "$best" ] || newer "$t" "$best"; then best=$t; fi
    done
    NEWEST=$best
}
# run CMD — its output indented and dimmed; its exit status
run() {
    : >"$TMP/.rc"
    { sh -c "$1" 2>&1 || echo "$?" >"$TMP/.rc"; } | while IFS= read -r l; do printf '      %s│ %s%s\n' "$D" "$l" "$N"; done
    [ ! -s "$TMP/.rc" ]
}

base_url() {
    if [ -n "${NUXK_BASE_URL:-}" ]; then
        echo "$NUXK_BASE_URL"
    elif [ -n "${NUXK_RELEASES:-}" ] && [ "$VERSION" != "@""VERSION@" ]; then
        echo "$NUXK_RELEASES/v$VERSION" # tests: releases laid out like GitHub's
    elif [ "$VERSION" = "@""VERSION@" ]; then
        echo "https://github.com/$REPO/releases/latest/download"
    else
        echo "https://github.com/$REPO/releases/download/v$VERSION"
    fi
}
get() { # get URL FILE
    curl -fsSL --retry 2 --connect-timeout 15 -o "$2" "$1" 2>"$TMP/.curl" ||
        die "не скачался $1: $(tr '\n' ' ' <"$TMP/.curl")"
}

sum_of() { awk -v f="$1" '$2 == f || $2 == "*" f { print $1 }' "$TMP/SHA256SUMS"; }

# fetch NAME — a release file into $TMP, checked against the signed SHA256SUMS
fetch() {
    get "$BASE/$1" "$TMP/$1"
    want=$(sum_of "$1")
    [ -n "$want" ] || die "$1 нет в SHA256SUMS релиза"
    [ "$(sha256sum "$TMP/$1" | cut -d' ' -f1)" = "$want" ] || die "хеш $1 не совпал с SHA256SUMS — файл не тот, что в релизе; ставить не буду"
}

# verify_sums — SHA256SUMS carries the GP Horizon release signature: checked
# with ssh-keygen (OpenSSH 8.1+) against RELEASE_KEY
SIG_NOTE=""
verify_sums() {
    v=$(ssh -V 2>&1 | sed -n 's/^OpenSSH_\([0-9]*\)\.\([0-9]*\).*/\1 \2/p')
    if ! have ssh-keygen || [ -z "$v" ] || [ "$(echo "$v" | awk '{ print ($1 * 100 + $2 >= 801) }')" != 1 ]; then
        SIG_NOTE="нет ssh-keygen из OpenSSH 8.1+ — подпись релиза не проверена, только хеши (sudo apt install -y openssh-client)"
        return 0
    fi
    curl -fsSL --retry 2 --connect-timeout 15 -o "$TMP/SHA256SUMS.sig" "$BASE/SHA256SUMS.sig" 2>/dev/null ||
        die "у релиза нет подписи (SHA256SUMS.sig) — ставить не буду"
    if [ -n "${NUXK_SIGNERS:-}" ]; then cp "$NUXK_SIGNERS" "$TMP/allowed_signers"; else printf '%s\n' "$RELEASE_KEY" >"$TMP/allowed_signers"; fi
    ssh-keygen -Y verify -f "$TMP/allowed_signers" -I release@nuxk-horizon -n nuxk-release \
        -s "$TMP/SHA256SUMS.sig" <"$TMP/SHA256SUMS" >"$TMP/.sig" 2>&1 ||
        die "SHA256SUMS релиза не подписан ключом GP Horizon — файлы не от проекта; ставить не буду ($(tr '\n' ' ' <"$TMP/.sig"))"
    SIG_NOTE="подпись релиза ✓ $(sed -n 's/.* key \(SHA256:[^ ]*\).*/\1/p' "$TMP/.sig")"
}

# release_version — the release's version from its BUILD (checked, so the
# signed one), and the controller image's digest it lists
IMAGE_DIGEST=""
release_version() {
    fetch BUILD
    rel=$(sed -n 's/^version //p' "$TMP/BUILD")
    [ -n "$rel" ] || die "не понял версию релиза"
    if [ "$VERSION" = "@""VERSION@" ]; then
        VERSION=$rel
    elif [ "$VERSION" != "$rel" ]; then
        die "в релизе $VERSION лежит версия $rel — не тот релиз; ставить не буду"
    fi
    if [ -n "$(sum_of controller-image)" ]; then
        fetch controller-image
        IMAGE_DIGEST=$(tr -d ' \r\n' <"$TMP/controller-image")
        case "$IMAGE_DIGEST" in sha256:*) ;; *) die "controller-image релиза — не отпечаток образа" ;; esac
    fi
}

# --- the host ------------------------------------------------------------------------

DOCKER=""
check_host() {
    section "Этот компьютер"
    case "$(uname -m)" in
    aarch64 | arm64) row ok "Архитектура" "$(uname -m)" ;;
    x86_64 | amd64) row ok "Архитектура" "$(uname -m)" ;;
    *) row bad "Архитектура" "$(uname -m) — нужен 64-битный Linux (Raspberry Pi 4/5 с 64-bit OS или x86_64)"; die "не тот компьютер" ;;
    esac
    have docker || {
        row bad "Docker" "не установлен"
        note "Raspberry Pi OS / Debian:  curl -fsSL https://get.docker.com | sh  и  sudo usermod -aG docker \$USER, затем перелогиньтесь"
        die "нужен Docker"
    }
    if docker info >/dev/null 2>&1; then
        DOCKER="docker"
    elif have sudo && sudo -n docker info >/dev/null 2>&1; then
        DOCKER="sudo docker"
    else
        row bad "Docker" "нет доступа у пользователя $(id -un)"
        note "sudo usermod -aG docker $(id -un), затем перелогиньтесь (или запустите через sudo)"
        die "нет доступа к Docker"
    fi
    $DOCKER compose version >/dev/null 2>&1 || die "нет docker compose v2: sudo apt install -y docker-compose-plugin"
    row ok "Docker" "$($DOCKER version --format '{{.Server.Version}}' 2>/dev/null) · compose $($DOCKER compose version --short 2>/dev/null)"
    IP=$(ip -4 route get 1.1.1.1 2>/dev/null | sed -n 's/.* src \([0-9.]*\).*/\1/p')
    [ -n "$IP" ] || IP=$(hostname -I 2>/dev/null | awk '{ print $1 }')
    row ok "Адрес" "${IP:-?}"
}

# the image: by tag and by the digest the signed release lists — Docker
# refuses anything else under that tag
image() { echo "${NUXK_IMAGE:-ghcr.io/$(echo "$REPO" | cut -d/ -f1 | tr 'A-Z' 'a-z')/nuxk-horizon-controller:$VERSION${IMAGE_DIGEST:+@$IMAGE_DIGEST}}"; }

# keep_self — this script into $DIR: `sh ~/nuxk/nuxk-full.sh update` later
keep_self() {
    case "$0" in */nuxk-full.sh | nuxk-full.sh) ;; *) return 0 ;; esac
    [ -f "$0" ] && [ "$0" != "$DIR/nuxk-full.sh" ] && cp -f "$0" "$DIR/nuxk-full.sh" 2>/dev/null
    return 0
}

# self_update — `update`: the release's own script, once its SHA256SUMS
# signature and its hash check out here, installs that release. Which one:
# NUXK_VERSION, or the newest of the channel installed (a beta: betas too),
# and only if it's newer than what runs.
self_update() {
    INSTALLED=$(installed_version)
    if [ -n "${NUXK_VERSION:-}" ]; then
        VERSION=${NUXK_VERSION#v}
    elif [ -n "${NUXK_BASE_URL:-}" ]; then
        VERSION="@""VERSION@" # a mirror: its own latest
    else
        ch=${NUXK_CHANNEL:-}
        [ -n "$ch" ] || case "$INSTALLED" in *-*) ch=beta ;; *) ch=stable ;; esac
        newest_release "$ch"
        VERSION=$NEWEST
        [ -n "$VERSION" ] || die "на GitHub нет релизов GP Horizon (канал $ch)"
        if [ -n "$INSTALLED" ] && ! newer "$VERSION" "$INSTALLED"; then
            banner "$INSTALLED"
            ok "контроллер $INSTALLED — новее нет (последний $([ "$ch" = beta ] && echo 'с бетами' || echo 'релиз'): $VERSION)"
            note "переставить ту же версию: NUXK_VERSION=$INSTALLED nuxk-pi update · роутер: nuxk-pi router"
            report done "контроллер $INSTALLED — новее нет"
            exit 0
        fi
    fi
    BASE=$(base_url)
    get "$BASE/SHA256SUMS" "$TMP/SHA256SUMS"
    verify_sums
    fetch nuxk-full.sh
    NUXK_SELF_UPDATED=1 exec sh "$TMP/nuxk-full.sh" install ${YES:+--yes} ${NO_ROUTER:+--no-router}
}

# panel_update — the panel's «Обновить»: the version in the request, only a
# newer one, then `update` as from the command line, reporting into
# update/status for the panel, the output into update/update.log
panel_update() {
    req="$DIR/update/inbox/request"
    [ -f "$req" ] || exit 0
    want=$(sed -n 's/^version //p' "$req" | head -n 1)
    rm -f "$req"
    exec >"$DIR/update/update.log" 2>&1
    NUXK_STATUS="$DIR/update/status" NUXK_STARTED=$(date +%s) NUXK_FROM=$(installed_version) NUXK_TO=$want
    export NUXK_STATUS NUXK_STARTED NUXK_FROM NUXK_TO
    valid_ver "$want" || die "панель попросила «$want» — это не версия"
    [ -z "$NUXK_FROM" ] || newer "$want" "$NUXK_FROM" || die "панель попросила $want, а стоит $NUXK_FROM — ставлю только новее"
    report running "Скачиваю и проверяю файлы $want"
    YES=1 NO_ROUTER=1
    NUXK_VERSION=$want
    export NUXK_VERSION
    self_update
}

# ensure_helper — the panel's «Обновить» needs a hand here: a systemd unit
# that runs `nuxk-full.sh panel-update` when a request lands in update/inbox,
# and the nuxk-pi command. Installed once, with sudo; without it the panel
# shows the command instead of the button.
ensure_helper() {
    [ -z "${NUXK_STATUS:-}" ] || return 0 # the helper is what runs this
    [ "${NUXK_HELPER:-1}" != 0 ] || return 0 # tests
    if [ ! -d /run/systemd/system ]; then
        note "здесь нет systemd — кнопки обновления контроллера в панели не будет: sh $DIR/nuxk-full.sh update"
        return 0
    fi
    me=$(id -un)
    # their text is compared with what's installed, byte for byte: it keeps the
    # old name (nuxk Horizon) — a change would ask for sudo again on every Pi
    cat >"$TMP/nuxk-update.path" <<EOF
[Unit]
Description=nuxk Horizon: update requests from the panel

[Path]
PathExists=$DIR/update/inbox/request

[Install]
WantedBy=multi-user.target
EOF
    cat >"$TMP/nuxk-update.service" <<EOF
[Unit]
Description=nuxk Horizon: update the controller, as the panel asked

[Service]
Type=oneshot
User=$me
Environment=HOME=$HOME NUXK_DIR=$DIR NUXK_PORT=$PORT
ExecStart=/bin/sh $DIR/nuxk-full.sh panel-update
EOF
    printf '#!/bin/sh\n# nuxk Horizon on this computer: nuxk-pi update | router | status | uninstall\nexec sh "%s/nuxk-full.sh" "$@"\n' "$DIR" >"$TMP/nuxk-pi"
    if cmp -s "$TMP/nuxk-update.path" /etc/systemd/system/nuxk-update.path &&
        cmp -s "$TMP/nuxk-update.service" /etc/systemd/system/nuxk-update.service &&
        cmp -s "$TMP/nuxk-pi" /usr/local/bin/nuxk-pi; then
        echo "$VERSION" >"$DIR/update/helper"
        return 0
    fi
    if ! have sudo || { ! sudo -n true 2>/dev/null && ! { [ -r /dev/tty ] && : </dev/tty; } 2>/dev/null; }; then
        note "кнопка обновления контроллера в панели появится после: nuxk-full.sh update из терминала (нужен sudo)"
        return 0
    fi
    ask "Поставить помощник обновления (кнопка «Обновить» в панели) и команду nuxk-pi? Нужен sudo — один раз." y || {
        note "без него контроллер обновляется командой: sh $DIR/nuxk-full.sh update"
        return 0
    }
    if sudo cp "$TMP/nuxk-update.path" "$TMP/nuxk-update.service" /etc/systemd/system/ &&
        sudo chmod 644 /etc/systemd/system/nuxk-update.path /etc/systemd/system/nuxk-update.service &&
        sudo cp "$TMP/nuxk-pi" /usr/local/bin/nuxk-pi && sudo chmod 755 /usr/local/bin/nuxk-pi &&
        sudo systemctl daemon-reload && sudo systemctl enable --now nuxk-update.path >/dev/null 2>&1; then
        echo "$VERSION" >"$DIR/update/helper"
        ok "помощник обновления (nuxk-update.path) и команда nuxk-pi"
    else
        warn "помощник обновления не поставился — контроллер обновляется командой: sh $DIR/nuxk-full.sh update"
    fi
}

# drop_helper — uninstall: the unit and the command go too
drop_helper() {
    [ -f /etc/systemd/system/nuxk-update.path ] || [ -f /usr/local/bin/nuxk-pi ] || return 0
    have sudo || return 0
    sudo systemctl disable --now nuxk-update.path >/dev/null 2>&1
    sudo rm -f /etc/systemd/system/nuxk-update.path /etc/systemd/system/nuxk-update.service /usr/local/bin/nuxk-pi &&
        sudo systemctl daemon-reload && ok "помощник обновления и команда nuxk-pi удалены"
}

# --- the controller ------------------------------------------------------------------

write_compose() { # write_compose VOLUME-KEY
    mkdir -p "$DIR" || die "не создать $DIR"
    # the panel's update requests: the controller (nobody) writes, the helper reads
    mkdir -p "$DIR/update/inbox" && chmod 755 "$DIR/update" && chmod 777 "$DIR/update/inbox" ||
        die "не создать $DIR/update"
    if [ "$1" = old ]; then
        vol="  controller-data:
    external: true
    name: ${OLD_PROJECT}_controller-data"
    else
        vol="  controller-data: {}"
    fi
    cat >"$DIR/docker-compose.yml" <<EOF
# GP Horizon — full, written by nuxk-full.sh $VERSION. Re-run it to update;
# edits here are overwritten then.
name: nuxk
services:
  controller:
    image: $(image)
    container_name: nuxk-controller
    ports: ["$PORT:4200"]
    volumes:
      - controller-data:/var/lib/nuxk-controller
      - ./update:/var/lib/nuxk-update   # the panel's «Обновить» (nuxk-update.path)
    read_only: true
    tmpfs: [/run, /tmp]
    init: true   # reaps what plugins leave behind
    # supervise hands out less: the web/API runs as nobody with no rights, a
    # plugin gets only the ones in its plugin.json, inside this container
    cap_drop: [ALL]
    cap_add: [CHOWN, DAC_OVERRIDE, FOWNER, SETUID, SETGID, SETPCAP, KILL, NET_ADMIN, NET_RAW]
    security_opt: ["no-new-privileges:true"]
    restart: unless-stopped
volumes:
$vol
EOF
}

do_controller() {
    C="$DIR/docker-compose.yml"
    if [ -e "$C" ] && [ ! -w "$C" ]; then
        die "нет прав на запись в $C (пользователь $(id -un))"
    fi
    uses_old=""
    [ -f "$C" ] && grep -q "name: ${OLD_PROJECT}_controller-data" "$C" && uses_old=1
    old=$($DOCKER ps -a --filter "label=com.docker.compose.project=$OLD_PROJECT" --filter "label=com.docker.compose.service=controller" --format '{{.Names}}' 2>/dev/null | head -n 1)
    if [ -n "$old" ]; then
        warn "здесь уже работает контроллер из deploy/pi ($old) — сборка из исходников для разработки"
        if ask "Перенести его настройки (пароль admin, роутер, плагины) в эту установку и остановить старый?" y; then
            uses_old=1
            $DOCKER stop "$old" >/dev/null && $DOCKER rm "$old" >/dev/null || die "не остановился $old"
            ok "$old остановлен, его данные — том ${OLD_PROJECT}_controller-data — переходят сюда"
            note "остальное из deploy/pi не тронуто; не нужно — docker compose -f ~/nuxk-horizon/deploy/pi/docker-compose.yml down"
        else
            die "порт $PORT занят старым контроллером — остановите его или выберите NUXK_PORT"
        fi
    fi
    busy=$($DOCKER ps --format '{{.Names}} {{.Ports}}' | grep -E ":$PORT->" | grep -v '^nuxk-controller ' || true)
    [ -z "$busy" ] || die "порт $PORT занят: $busy (другой порт: NUXK_PORT=4201 sh nuxk-full.sh)"

    step "Контроллер $VERSION"
    report running "Скачиваю образ контроллера $VERSION"
    rm -f "$C.prev" || die "не удалось обновить резервную копию $C.prev"
    if [ -f "$C" ]; then
        cp -f "$C" "$C.prev" || die "не удалось сохранить резервную копию $C.prev"
    fi
    write_compose "${uses_old:+old}" || die "не удалось записать $C"
    note "$C · образ $(image)"
    if [ "${NUXK_PULL:-1}" != 0 ]; then
        run "$DOCKER compose -f '$C' pull" ||
            die "образ не скачался — если репозиторий ещё приватный, сначала: docker login ghcr.io"
    fi
    report running "Перезапускаю контроллер"
    run "$DOCKER compose -f '$C' up -d" || die "контейнер не запустился — вывод выше"
    if answers; then
        ok "панель отвечает на :$PORT"
        return 0
    fi
    run "$DOCKER logs --tail 20 nuxk-controller"
    # the one before it, if there was one: back, by its compose file
    if [ -f "$C.prev" ] && ! cmp -s "$C.prev" "$C"; then
        warn "контроллер $VERSION не ответил за $HEALTH_WAIT секунд — возвращаю прежний"
        cp -f "$C.prev" "$C"
        if run "$DOCKER compose -f '$C' up -d" && answers; then
            FAIL_STATE=rolled_back
            die "контроллер $VERSION не ответил — работает прежний $(installed_version); строки журнала выше"
        fi
        die "контроллер $VERSION не ответил, и прежний тоже — строки журнала выше"
    fi
    die "контроллер не ответил за $HEALTH_WAIT секунд — строки его журнала выше"
}

# answers — the controller on PORT says it's up, within HEALTH_WAIT seconds
HEALTH_WAIT=${NUXK_HEALTH_WAIT:-60}
answers() {
    i=0
    while [ "$i" -lt "$HEALTH_WAIT" ]; do
        curl -fsS -m 2 "http://127.0.0.1:$PORT/ctl/v1/healthz" >/dev/null 2>&1 && return 0
        sleep 1
        i=$((i + 1))
    done
    return 1
}

# --- the router ------------------------------------------------------------------------

do_router() {
    step "nuxk на роутере"
    have ssh || die "нет ssh-клиента: sudo apt install -y openssh-client"
    gw=$(ip -4 route show default 2>/dev/null | awk '{ print $3; exit }')
    host=$(input "Адрес роутера" "${gw:-192.168.1.1}")
    port=$(input "Порт SSH Entware (обычно 22 или 222)" "22")
    want=$(awk '$2 == "nuxk-lite.sh" || $2 == "*nuxk-lite.sh" { print $1 }' "$TMP/SHA256SUMS")
    [ -n "$want" ] || die "в релизе нет nuxk-lite.sh"
    note "ssh root@$host -p $port — пароль Entware вводится в ssh, этот скрипт его не видит"
    # on the router: curl, the lite script from this very release, its hash,
    # then the script itself — interactive, so its questions reach you
    ssh -t -p "$port" -o StrictHostKeyChecking=accept-new "root@$host" \
        "opkg update >/dev/null 2>&1; opkg install curl ca-certificates >/dev/null 2>&1; mkdir -p /opt/tmp &&
         curl -fsSLo /opt/tmp/nuxk-lite.sh '$BASE/nuxk-lite.sh' &&
         [ \"\$(sha256sum /opt/tmp/nuxk-lite.sh | cut -d' ' -f1)\" = '$want' ] || { echo 'nuxk-lite.sh: хеш не совпал'; exit 1; };
         sh /opt/tmp/nuxk-lite.sh; rc=\$?; rm -f /opt/tmp/nuxk-lite.sh; exit \$rc" ||
        die "установка на роутере не завершилась — вывод выше; повторить: sh nuxk-full.sh router"
    ROUTER=$host
}

finish() {
    printf '\n'
    line
    printf '  %s✓ GP Horizon %s%s\n' "$G$B" "$VERSION" "$N"
    printf '    %sПанель%s   http://%s:%s\n' "$B" "$N" "${IP:-<адрес Pi>}" "$PORT"
    printf '    %sДальше%s   мастер в панели: пароль admin → роутер%s (root и пароль Entware)\n' "$B" "$N" "${ROUTER:+ $ROUTER}"
    if [ -x /usr/local/bin/nuxk-pi ]; then
        printf '    %sКоманды%s  nuxk-pi update · router · status · uninstall\n' "$B" "$N"
        note "Обновление: кнопкой в панели («Система» → «Обновления» → «Обновить всё») или nuxk-pi update."
    else
        printf '    %sКоманды%s  sh %s/nuxk-full.sh update · router · status · uninstall\n' "$B" "$N" "$DIR"
        note "Обновление: sh $DIR/nuxk-full.sh update — новый образ контроллера, затем (спросит) роутер."
    fi
    note "Роутер обновляется и сам: кнопкой в панели («Система» → «Обновления») или nuxk update по SSH."
    printf '\n'
    report done "контроллер $VERSION работает"
}

# --- modes -----------------------------------------------------------------------------

MODE=install PURGE="" NO_ROUTER=""
for a in "$@"; do
    case "$a" in
    --yes | -y) YES=1 ;;
    --purge) PURGE=1 ;;
    --no-router) NO_ROUTER=1 ;;
    install | update | router | status | uninstall | panel-update) MODE=$a ;;
    -h | --help)
        awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0" 2>/dev/null
        exit 0
        ;;
    *) die "не понимаю «$a»: nuxk-pi [install|update|router|status|uninstall] [--yes]" ;;
    esac
done

have curl || die "нет curl: sudo apt install -y curl"
TMP=$(mktemp -d 2>/dev/null) || die "не создать временный каталог"
[ "$MODE" = panel-update ] && panel_update
[ "$MODE" = update ] && [ -z "${NUXK_SELF_UPDATED:-}" ] && self_update
[ -n "${NUXK_VERSION:-}" ] && VERSION=${NUXK_VERSION#v}
BASE=$(base_url)
if [ "$MODE" = install ] || [ "$MODE" = router ]; then
    get "$BASE/SHA256SUMS" "$TMP/SHA256SUMS"
    verify_sums
    release_version
fi
[ "$VERSION" = "@""VERSION@" ] && VERSION="последняя"
banner "$VERSION"
[ -n "$SIG_NOTE" ] && note "$SIG_NOTE"

case "$MODE" in
install)
    check_host
    STEPS=2
    do_controller
    keep_self
    ensure_helper
    if [ -z "$NO_ROUTER" ] && ask "Поставить или обновить nuxk на роутере сейчас (по SSH)?" y; then
        do_router
    else
        note "позже: sh nuxk-full.sh router — или на роутере: nuxk update"
    fi
    finish
    ;;
router)
    check_host
    STEPS=1
    do_router
    finish
    ;;
status)
    check_host
    section "nuxk"
    if $DOCKER ps --format '{{.Names}}' | grep -qx nuxk-controller; then
        row ok "Контроллер" "$($DOCKER inspect --format '{{.Config.Image}}' nuxk-controller) · http://${IP:-?}:$PORT"
    else
        row warn "Контроллер" "не запущен: sh nuxk-full.sh"
    fi
    printf '\n'
    ;;
uninstall)
    check_host
    [ -f "$DIR/docker-compose.yml" ] || die "в $DIR нет установки"
    confirm "Удалить контроллер${PURGE:+ вместе с его данными (пароль, роутер, плагины)}? На роутере nuxk останется (удаление там: nuxk uninstall)." || die "отменено"
    ext=$(sed -n 's/^    name: \(.*_controller-data\)$/\1/p' "$DIR/docker-compose.yml")
    run "$DOCKER compose -f '$DIR/docker-compose.yml' down ${PURGE:+-v}" || die "не удалось остановить — вывод выше"
    drop_helper
    [ -n "$PURGE" ] && rm -rf "$DIR"
    if [ -n "$PURGE" ] && [ -n "$ext" ]; then
        ok "контроллер удалён; его данные — перенесённый том $ext — оставлены: docker volume rm $ext"
    else
        ok "контроллер удалён${PURGE:+ с данными}"
    fi
    ;;
esac
