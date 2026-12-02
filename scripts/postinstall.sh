#!/bin/sh
set -e

getent group hdhomerun >/dev/null 2>&1 || groupadd -r hdhomerun
getent passwd hdhomerun >/dev/null 2>&1 || useradd -r -s /sbin/nologin -d /opt/hdhomerun-proxy -g hdhomerun hdhomerun

chown -R hdhomerun:hdhomerun /opt/hdhomerun-proxy

command -v systemctl >/dev/null 2>&1 || exit 0
systemctl daemon-reload || true

# On upgrade, restart the service so the new binary runs. A fresh install
# isn't started: ExecStart has to be edited for the deployment first.
case "$1" in
    configure)
        # deb: $2 is the previously configured version, empty on first install.
        if [ -n "$2" ]; then
            systemctl restart hdhomerun-proxy.service || true
        fi
        ;;
    [0-9]*)
        # rpm: $1 counts installed versions, so 2+ is an upgrade. The old
        # package's preremove runs after this script, so posttrans.sh does
        # the restart at the end of the transaction.
        if [ "$1" -ge 2 ]; then
            touch /run/hdhomerun-proxy.upgraded
        fi
        ;;
esac

exit 0
