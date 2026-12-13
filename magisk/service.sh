#!/system/bin/sh
MODDIR="${0%/*}"
DATA_DIR="/data/adb/echo_audio_hub"
CONF_PATH="$DATA_DIR/config.conf"
SHAIRPORT_CONF="$DATA_DIR/shairport-sync.conf"
MPD_CONF="$DATA_DIR/mpd.conf"
MPD_DIR="$DATA_DIR/mpd"
LOG_PATH="$DATA_DIR/daemon.log"
PID_FILE="$DATA_DIR/supervisors.pid"

AIRPLAY_FIFO="$DATA_DIR/airplay.fifo"
SNAPCAST_FIFO="$DATA_DIR/snapcast.fifo"
MPD_FIFO="$DATA_DIR/mpd.fifo"

mkdir -p "$DATA_DIR" "$MPD_DIR/playlists"
chmod 750 "$DATA_DIR"

log() {
    echo "[$(date '+%Y-%m-%d %H:%M:%S')] $*" >> "$LOG_PATH"
    if [ -f "$LOG_PATH" ] && [ "$(wc -c < "$LOG_PATH")" -gt 262144 ]; then
        tail -n 200 "$LOG_PATH" > "$LOG_PATH.tmp" && mv "$LOG_PATH.tmp" "$LOG_PATH"
    fi
}

# Stop previous supervisors cleanly before starting new ones
if [ -f "$PID_FILE" ]; then
    while read -r pid; do
        [ -n "$pid" ] && kill "$pid" 2>/dev/null || true
    done < "$PID_FILE"
    rm -f "$PID_FILE"
fi
killall aaudio_mixer 2>/dev/null || true
killall shairport-sync 2>/dev/null || true
killall snapclient 2>/dev/null || true
killall dlna_bridge 2>/dev/null || true
killall mpd 2>/dev/null || true
sleep 1

while [ "$(getprop sys.boot_completed)" != "1" ]; do
    sleep 2
done

# Ensure static musl binaries (mpd/curl) can resolve DNS on Android
if [ ! -f /etc/resolv.conf ]; then
    cat > "$DATA_DIR/resolv.conf" <<'EOF'
nameserver 1.1.1.1
nameserver 192.168.68.1
EOF
    mkdir -p "$MODDIR/system/etc"
    cp "$DATA_DIR/resolv.conf" "$MODDIR/system/etc/resolv.conf"
    chmod 644 "$MODDIR/system/etc/resolv.conf"
    mount -o rw,remount / 2>/dev/null || mount -o rw,remount /system 2>/dev/null || true
    ln -s "$DATA_DIR/resolv.conf" /etc/resolv.conf 2>/dev/null || cp "$DATA_DIR/resolv.conf" /etc/resolv.conf 2>/dev/null || true
fi

for f in "$AIRPLAY_FIFO" "$SNAPCAST_FIFO" "$MPD_FIFO"; do
    if [ ! -p "$f" ]; then
        rm -f "$f"
        mkfifo -m 660 "$f"
    fi
done

DEVICE_NAME=""
if [ -f /data/adb/echo_identity.conf ]; then
    # shellcheck disable=SC1091
    . /data/adb/echo_identity.conf
fi
[ -z "$DEVICE_NAME" ] && DEVICE_NAME="$(getprop ro.product.model)"
[ -z "$DEVICE_NAME" ] && DEVICE_NAME="Echo Show 5"

if [ ! -f "$CONF_PATH" ]; then
    cat > "$CONF_PATH" <<EOF
# Echo Audio Hub Configuration
DEVICE_NAME="${DEVICE_NAME}"

# AirPlay (shairport-sync with built-in tinysvcmdns)
ENABLE_AIRPLAY=1

# Snapcast (Music Assistant or standalone Snapserver on port 1704)
ENABLE_SNAPCAST=0
SNAPCAST_HOST=""
SNAPCAST_PORT=1704
SNAPCAST_HOST_ID=""

# MPD (port 6600 -> mpd.fifo)
ENABLE_MPD=1
MPD_PORT=6600

# DLNA/UPnP MediaRenderer (forwards to MPD on 127.0.0.1:MPD_PORT)
ENABLE_DLNA=1
DLNA_PORT=49152
EOF
    log "Wrote default config.conf for DEVICE_NAME=${DEVICE_NAME}"
fi

# shellcheck disable=SC1090
. "$CONF_PATH"

# Set a unique POSIX hostname (LineageOS defaults to "localhost", which collides in tinysvcmdns mDNS & Snapcast)
SYS_HOSTNAME="$(printf '%s' "$DEVICE_NAME" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9 -' | tr ' ' '-' | sed 's/-\+/-/g; s/^-//; s/-$//')"
if [ -n "$SYS_HOSTNAME" ] && [ "$(hostname 2>/dev/null)" = "localhost" ]; then
    hostname "$SYS_HOSTNAME" 2>/dev/null || true
    log "Set system hostname to ${SYS_HOSTNAME} (was localhost)"
fi

if [ ! -f "$SHAIRPORT_CONF" ]; then
    AIRPLAY_ID="$(printf '%s' "$DEVICE_NAME" | sha256sum 2>/dev/null | cut -c1-12)"
    [ -z "$AIRPLAY_ID" ] && AIRPLAY_ID="$(tr -d ':' < /sys/class/net/wlan0/address 2>/dev/null | cut -c1-12)"
    if [ -n "$AIRPLAY_ID" ]; then
        AIRPLAY_ID_LINE="    airplay_device_id = 0x${AIRPLAY_ID};"
    else
        AIRPLAY_ID_LINE=""
    fi
    cat > "$SHAIRPORT_CONF" <<EOF
