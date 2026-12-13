#!/system/bin/sh
ui_print "- Setting permissions for echo_audio_hub"
set_perm_recursive "$MODPATH/bin" 0 0 0755 0755
set_perm "$MODPATH/service.sh" 0 0 0755
mkdir -p /data/adb/echo_audio_hub
chmod 750 /data/adb/echo_audio_hub
for f in airplay.fifo snapcast.fifo mpd.fifo; do
    if [ ! -p "/data/adb/echo_audio_hub/$f" ]; then
        rm -f "/data/adb/echo_audio_hub/$f"
        mkfifo -m 660 "/data/adb/echo_audio_hub/$f"
    fi
done
ui_print "- Done! Reboot or run $MODPATH/service.sh to start."
