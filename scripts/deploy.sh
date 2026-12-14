#!/usr/bin/env bash
#
# Deploy notebook to the VPS: cross-compile, install the binary and the
# chrome-headless-shell bundle under /opt/notebook, refresh the systemd user
# units, and restart the service as ubuntu.
#
#   scripts/deploy.sh [--skip-chrome]
#
# Idempotent. The chrome directory (262 MB) is only re-copied when it is
# missing or its version marker no longer matches the source directory.
#
# Environment overrides:
#   SSH_HOST   default root@45.145.229.23
#   SSH_PORT   default 28858
#   SSH_KEY    default ~/.ssh/id_ed25519
#   CHROME_SRC default /root/.cache/ms-playwright/chromium_headless_shell-1228/chrome-headless-shell-linux64
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

SSH_HOST="${SSH_HOST:-root@45.145.229.23}"
SSH_PORT="${SSH_PORT:-28858}"
SSH_KEY="${SSH_KEY:-$HOME/.ssh/id_ed25519}"
CHROME_SRC="${CHROME_SRC:-/root/.cache/ms-playwright/chromium_headless_shell-1228/chrome-headless-shell-linux64}"
CHROME_VERSION="${CHROME_VERSION:-$(basename "$(dirname "$CHROME_SRC")")}"
SKIP_CHROME=0

while (($#)); do
	case "$1" in
	--skip-chrome) SKIP_CHROME=1 ;;
	-h | --help)
		sed -n '2,16p' "$0"
		exit 0
		;;
	*)
		echo "deploy: unknown argument: $1" >&2
		exit 2
		;;
	esac
	shift
done

[[ -f "$SSH_KEY" ]] || {
	echo "deploy: ssh key not found: $SSH_KEY" >&2
	exit 1
}

SSH=(ssh -i "$SSH_KEY" -p "$SSH_PORT" -o BatchMode=yes -o ConnectTimeout=10 "$SSH_HOST")
SCP=(scp -i "$SSH_KEY" -P "$SSH_PORT" -o BatchMode=yes -o ConnectTimeout=10)
say() { printf '\n==> %s\n' "$*"; }

say "checking $SSH_HOST"
"${SSH[@]}" true

say "cross-compiling linux/amd64"
mkdir -p dist
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o dist/notebook ./cmd/notebook
file dist/notebook

say "installing /opt/notebook/notebook"
"${SSH[@]}" 'install -d -o root -g root -m 0755 /opt/notebook'
"${SCP[@]}" dist/notebook "$SSH_HOST:/opt/notebook/notebook.new"
"${SSH[@]}" 'chmod 0755 /opt/notebook/notebook.new && mv -f /opt/notebook/notebook.new /opt/notebook/notebook'

if ((SKIP_CHROME)); then
	say "skipping chrome-headless-shell (--skip-chrome)"
	"${SSH[@]}" 'if [ ! -x /opt/notebook/chrome/chrome-headless-shell ]; then echo "deploy: WARNING: /opt/notebook/chrome/chrome-headless-shell is missing; mermaid rendering will fail" >&2; fi'
else
	say "installing chrome-headless-shell ($CHROME_VERSION) if needed"
	chrome_env="$(printf 'CHROME_SRC=%q CHROME_VERSION=%q' "$CHROME_SRC" "$CHROME_VERSION")"
	"${SSH[@]}" "$chrome_env bash -s" <<'REMOTE'
set -euo pipefail
target=/opt/notebook/chrome
marker="$target/.source"
if [ ! -x "$target/chrome-headless-shell" ] || [ "$(cat "$marker" 2>/dev/null || true)" != "$CHROME_VERSION" ]; then
	[ -x "$CHROME_SRC/chrome-headless-shell" ] || {
		echo "deploy: chrome source missing: $CHROME_SRC" >&2
		exit 1
	}
	# icudtl.dat and the shared libraries are part of the bundle; copy the whole
	# directory, never just the executable.
	[ -f "$CHROME_SRC/icudtl.dat" ] || {
		echo "deploy: $CHROME_SRC has no icudtl.dat" >&2
		exit 1
	}
	rm -rf "$target.new"
	cp -a "$CHROME_SRC" "$target.new"
	chmod -R a+rX "$target.new"
	printf '%s\n' "$CHROME_VERSION" >"$target.new/.source"
	rm -rf "$target.old"
	[ -d "$target" ] && mv "$target" "$target.old"
	mv "$target.new" "$target"
	rm -rf "$target.old"
	echo "chrome: installed $CHROME_VERSION from $CHROME_SRC"