general = {
    name = "${DEVICE_NAME} (AirPlay)";
${AIRPLAY_ID_LINE}
    interpolation = "basic";
    output_backend = "pipe";
    mdns_backend = "tinysvcmdns";
    volume_range_db = 60;
    ignore_volume_control = "no";
};

diagnostics = {
    log_verbosity = 1;
};

metadata = {
    enabled = "no";
};

pipe = {
    name = "${AIRPLAY_FIFO}";
};

sessioncontrol = {
    allow_session_interruption = "yes";
    session_timeout = 120;
};
EOF
    log "Wrote default shairport-sync.conf for ${DEVICE_NAME} (AirPlay, id=0x${AIRPLAY_ID:-auto})"
fi

if [ ! -f "$MPD_CONF" ]; then
    cat > "$MPD_CONF" <<EOF
music_directory      "${MPD_DIR}"
playlist_directory   "${MPD_DIR}/playlists"
db_file              "${MPD_DIR}/database"
state_file           "${MPD_DIR}/state"
sticker_file         "${MPD_DIR}/sticker.sql"
bind_to_address      "0.0.0.0"
port                 "${MPD_PORT:-6600}"
auto_update          "no"
restore_paused       "yes"
input {
    plugin           "curl"
    verify_peer      "no"
    verify_host      "no"
}
audio_output {
    type             "fifo"
    name             "${DEVICE_NAME} (MPD) FIFO"
    path             "${MPD_FIFO}"
    format           "44100:16:2"
    mixer_type       "software"
}
EOF
    log "Wrote default mpd.conf for ${DEVICE_NAME} (MPD)"
fi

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
echo "$!" >> "$PID_FILE"

sleep 1

# 2. Start AirPlay (shairport-sync)
if [ "${ENABLE_AIRPLAY:-1}" = "1" ] && [ -x "$MODDIR/bin/shairport-sync" ]; then
    (
        while [ ! -f "$MODDIR/disable" ] && [ ! -f "$MODDIR/remove" ]; do
            log "Starting shairport-sync (${DEVICE_NAME} (AirPlay))"
            "$MODDIR/bin/shairport-sync" -c "$SHAIRPORT_CONF" >> "$LOG_PATH" 2>&1
            rc=$?
            log "shairport-sync exited (rc=$rc); restarting in 5s"
            sleep 5
        done
    ) &
    echo "$!" >> "$PID_FILE"
fi

# 3. Start Snapcast (snapclient) when enabled and host is configured
if [ "${ENABLE_SNAPCAST:-0}" = "1" ] && [ -n "$SNAPCAST_HOST" ] && [ -x "$MODDIR/bin/snapclient" ]; then
    HOST_ID="${SNAPCAST_HOST_ID:-$(echo "$DEVICE_NAME" | tr ' ' '_' | tr '[:upper:]' '[:lower:]')}"
    (
        while [ ! -f "$MODDIR/disable" ] && [ ! -f "$MODDIR/remove" ]; do
            log "Starting snapclient (${SNAPCAST_HOST}:${SNAPCAST_PORT:-1704}, hostID=${HOST_ID})"
            "$MODDIR/bin/snapclient" \
                --host "$SNAPCAST_HOST" \
                --port "${SNAPCAST_PORT:-1704}" \
                --hostID "$HOST_ID" \
                --player "file:filename=${SNAPCAST_FIFO}" \
                --sampleformat "44100:16:2" \
                2>> "$LOG_PATH"
            rc=$?
            log "snapclient exited (rc=$rc); restarting in 5s"
            sleep 5
        done
    ) &
    echo "$!" >> "$PID_FILE"
fi

# 4. Start MPD (port 6600 -> mpd.fifo)
if [ "${ENABLE_MPD:-1}" = "1" ] && [ -x "$MODDIR/bin/mpd" ]; then
    (
        while [ ! -f "$MODDIR/disable" ] && [ ! -f "$MODDIR/remove" ]; do
            log "Starting mpd (port ${MPD_PORT:-6600})"
            "$MODDIR/bin/mpd" --no-daemon --stderr "$MPD_CONF" >> "$LOG_PATH" 2>&1
            rc=$?
            log "mpd exited (rc=$rc); restarting in 5s"
            sleep 5
        done
    ) &
    echo "$!" >> "$PID_FILE"
fi

# 5. Start DLNA/UPnP MediaRenderer bridge (-> MPD 127.0.0.1:MPD_PORT)
if [ "${ENABLE_DLNA:-1}" = "1" ] && [ -x "$MODDIR/bin/dlna_bridge" ]; then
    sleep 1
    (
        while [ ! -f "$MODDIR/disable" ] && [ ! -f "$MODDIR/remove" ]; do
            log "Starting dlna_bridge (${DEVICE_NAME} (DLNA), port ${DLNA_PORT:-49152})"
            "$MODDIR/bin/dlna_bridge" \
                -name "$DEVICE_NAME" \
                -port "${DLNA_PORT:-49152}" \
                -mpd "127.0.0.1:${MPD_PORT:-6600}" \
                >> "$LOG_PATH" 2>&1
            rc=$?
            log "dlna_bridge exited (rc=$rc); restarting in 5s"
            sleep 5
        done
    ) &
    echo "$!" >> "$PID_FILE"
fi
