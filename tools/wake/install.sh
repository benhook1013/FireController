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

unit="$HOME/.config/systemd/user/fc-wake.service"
cat >"$unit.new" <<EOF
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
unit_changed=1
if cmp -s "$unit.new" "$unit"; then unit_changed=0; fi
mv "$unit.new" "$unit"

if systemctl --user show-environment >/dev/null 2>&1; then
  systemctl --user daemon-reload
  systemctl --user enable fc-wake.service
  systemctl --user restart fc-wake.service
  systemctl --user --no-pager status fc-wake.service | head -5
  exit 0
fi

# The user service manager is running but this shell cannot reach it: its
# control socket ($XDG_RUNTIME_DIR/systemd/private) was replaced by a dead
# socket file and there is no user D-Bus to fall back on. The manager still
# supervises the service, so stop the old helper and let Restart=always start
# the new binary. A changed unit file waits for a daemon-reload or WSL restart.
uid=$(id -u)
manager="/sys/fs/cgroup/user.slice/user-$uid.slice/user@$uid.service"
pids=""
for procs in "$manager"/app.slice/fc-wake.service/cgroup.procs "$manager"/fc-wake.service/cgroup.procs; do
  [ -r "$procs" ] || continue
  for pid in $(cat "$procs"); do
    exe=$(tr '\0' '\n' <"/proc/$pid/cmdline" 2>/dev/null | head -n 1 || true)
    if [ "$exe" = "$lib/fc-wake" ]; then pids="$pids $pid"; fi
  done
done
if [ -z "$pids" ]; then
  echo "fc-wake: cannot reach the user service manager and no fc-wake service is running; run: systemctl --user restart fc-wake.service" >&2
  exit 1
fi
kill -TERM $pids
echo "fc-wake: user service manager unreachable; stopped old helper (pid$pids), waiting for systemd to start the new binary"
waited=0
while :; do
  for procs in "$manager"/app.slice/fc-wake.service/cgroup.procs "$manager"/fc-wake.service/cgroup.procs; do
    [ -r "$procs" ] || continue
    for pid in $(cat "$procs"); do
      case " $pids " in *" $pid "*) continue ;; esac
      if [ "$(readlink "/proc/$pid/exe" 2>/dev/null || true)" = "$lib/fc-wake" ]; then
        echo "fc-wake: running the new binary as pid $pid"
        waited=-1
      fi
    done
  done
  [ "$waited" -lt 0 ] && break
  if [ "$waited" -ge 60 ]; then
    echo "fc-wake: the new helper did not start within 60 s; run: systemctl --user restart fc-wake.service" >&2
    exit 1
  fi
  sleep 2
  waited=$((waited + 2))
done
if [ "$unit_changed" = 1 ]; then
  echo "fc-wake: the unit file changed and applies after systemctl --user daemon-reload or the next WSL restart" >&2
fi
