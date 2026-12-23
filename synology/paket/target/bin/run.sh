#!/bin/sh
# Wartet auf das Volume mit dem Cache und wird dann selbst zu nas-layer.
cd "$1" || exit 1
DIR=$(pwd -P); echo $$ > nas-layer.pid
umask 077
say() { echo "$(date '+%Y/%m/%d %H:%M:%S') $1"; }
CACHE=$(grep -oE '"cache" *: *"[^"]*"' nas-layer.json | head -1 | sed 's/.*: *"\(.*\)"$/\1/')
TOP=$(dirname "$CACHE"); i=0
until [ -c /dev/fuse ] && [ -d "$TOP" ] && [ -w "$TOP" ]; do
  # Nie selbst anlegen: Fehlt nur das Volume, entstünde ein leerer Cache am falschen Ort.
  [ $((i % 300)) -eq 0 ] && say "warte auf $TOP (vorhanden und für das Paket beschreibbar?)"
  sleep 2; i=$((i+2))
done
grep -q " $DIR/mnt fuse" /proc/mounts && fusermount -uz mnt # Rest eines Absturzes
mkdir -p mnt
exec "$2/bin/nas-layer" -config nas-layer.json
