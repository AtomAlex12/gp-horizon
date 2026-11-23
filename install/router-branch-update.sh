set -eu
umask 077
export PATH=/opt/sbin:/opt/bin:/opt/usr/sbin:/opt/usr/bin:/usr/sbin:/usr/bin:/sbin:/bin

die() { printf '%s\n' "$*" >&2; exit 1; }
bin=/opt/usr/bin/nuxk-core
svc=/opt/etc/init.d/S99nuxk-core
web=/opt/share/www/nuxk
lib=/opt/libexec/nuxk
usque=/opt/etc/init.d/S51usque
conf=/opt/etc/nuxk/nuxk.conf
test -x "$bin" && test -x "$svc" && test -d "$web" && test -r "$conf" ||
    die 'Сначала установите Horizon Lite штатным установщиком.'
[ "$(id -u)" = 0 ] || die 'Запустите из SSH Entware от root.'
patch_dir=$(CDPATH= cd -- "$(dirname "$0")" && pwd)
cd "$patch_dir"
sha256sum -c SHA256SUMS || die 'Контрольная сумма файлов не совпала.'
arch=$(opkg print-architecture | awk '$2!="all" && $2!="noarch" && $3+0>=p {p=$3+0; arch=$2} END {print arch}')
case "$arch" in
    aarch64*|arm64*) arch=aarch64 ;;
    mipsel*|mipsle*) arch=mipsel ;;
    mips64*) die "Эта архитектура не поддерживается: $arch" ;;
    mips*) arch=mips ;;
    x86_64*|amd64*) arch=x86_64 ;;
    *) die "Не удалось подобрать сборку для Entware: $arch" ;;
esac

listen=$(awk -F= '$1=="LISTEN" {v=$2} END {gsub(/["\047]/, "", v); print v}' "$conf")
host=${listen%:*}
port=${listen##*:}
case "$host" in ''|0.0.0.0|'[::]') host=127.0.0.1 ;; esac
url="http://$host:${port:-4141}/api/v1/healthz"
health() { curl --noproxy '*' -fsS -m 2 "$url" >/dev/null 2>&1; }
wait_health() {
    n=0
    until health; do
        n=$((n+1))
        [ "$n" -lt 25 ] || return 1
        sleep 1
    done
}
health || die 'Текущий агент не отвечает по адресу из nuxk.conf. Обновление отменено.'

chmod 755 "nuxk-core-$arch" "warpscout-$arch"
"./nuxk-core-$arch" -version
"./warpscout-$arch" --help >/dev/null 2>&1
sh -n warp-awg-device
sh -n S51usque

mkdir -p /opt/var "$lib"
lock=/opt/var/nuxk-branch-update.lock
mkdir "$lock" || die 'На роутере уже выполняется обновление этой сборки.'
trap 'rmdir "$lock"' EXIT
backup=$(mktemp -d /opt/var/nuxk-branch-backup.XXXXXX)
stage=$(mktemp -d /opt/share/www/.nuxk-branch.XXXXXX)
tar -xzf nuxk-web-lite.tar.gz -C "$stage"
test -f "$stage/index.html"
chmod 755 "$stage"
cp -p "$bin" "$backup/nuxk-core"
for file in "$lib/warp-awg-device" "$lib/warpscout" "$usque"; do
    if [ -f "$file" ]; then cp -p "$file" "$backup/${file##*/}"; fi
done
printf 'Резервная копия: %s\n' "$backup"

replace() {
    cp "$1" "$2.branch-new" &&
        chmod 755 "$2.branch-new" &&
        mv -f "$2.branch-new" "$2"
}
restore() {
    rc=$?
    trap - EXIT
    if [ "$rc" -ne 0 ]; then
        set +e
        printf 'Обновление не прошло, восстанавливаю прежний агент.\n' >&2
        "$svc" stop
        replace "$backup/nuxk-core" "$bin"
        for file in "$lib/warp-awg-device" "$lib/warpscout" "$usque"; do
            if [ -f "$backup/${file##*/}" ]; then
                replace "$backup/${file##*/}" "$file"
            else
                rm -f "$file"
            fi
        done
        if [ -d "$backup/web" ]; then
            if [ -d "$web" ]; then mv "$web" "$backup/web-failed"; fi
            mv "$backup/web" "$web"
        fi
        "$svc" start
        wait_health || printf 'Прежний агент не ответил. Проверьте журнал Horizon.\n' >&2
    fi
    rmdir "$lock"
    exit "$rc"
}
trap restore EXIT
"$svc" stop
sleep 1
replace "nuxk-core-$arch" "$bin"
replace warp-awg-device "$lib/warp-awg-device"
replace "warpscout-$arch" "$lib/warpscout"
if [ -f "$backup/S51usque" ]; then replace S51usque "$usque"; fi
mv "$web" "$backup/web"
mv "$stage" "$web"
"$svc" start
wait_health
"$bin" -version