else
	echo "chrome: $CHROME_VERSION already installed"
fi
REMOTE
fi

say "installing systemd user units"
"${SSH[@]}" 'rm -rf /tmp/notebook-deploy && install -d -m 0755 /tmp/notebook-deploy'
"${SCP[@]}" deploy/notebook.service deploy/notebook-backup.service deploy/notebook-backup.timer deploy/notebook-backup.sh "$SSH_HOST:/tmp/notebook-deploy/"
"${SSH[@]}" bash -s <<'REMOTE'
set -euo pipefail
install -d -o ubuntu -g ubuntu -m 0755 /home/ubuntu/.config/systemd/user
install -d -o ubuntu -g ubuntu -m 0700 /home/ubuntu/notebook-data
chown ubuntu:ubuntu /home/ubuntu/notebook-data

install -o root -g root -m 0755 /tmp/notebook-deploy/notebook-backup.sh /opt/notebook/notebook-backup.sh
for unit in notebook.service notebook-backup.service notebook-backup.timer; do
	install -o ubuntu -g ubuntu -m 0644 "/tmp/notebook-deploy/$unit" "/home/ubuntu/.config/systemd/user/$unit"
done

loginctl enable-linger ubuntu
uid=$(id -u ubuntu)
# enable-linger starts the user manager asynchronously; wait for its bus.
for _ in $(seq 1 100); do
	[ -S "/run/user/$uid/bus" ] && break
	sleep 0.1
done
run_as_ubuntu() {
	runuser -u ubuntu -- env XDG_RUNTIME_DIR="/run/user/$uid" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" "$@"
}

run_as_ubuntu systemctl --user daemon-reload
run_as_ubuntu systemctl --user reset-failed notebook.service notebook-backup.service 2>/dev/null || true
run_as_ubuntu systemctl --user enable notebook.service
run_as_ubuntu systemctl --user enable --now notebook-backup.timer
run_as_ubuntu systemctl --user restart notebook.service
rm -rf /tmp/notebook-deploy
REMOTE

say "waiting for /healthz"
healthy=0
for _ in $(seq 1 40); do
	if "${SSH[@]}" 'curl -fsS --max-time 2 http://127.0.0.1:8087/healthz' >/dev/null 2>&1; then
		healthy=1
		break
	fi
	sleep 0.5
done
((healthy)) || {
	echo "deploy: service did not become healthy; see journalctl --user -u notebook" >&2
	exit 1
}

status="$("${SSH[@]}" bash -s <<'REMOTE'
set -eu
uid=$(id -u ubuntu)
run_as_ubuntu() {
	runuser -u ubuntu -- env XDG_RUNTIME_DIR="/run/user/$uid" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" "$@"
}
active=$(run_as_ubuntu systemctl --user is-active notebook.service || true)
pid=$(run_as_ubuntu systemctl --user show notebook.service -p MainPID --value || true)
health=$(curl -fsS --max-time 2 http://127.0.0.1:8087/healthz >/dev/null 2>&1 && echo ok || echo fail)
chrome=$(cat /opt/notebook/chrome/.source 2>/dev/null || echo none)
printf 'service=%s pid=%s healthz=%s chrome=%s' "$active" "$pid" "$health" "$chrome"
REMOTE
)"
printf '\ndeployed: %s\n' "$status"
case "$status" in
*service=active*) ;;
*)
	echo "deploy: service is not active" >&2
	exit 1
	;;
esac
case "$status" in
*healthz=ok*) ;;
*)
	echo "deploy: healthz did not answer ok" >&2
	exit 1
	;;
esac
