#!/bin/sh
# Build fc-wake and run it as a systemd user service that starts with the
# machine (WSL needs user lingering on). Rerun after pulling changes.
set -eu
cd "$(dirname "$0")/../.."
lib="$HOME/.local/lib/firecontroller/wake"
config="$HOME/.config/firecontroller/wake/config.json"
mkdir -p "$lib" "$HOME/.config/systemd/user"
CGO_ENABLED=0 "${GO:-go}" build -trimpath -o "$lib/fc-wake.new" ./tools/wake
mv "$lib/fc-wake.new" "$lib/fc-wake"
"$lib/fc-wake" -config "$config" -check || echo "(some workers could not be read; see above)"

# codex is a Node script, so the service needs node on PATH too.
path="$HOME/.local/bin:/usr/local/bin:/usr/bin:/bin"
if node_bin=$(command -v node); then path="$(dirname "$node_bin"):$path"; fi

cat >"$HOME/.config/systemd/user/fc-wake.service" <<EOF
[Unit]
Description=FireController worker wake-ups
After=network-online.target

[Service]
Environment=PATH=$path
ExecStart=$lib/fc-wake -config $config
Restart=always
RestartSec=30

[Install]
WantedBy=default.target
EOF
systemctl --user daemon-reload
systemctl --user enable fc-wake.service
systemctl --user restart fc-wake.service
systemctl --user --no-pager status fc-wake.service | head -5
