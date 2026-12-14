#!/bin/sh
# Take a notebook backup while the service is stopped.
#
# Every notebook verb takes an exclusive flock on <data>/notebook.lock for the
# whole run (internal/datalock). A running "notebook serve" therefore holds the
# lock, and "notebook backup" cannot run beside it. The timer would fail every
# night without this wrapper, so it stops notebook.service, snapshots, and puts
# the service back exactly as it found it.
set -eu

BIN=/opt/notebook/notebook
DATA=/home/ubuntu/notebook-data
UNIT=notebook.service

was_active=no
if systemctl --user is-active --quiet "$UNIT"; then
	was_active=yes
	systemctl --user stop "$UNIT"
fi

restart() {
	if [ "$was_active" = yes ]; then
		systemctl --user start "$UNIT" || echo "notebook-backup: failed to restart $UNIT" >&2
	fi
}
# EXIT covers success, failure and signals; the restart must not depend on the
# backup's exit status.
trap 'status=$?; restart; exit $status' EXIT HUP INT TERM

# systemctl stop is synchronous, but a second check keeps a slow shutdown from
# turning into a confusing "data directory is locked" failure.
waited=0
while systemctl --user is-active --quiet "$UNIT"; do
	waited=$((waited + 1))
	if [ "$waited" -gt 100 ]; then
		echo "notebook-backup: $UNIT is still running; refusing to snapshot" >&2
		exit 1
	fi
	sleep 0.1
done

"$BIN" backup -data "$DATA"
