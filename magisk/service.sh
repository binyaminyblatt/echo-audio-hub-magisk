#!/system/bin/sh
MODDIR="${0%/*}"
DATA_DIR="/data/adb/echo_audio_hub"
CONF_PATH="$DATA_DIR/config.conf"
SHAIRPORT_CONF="$DATA_DIR/shairport-sync.conf"
LOG_PATH="$DATA_DIR/daemon.log"

AIRPLAY_FIFO="$DATA_DIR/airplay.fifo"
SNAPCAST_FIFO="$DATA_DIR/snapcast.fifo"
MPD_FIFO="$DATA_DIR/mpd.fifo"

mkdir -p "$DATA_DIR"
chmod 750 "$DATA_DIR"

log() {
    echo "[$(date '+%Y-%m-%d %H:%M:%S')] $*" >> "$LOG_PATH"
    if [ -f "$LOG_PATH" ] && [ "$(wc -c < "$LOG_PATH")" -gt 262144 ]; then
        tail -n 200 "$LOG_PATH" > "$LOG_PATH.tmp" && mv "$LOG_PATH.tmp" "$LOG_PATH"
    fi
}

while [ "$(getprop sys.boot_completed)" != "1" ]; do
    sleep 2
done
sleep 5

for f in "$AIRPLAY_FIFO" "$SNAPCAST_FIFO" "$MPD_FIFO"; do
    if [ ! -p "$f" ]; then
        rm -f "$f"
        mkfifo -m 660 "$f"
    fi
done

# Default device name from /data/adb/echo_identity.conf if available
DEVICE_NAME=""
if [ -f /data/adb/echo_identity.conf ]; then
    # shellcheck disable=SC1091
    . /data/adb/echo_identity.conf
fi
[ -z "$DEVICE_NAME" ] && DEVICE_NAME="$(getprop ro.product.model)"
[ -z "$DEVICE_NAME" ] && DEVICE_NAME="Echo Show 5"

# Auto-create config.conf on first boot
if [ ! -f "$CONF_PATH" ]; then
    cat > "$CONF_PATH" <<EOF
# Echo Audio Hub Configuration
DEVICE_NAME="${DEVICE_NAME}"

# AirPlay (shairport-sync with built-in tinysvcmdns)
ENABLE_AIRPLAY=1

# Snapcast (set SNAPCAST_HOST to your Snapcast server IP/hostname and set ENABLE_SNAPCAST=1)
ENABLE_SNAPCAST=0
SNAPCAST_HOST=""
SNAPCAST_PORT=1704
EOF
    log "Wrote default config.conf for DEVICE_NAME=${DEVICE_NAME}"
fi

# shellcheck disable=SC1090
. "$CONF_PATH"

# Generate shairport-sync.conf if missing
if [ ! -f "$SHAIRPORT_CONF" ]; then
    cat > "$SHAIRPORT_CONF" <<EOF
general = {
    name = "${DEVICE_NAME}";
    interpolation = "basic";
    output_backend = "pipe";
    mdns_backend = "tinysvcmdns";
    volume_range_db = 60;
    ignore_volume_control = "no";
    log_verbosity = 1;
};

pipe = {
    name = "${AIRPLAY_FIFO}";
};

sessioncontrol = {
    allow_session_interruption = "yes";
    session_timeout = 120;
};
EOF
    log "Wrote default shairport-sync.conf for ${DEVICE_NAME}"
fi

# Clean up any old instances
killall aaudio_mixer 2>/dev/null || true
killall shairport-sync 2>/dev/null || true
killall snapclient 2>/dev/null || true
sleep 1

# 1. Start multi-FIFO AAudio mixer
(
    while [ ! -f "$MODDIR/disable" ] && [ ! -f "$MODDIR/remove" ]; do
        log "Starting aaudio_mixer"
        "$MODDIR/bin/aaudio_mixer" "$AIRPLAY_FIFO" "$SNAPCAST_FIFO" "$MPD_FIFO" >> "$LOG_PATH" 2>&1
        rc=$?
        log "aaudio_mixer exited (rc=$rc); restarting in 3s"
        sleep 3
    done
) &

sleep 1

# 2. Start AirPlay (shairport-sync)
if [ "${ENABLE_AIRPLAY:-1}" = "1" ] && [ -x "$MODDIR/bin/shairport-sync" ]; then
    (
        while [ ! -f "$MODDIR/disable" ] && [ ! -f "$MODDIR/remove" ]; do
            log "Starting shairport-sync (AirPlay: ${DEVICE_NAME})"
            "$MODDIR/bin/shairport-sync" -c "$SHAIRPORT_CONF" >> "$LOG_PATH" 2>&1
            rc=$?
            log "shairport-sync exited (rc=$rc); restarting in 5s"
            sleep 5
        done
    ) &
fi

# 3. Start Snapcast (snapclient) when enabled and host is configured
if [ "${ENABLE_SNAPCAST:-0}" = "1" ] && [ -n "$SNAPCAST_HOST" ] && [ -x "$MODDIR/bin/snapclient" ]; then
    (
        while [ ! -f "$MODDIR/disable" ] && [ ! -f "$MODDIR/remove" ]; do
            log "Starting snapclient (${SNAPCAST_HOST}:${SNAPCAST_PORT:-1704})"
            "$MODDIR/bin/snapclient" \
                --host "$SNAPCAST_HOST" \
                --port "${SNAPCAST_PORT:-1704}" \
                --player file \
                --soundcard "$SNAPCAST_FIFO" \
                --sampleformat "44100:16:2" \
                >> "$LOG_PATH" 2>&1
            rc=$?
            log "snapclient exited (rc=$rc); restarting in 5s"
            sleep 5
        done
    ) &
fi
