#!/bin/bash
# Baut Pakete für das Synology-Paketzentrum (DSM 7), ohne sie zu veröffentlichen.
# Aufruf: synology/bauen.sh [Version-Baunummer]   Ergebnis: dist/*.spk
set -euo pipefail
cd "$(dirname "$0")/.."
V=${1:-0.1.0-0001}; [[ $V =~ ^[0-9]+(\.[0-9]+)*-[0-9]+$ ]] || { echo "Version wie 0.1.0-0001 angeben"; exit 1; }
mkdir -p dist
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
TAR=(tar --owner=0 --group=0 --numeric-owner --sort=name)
for A in amd64:x86_64 arm64:armv8; do
  go=${A%:*} syno=${A#*:} D=$T/$syno
  cp -r synology/paket "$D"; cp LICENSE "$D/LICENSE"
  CGO_ENABLED=0 GOOS=linux GOARCH=$go go build -trimpath -ldflags "-s -w" -o "$D/target/bin/nas-layer" .
  chmod 755 "$D"/scripts/* "$D"/target/bin/*
  size=$(du -sk "$D/target" | cut -f1)
  "${TAR[@]}" -czf "$D/package.tgz" -C "$D/target" .; rm -r "$D/target"
  cat > "$D/INFO" <<I
package="nas-layer"
version="$V"
os_min_ver="7.0-40000"
arch="$syno"
displayname="nas-layer"
description="Read cache in front of a NAS that is usually switched off. Films start immediately, the storage NAS wakes up only when needed."
description_ger="Lese-Cache vor einem meist ausgeschalteten NAS. Filme starten sofort, das große NAS wird nur bei Bedarf geweckt."
maintainer="SlrG"
maintainer_url="https://github.com/SlrG/nas-layer"
support_url="https://github.com/SlrG/nas-layer/issues"
thirdparty="yes"
startable="yes"
extractsize="$size"
checksum="$(md5sum "$D/package.tgz" | cut -d' ' -f1)"
I
  "${TAR[@]}" -cf "dist/nas-layer-$V-$syno.spk" -C "$D" INFO package.tgz scripts conf WIZARD_UIFILES LICENSE PACKAGE_ICON.PNG PACKAGE_ICON_256.PNG
done
ls -l dist
