#!/bin/sh
# rpm only: runs once at the end of the transaction, after the old package's
# scripts, so a restart here isn't undone by its preremove.
if [ -e /run/hdhomerun-proxy.upgraded ]; then
    rm -f /run/hdhomerun-proxy.upgraded
    if command -v systemctl >/dev/null 2>&1; then
        systemctl restart hdhomerun-proxy.service || true
    fi
fi
exit 0
