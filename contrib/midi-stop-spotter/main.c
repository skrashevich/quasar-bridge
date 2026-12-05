/* Firmware command-spotter ABI documented in Morvex885/pulsar, docs/hardware.md. */
#include <dlfcn.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>

#define LIBS "/system/vendor/quasar/libs/"
#define COMMAND_MODEL "/system/vendor/quasar/spotter_models/command"
#define STOP_MODEL "/data/opt/quasar-bridge/stop-spotter-model"

int main(void) {
    (void)dlopen(LIBS "libiconv.so", RTLD_NOW | RTLD_GLOBAL);
    if (!dlopen(LIBS "libtflite.so", RTLD_NOW | RTLD_GLOBAL)) {
        fprintf(stderr, "Cannot load the firmware TFLite library: %s\n", dlerror());
        return 1;
    }
    void *lib = dlopen(LIBS "libyandex_evil.so", RTLD_NOW | RTLD_GLOBAL);
    if (!lib) {
        fprintf(stderr, "Cannot load the firmware spotter library: %s\n", dlerror());
        return 1;
    }

    void *(*read_config)(const char *, void **) = dlsym(lib, "spotter_conf_read");
    long (*channel_count)(void *, long, void **) = dlsym(lib, "spotter_conf_get_required_channel_count");
    void *(*create)(void *, int, int, const int *, bool, void **) = dlsym(lib, "spotter_create_multichannel");
    void (*submit)(void *, const void *, size_t, void **) = dlsym(lib, "spotter_submit_raw_data");
    int (*next)(void *, void **) = dlsym(lib, "spotter_get_next_event");
    const char *(*phrase)(void *, void **) = dlsym(lib, "spotter_get_current_phrase");
    if (!read_config || !channel_count || !create || !submit || !next || !phrase) {
        fputs("The firmware spotter ABI is incomplete.\n", stderr);
        return 1;
    }

    void *error = NULL;
    const char *model = access(STOP_MODEL "/flags.txt", R_OK) == 0 ? STOP_MODEL : COMMAND_MODEL;
    void *config = read_config(model, &error);
    if (!config || error) {
        fputs("Cannot load the firmware command model.\n", stderr);
        return 1;
    }
    for (long channel = 0; channel < 6; channel++) {
        if (channel_count(config, channel, &error) != (channel == 0 ? 1 : 0) || error) {
            fputs("The firmware command model does not accept a single omni channel.\n", stderr);
            return 1;
        }
    }
    const int omni = 0;
    void *spotter = create(config, 16000, 1, &omni, false, &error);
    if (!spotter || error) {
        fputs("Cannot initialize the firmware command spotter.\n", stderr);
        return 1;
    }

    int16_t pcm[320];
    size_t samples;
    while ((samples = fread(pcm, sizeof(pcm[0]), 320, stdin)) != 0) {
        /* Midi's echo-cancelled loopback is quiet (a few dozen PCM counts). */
        int peak = 1;
        for (size_t i = 0; i < samples; i++) {
            int magnitude = pcm[i] < 0 ? -(int)pcm[i] : pcm[i];
            if (magnitude > peak) peak = magnitude;
        }
        int gain = INT16_MAX / peak;
        if (gain > 16) gain = 16;
        if (gain > 1) {
            for (size_t i = 0; i < samples; i++) pcm[i] *= gain;
        }
        submit(spotter, pcm, samples * sizeof(pcm[0]), &error);
        if (error) return 1;
        for (int i = 0; i < 16; i++) {
            int event = next(spotter, &error);
            if (error) return 1;
            if (event <= 0 || event > 9 || event == 4 || event == 7 || event == 9) break;
            if (event != 2 && event != 5) continue;
            const char *word = phrase(spotter, &error);
            if (error) return 1;
            if (word && (!strcmp(word, "стоп") || !strcmp(word, "хватит"))) {
                puts("stop");
                return 0;
            }
        }
    }
    return ferror(stdin) ? 1 : 0;
}
