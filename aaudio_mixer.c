/*
 * aaudio_mixer.c — Minimal multi-FIFO native Android AAudio soft mixer.
 * Mixes any number of named FIFOs (44100 Hz, 2 ch, s16le PCM) into ONE
 * AAUDIO_SHARING_MODE_SHARED Android AAudio output stream so AirPlay,
 * Snapcast, and MPD coexist cleanly with View Assist TTS, chimes, and Sendspin.
 */

#include <aaudio/AAudio.h>
#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

#define SAMPLE_RATE 44100
#define CHANNELS 2
#define BYTES_PER_SAMPLE ((int)sizeof(int16_t))
#define BYTES_PER_FRAME (CHANNELS * BYTES_PER_SAMPLE)
#define CHUNK_FRAMES 1024
#define CHUNK_BYTES (CHUNK_FRAMES * BYTES_PER_FRAME)
#define MAX_INPUTS 8
#define IDLE_CLOSE_MS 3000
#define WRITE_TIMEOUT_NS 500000000LL

typedef struct {
    const char *path;
    int fd;
    uint8_t buf[CHUNK_BYTES];
    size_t carry;
    int active;
} fifo_input_t;

static volatile sig_atomic_t g_running = 1;

static void on_signal(int sig) {
    (void)sig;
    g_running = 0;
}

static void close_stream(AAudioStream **stream) {
    if (*stream) {
        AAudioStream_requestStop(*stream);
        AAudioStream_close(*stream);
        *stream = NULL;
    }
}

static AAudioStream *open_stream(void) {
    AAudioStreamBuilder *builder = NULL;
    AAudioStream *stream = NULL;
    aaudio_result_t res;

    res = AAudio_createStreamBuilder(&builder);
    if (res != AAUDIO_OK || !builder) {
        fprintf(stderr, "aaudio_mixer: createStreamBuilder failed: %s\n",
                AAudio_convertResultToText(res));
        return NULL;
    }

    AAudioStreamBuilder_setDirection(builder, AAUDIO_DIRECTION_OUTPUT);
    AAudioStreamBuilder_setSampleRate(builder, SAMPLE_RATE);
    AAudioStreamBuilder_setChannelCount(builder, CHANNELS);
    AAudioStreamBuilder_setFormat(builder, AAUDIO_FORMAT_PCM_I16);
    AAudioStreamBuilder_setSharingMode(builder, AAUDIO_SHARING_MODE_SHARED);
    AAudioStreamBuilder_setPerformanceMode(builder, AAUDIO_PERFORMANCE_MODE_NONE);
    AAudioStreamBuilder_setUsage(builder, AAUDIO_USAGE_MEDIA);
    AAudioStreamBuilder_setContentType(builder, AAUDIO_CONTENT_TYPE_MUSIC);

    res = AAudioStreamBuilder_openStream(builder, &stream);
    AAudioStreamBuilder_delete(builder);
    if (res != AAUDIO_OK || !stream) {
        fprintf(stderr, "aaudio_mixer: openStream failed: %s\n",
                AAudio_convertResultToText(res));
        return NULL;
    }

    res = AAudioStream_requestStart(stream);
    if (res != AAUDIO_OK) {
        fprintf(stderr, "aaudio_mixer: requestStart failed: %s\n",
                AAudio_convertResultToText(res));
        AAudioStream_close(stream);
        return NULL;
    }

    return stream;
}

static int open_fifo(const char *path) {
    struct stat st;
    if (stat(path, &st) != 0) {
        if (mkfifo(path, 0660) != 0 && errno != EEXIST) {
            fprintf(stderr, "aaudio_mixer: mkfifo(%s) failed: %s\n",
                    path, strerror(errno));
            return -1;
        }
    }
    int fd = open(path, O_RDONLY | O_NONBLOCK);
    if (fd < 0) {
        fprintf(stderr, "aaudio_mixer: open(%s) failed: %s\n",
                path, strerror(errno));
    }
    return fd;
}

static inline int16_t clamp_s16(int32_t v) {
    if (v > 32767) return 32767;
    if (v < -32768) return -32768;
    return (int16_t)v;
}

