#!/bin/bash
# Führt jeden Test in einem eigenen Prozess aus, vier gleichzeitig.
# Nicht t.Parallel() verwenden: Startet ein Prozess, der das Laufwerk selbst
# bedient, ein Kind, während Dateien darauf offen sind, blockiert er sich.
# Aufruf: ./test.sh [Muster]     RACE= ./test.sh  ohne Race-Erkennung
set -u
cd "$(dirname "$0")" || exit 1
tmp=$(mktemp -d) && trap 'rm -rf "$tmp"' EXIT
go vet ./... && go test ${RACE--race} -c -o "$tmp/t" . || exit 1
"$tmp/t" -test.list "${1:-.}" | grep ^Test > "$tmp/list"
export tmp
xargs -P 4 -I{} bash -c 'if timeout -k 5 60 "$tmp/t" -test.run "^{}\$" -test.timeout 50s > "$tmp/{}.log" 2>&1; then echo "ok    {}"; else echo "FEHLER {}"; grep -vE "^20[0-9]{2}/" "$tmp/{}.log" | head -30; fi' < "$tmp/list" | tee "$tmp/out"
n=$(grep -c "^ok" "$tmp/out"); all=$(wc -l < "$tmp/list")
echo "$n von $all bestanden"; [ "$n" = "$all" ] && [ "$all" -gt 0 ]
