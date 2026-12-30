#!/bin/sh
# Linux/amd64 real-process integration, independent of the original game repo.
set -eu
cd "$(dirname "$0")/.."
core_dir="$PWD"
export GOWORK=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64
# The official addon version is deliberately pinned; no latest or local replace.
addon_version=v0.1.0-alpha.1
root="$(mktemp -d)"
trap 'rm -rf -- "$root"' EXIT
mkdir -p "$root/build" "$root/dist/v1" "$root/dist/v2" "$root/dist/configured" "$root/dist/query" "$root/dist/query-next"
for cmd in core addon-install outbox-worker http-receiver; do
 go build -trimpath -o "$root/build/$cmd" "./cmd/$cmd"
done
for mode in crash delay describe startup-exit query-ignore-error typed-describe; do
 go build -trimpath -ldflags "-X main.mode=$mode" -o "$root/build/fault-$mode" ./integration/testaddon
done
build_combat() {
 version="$1"; damage="$2"; out="$3"
 if [ -n "${KAGOM_COMBAT_SOURCE:-}" ]; then
   # Explicit local source is useful during an SDK migration; still standalone.
   (cd "$KAGOM_COMBAT_SOURCE" && go build -trimpath -ldflags "-X main.version=$version -X main.damage=$damage" -o "$out" ./cmd/combat)
 else
   # go install @version resolves the independent public addon module.
   GOBIN="$root/build" go install -trimpath -ldflags "-X main.version=$version -X main.damage=$damage" "github.com/kagom-project/addon-combat/cmd/combat@$addon_version"
   mv "$root/build/combat" "$out"
 fi
}
build_combat 1.0.0 40 "$root/build/combat-v1"
build_combat 1.1.0 50 "$root/build/combat-v2"
manifest() {
 target="$1"; binary="$2"; version="$3"; protocol="$4"; capabilities="$5"
 cp "$binary" "$root/dist/$target/combat"
 checksum="$(sha256sum "$root/dist/$target/combat" | cut -d ' ' -f 1)"
 printf '{"addonId":"combat","version":"%s","protocolVersion":"%s","os":"linux","arch":"amd64","executable":"combat","sha256":"%s","actions":["combat.attack"],"capabilities":%s}\n' "$version" "$protocol" "$checksum" "$capabilities" > "$root/dist/$target/manifest.json"
}
manifest configured "$root/build/combat-v1" 1.0.0 1 '["stats.read","stats.adjust"]'
manifest query "$root/build/combat-v1" 1.0.0 2 '["stats.read","stats.adjust"]'
manifest query-next "$root/build/combat-v2" 1.1.0 2 '["stats.read","stats.adjust"]'
manifest v1 "$root/build/combat-v1" 1.0.0 1 '["stat.adjust:en","stat.adjust:hp"]'
manifest v2 "$root/build/combat-v2" 1.1.0 1 '["stat.adjust:en","stat.adjust:hp"]'
for name in v1 v2 query query-next; do
 (cd "$root/dist/$name" && zip -q -j "../combat-$name.zip" combat manifest.json)
done
cd "$core_dir"
POC_ARTIFACTS="$root/build" go test -count=1 ./integration ./internal/addonmanager
