# echo-audio-hub-magisk

Universal native **no-APK, no-JVM, zero-DRM** Magisk audio receiver hub for Amazon Echo Show 5 2nd Gen (`cronos` / LineageOS 18.1 / `armeabi-v7a`).

## Phase 1 (v1.0.0)
- **`aaudio_mixer`** — minimal multi-FIFO soft mixer outputting one `AAUDIO_SHARING_MODE_SHARED` stream to Android `AudioFlinger` (mixes cleanly with View Assist TTS, chimes, and Sendspin; auto-closes after ~3s idle).
- **`shairport-sync`** — AirPlay 1 receiver built with `--with-tinysvcmdns` (zero `avahi-daemon` needed) writing raw `44100:16:2` PCM to `airplay.fifo`. Cast directly from iPad/iPhone/Mac (Spotify, Audiobookshelf, YouTube, Control Center) with zero DRM errors!
- **`snapclient`** — Snapcast multi-room audio client writing `44100:16:2` PCM to `snapcast.fifo` (toggleable in `/data/adb/echo_audio_hub/config.conf`).

## Configuration
Edit `/data/adb/echo_audio_hub/config.conf` to set `DEVICE_NAME`, toggle `ENABLE_AIRPLAY` / `ENABLE_SNAPCAST`, and set `SNAPCAST_HOST` / `SNAPCAST_PORT`.
