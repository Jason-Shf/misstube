#!/bin/sh
set -eu

DOWNLOAD_DIR=${MISSTUBE_DOWNLOAD_DIR:-/downloads}
DATA_DIR=${MISSTUBE_DATA_DIR:-/data}
PUID=${PUID:-1000}
PGID=${PGID:-1000}

if [ "$(id -u)" = "0" ]; then
    mkdir -p "$DOWNLOAD_DIR" "$DATA_DIR"

    # Make the state directory and temporary segment tree writable by the
    # unprivileged process. Final downloads are created by that process, so no
    # recursive chown of the whole download library is needed.
    chown "$PUID:$PGID" "$DOWNLOAD_DIR" "$DATA_DIR" 2>/dev/null || true
    chown -R "$PUID:$PGID" "$DATA_DIR" 2>/dev/null || true
    if [ -d "$DOWNLOAD_DIR/.misstube-tmp" ]; then
        chown -R "$PUID:$PGID" "$DOWNLOAD_DIR/.misstube-tmp" 2>/dev/null || true
    fi

    exec su-exec "$PUID:$PGID" /usr/local/bin/misstube "$@"
fi

exec /usr/local/bin/misstube "$@"
