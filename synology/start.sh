#!/bin/sh
# Startet nas-layer, falls es nicht schon läuft. Für den DSM-Aufgabenplaner
# (Ausgelöste Aufgabe, Hochfahren) mit dem Benutzer, dem dieser Ordner gehört.
# Programm, nas-layer.json und Zugangsdaten liegen neben diesem Skript, der
# Cache darf auf einem anderen Volume liegen: Darauf wird gewartet. Kommt es
# nicht, wird nicht gestartet, sonst entstünde am falschen Ort ein leerer Cache.
cd "$(dirname "$0")" || exit 1
DIR=$(pwd -P)
WAIT=${WAIT:-1800} # Sekunden
say() { echo "$1"; echo "$(date '+%Y/%m/%d %H:%M:%S') $(id -un): $1" >> start.log; }
values() { grep -oE "\"$1\" *: *\"[^\"]*\"" nas-layer.json | sed 's/.*: *"\(.*\)"$/\1/'; }
running() { for p in $(pidof nas-layer); do [ "$(readlink "/proc/$p/cwd")" = "$DIR" ] && return 0; done; return 1; }
mounted() { # Leerzeichen stehen in /proc/mounts als \040
  case $1 in /*) k=$1;; *) k=$DIR/$1;; esac
  k=$(printf %s "$k" | sed 's/ /\\040/g')
  awk -v RS='\n' '$3 ~ /^fuse/ {print $2}' /proc/mounts | grep -qxF -- "$k"
}
ready() {
  [ -c /dev/fuse ] && [ -d "$(dirname "$CACHE")" ] || return 1
  values mount | while IFS= read -r m; do mounted "$m" || [ -d "$m" ] || exit 1; done
}

[ "$(id -u)" = "$(stat -c %u .)" ] || { say "Bitte als $(stat -c %U .) ausführen, nicht als $(id -un)"; exit 1; }
CACHE=$(values cache | head -1)
[ -n "$CACHE" ] || { say "In nas-layer.json fehlt cache"; exit 1; }
running && { say "läuft schon"; exit 0; }

i=0
until ready; do
  [ $i -eq 0 ] && say "warte auf den Ordner von $CACHE und die Laufwerksordner"
  [ $i -ge "$WAIT" ] && { say "NICHT gestartet: Ordner für Cache oder Laufwerk fehlt"; exit 1; }
  sleep 2; i=$((i+2))
done
running && { say "läuft schon"; exit 0; }

# Reste eines abgestürzten Laufs
values mount | while IFS= read -r m; do mounted "$m" && { fusermount -uz "$m"; sleep 1; }; done

echo "$(date '+%Y/%m/%d %H:%M:%S') Start durch start.sh" >> layer.log
setsid nohup ./nas-layer -config nas-layer.json >> layer.log 2>&1 < /dev/null &
i=0; while [ $i -lt 30 ]; do
  sleep 1; i=$((i+1))
  if running && values mount | { while IFS= read -r m; do mounted "$m" || exit 1; done; }; then
    # Dateiliste abgleichen und weiter auffüllen, falls die Quelle an ist. Weckt nicht.
    A=$(values listen | head -1)
    [ -n "$A" ] && curl -s -m 60 -o /dev/null -X POST "http://$A/sync"
    say "gestartet"; exit 0
  fi
done
say "Start fehlgeschlagen, siehe $DIR/layer.log"; exit 1