int main(int argc, char **argv) {
    static const char *defaults[] = {
        "/data/adb/echo_audio_hub/airplay.fifo",
        "/data/adb/echo_audio_hub/snapcast.fifo",
        "/data/adb/echo_audio_hub/mpd.fifo",
    };
    const char **paths = defaults;
    int num_inputs = 3;
    if (argc > 1) {
        paths = (const char **)&argv[1];
        num_inputs = argc - 1;
        if (num_inputs > MAX_INPUTS) num_inputs = MAX_INPUTS;
    }

    signal(SIGTERM, on_signal);
    signal(SIGINT, on_signal);
    signal(SIGPIPE, SIG_IGN);
    setvbuf(stderr, NULL, _IOLBF, 0);

    fifo_input_t inputs[MAX_INPUTS];
    memset(inputs, 0, sizeof(inputs));
    for (int i = 0; i < num_inputs; i++) {
        inputs[i].path = paths[i];
        inputs[i].fd = -1;
        fprintf(stderr, "aaudio_mixer: input[%d]=%s\n", i, paths[i]);
    }
    fprintf(stderr, "aaudio_mixer: ready (%d Hz, %d ch, s16le)\n",
            SAMPLE_RATE, CHANNELS);

    AAudioStream *stream = NULL;
    int idle_ms = 0;
    int32_t mix[CHUNK_FRAMES * CHANNELS];
    int16_t out[CHUNK_FRAMES * CHANNELS];

    while (g_running) {
        struct pollfd pfds[MAX_INPUTS];
        for (int i = 0; i < num_inputs; i++) {
            if (inputs[i].fd < 0) {
                inputs[i].fd = open_fifo(inputs[i].path);
                inputs[i].carry = 0;
            }
            pfds[i].fd = inputs[i].fd;
            pfds[i].events = POLLIN;
            pfds[i].revents = 0;
        }

        int timeout = stream ? 20 : 500;
        int pr = poll(pfds, (nfds_t)num_inputs, timeout);
        if (pr < 0) {
            if (errno == EINTR) continue;
            fprintf(stderr, "aaudio_mixer: poll error: %s\n", strerror(errno));
            usleep(100000);
            continue;
        }

        int max_frames = 0;
        memset(mix, 0, sizeof(mix));

        for (int i = 0; i < num_inputs; i++) {
            inputs[i].active = 0;
            if (pfds[i].fd < 0) continue;

            if (pfds[i].revents & POLLIN) {
                ssize_t n = read(inputs[i].fd,
                                 inputs[i].buf + inputs[i].carry,
                                 CHUNK_BYTES - inputs[i].carry);
                if (n > 0) {
                    size_t total = inputs[i].carry + (size_t)n;
                    int frames = (int)(total / BYTES_PER_FRAME);
                    size_t usable = (size_t)frames * BYTES_PER_FRAME;
                    inputs[i].carry = total - usable;

                    if (frames > 0) {
                        const int16_t *s = (const int16_t *)inputs[i].buf;
                        int samples = frames * CHANNELS;
                        for (int k = 0; k < samples; k++) {
                            mix[k] += (int32_t)s[k];
                        }
                        if (frames > max_frames) max_frames = frames;
                        inputs[i].active = 1;
                    }
                    if (inputs[i].carry > 0) {
                        memmove(inputs[i].buf, inputs[i].buf + usable, inputs[i].carry);
                    }
                } else if (n == 0) {
                    close(inputs[i].fd);
                    inputs[i].fd = -1;
                    inputs[i].carry = 0;
                } else if (errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR) {
                    close(inputs[i].fd);
                    inputs[i].fd = -1;
                    inputs[i].carry = 0;
                }
            } else if (pfds[i].revents & (POLLHUP | POLLERR | POLLNVAL)) {
                close(inputs[i].fd);
                inputs[i].fd = -1;
                inputs[i].carry = 0;
            }
        }

        if (max_frames > 0) {
            idle_ms = 0;
            if (!stream) {
                stream = open_stream();
                if (!stream) {
                    usleep(200000);
                    continue;
                }
            }

            int total_samples = max_frames * CHANNELS;
            for (int k = 0; k < total_samples; k++) {
                out[k] = clamp_s16(mix[k]);
            }

            int32_t remaining = max_frames;
            const uint8_t *ptr = (const uint8_t *)out;
            while (remaining > 0 && g_running) {
                aaudio_result_t w = AAudioStream_write(
                    stream, ptr, remaining, WRITE_TIMEOUT_NS);
                if (w < 0) {
                    fprintf(stderr, "aaudio_mixer: write error: %s\n",
                            AAudio_convertResultToText(w));
                    close_stream(&stream);
                    break;
                }
                ptr += (size_t)w * BYTES_PER_FRAME;
                remaining -= w;
            }
        } else if (stream) {
            idle_ms += (pr == 0) ? timeout : 10;
            if (idle_ms >= IDLE_CLOSE_MS) {
                close_stream(&stream);
                idle_ms = 0;
            }
        }
    }

    close_stream(&stream);
    for (int i = 0; i < num_inputs; i++) {
        if (inputs[i].fd >= 0) close(inputs[i].fd);
    }
    fprintf(stderr, "aaudio_mixer: exited cleanly\n");
    return 0;
}
