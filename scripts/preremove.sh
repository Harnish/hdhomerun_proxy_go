#!/bin/sh
set -e

# Stop and disable only on removal. Package managers also run this during
# an upgrade (deb: "upgrade", rpm: 1), where it would leave the service
# stopped and disabled.
case "$1" in
    remove|purge|0)
        if command -v systemctl >/dev/null 2>&1; then
            systemctl stop hdhomerun-proxy.service >/dev/null 2>&1 || true
            systemctl disable hdhomerun-proxy.service >/dev/null 2>&1 || true
        fi
        ;;
esac

exit 0
