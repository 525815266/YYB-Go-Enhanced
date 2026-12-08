#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
fixture=$(mktemp -d)
trap 'rm -rf -- "$fixture"' EXIT

# Run the launcher with its production data location remapped to the fixture.
mkdir -p "$fixture/module/bin" "$fixture/module/resource" "$fixture/data"
sed "s|^DATA_DIR=/data/adb/yyb-go$|DATA_DIR='$fixture/data'|" \
  "$root/packaging/magisk/service.sh" > "$fixture/module/service.sh"
cp "$root/packaging/magisk/config.conf.example" "$fixture/module/"

cat > "$fixture/module/bin/yyb-go" <<'EOF'
#!/usr/bin/env sh
printf '%s\n' "${YYB_PROTOCOL_TOKEN-unset}"
sleep 3
EOF
chmod +x "$fixture/module/bin/yyb-go"

printf 'YYB_PROTOCOL_TOKEN=magisk-fixture-token\r\n' > "$fixture/data/config.conf"
(
  unset YYB_PROTOCOL_TOKEN
  sh "$fixture/module/service.sh"
)
grep -Fxq 'magisk-fixture-token' "$fixture/data/yyb-go.log" || {
  echo 'Magisk launcher did not export the configured protocol token' >&2
  exit 1
}
