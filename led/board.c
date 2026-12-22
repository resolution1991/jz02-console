#define _GNU_SOURCE
#include "board.h"
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <string.h>
#include <sys/file.h>
#include <unistd.h>

#define ROOT "/sys/devices/platform/leds"
#define DT "/sys/firmware/devicetree/base"
#define SAVED "/run/jz02-led/original"

/* This controller also owns SIM selection. Never construct paths from input. */
static const struct {
    const char *dir, *node, *function;
    unsigned pin;
} channels[] = {
    {ROOT "/leds/red:power", "led-r", "power", 8},
    {ROOT "/leds/green:wlan", "led-g", "wlan", 6},
    {ROOT "/leds/blue:wan", "led-b", "wan", 7}
};

static ssize_t read_attr(const char *base, const char *attr, void *data, size_t len) {
    char path[256];
    int n = snprintf(path, sizeof(path), "%s/%s", base, attr);
    if (n < 0 || (size_t)n >= sizeof(path)) return -1;
    int fd = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
    if (fd < 0) return -1;
    ssize_t count = read(fd, data, len);
    close(fd);
    return count;
}

static bool trigger_free(unsigned i) {
    char trigger[4096];
    ssize_t n = read_attr(channels[i].dir, "trigger", trigger, sizeof(trigger)-1);
    if (n <= 0) return false;
    trigger[n] = 0;
    return strstr(trigger, "[none]") != NULL;
}

static bool match_channel(unsigned i, const unsigned char controller[4]) {
    char node[128], match[128], uevent[512] = {0}, text[64];
    unsigned char spec[13], color[5];
    snprintf(node, sizeof(node), DT "/leds/%s", channels[i].node);
    snprintf(match, sizeof(match), "OF_FULLNAME=/leds/%s\n", channels[i].node);
    return read_attr(channels[i].dir, "uevent", uevent, sizeof(uevent)-1) > 0 &&
           strstr(uevent, match) &&
           read_attr(node, "function", text, sizeof(text)) == (ssize_t)strlen(channels[i].function)+1 &&
           !memcmp(text, channels[i].function, strlen(channels[i].function)+1) &&
           read_attr(node, "color", color, sizeof(color)) == 4 &&
           !memcmp(color, "\0\0\0", 3) && color[3] == i+1 &&
           read_attr(node, "gpios", spec, sizeof(spec)) == 12 &&
           !memcmp(spec, controller, 4) && !memcmp(spec+4, "\0\0\0", 3) &&
           spec[7] == channels[i].pin && !memcmp(spec+8, "\0\0\0\0", 4) &&
           read_attr(channels[i].dir, "max_brightness", text, sizeof(text)) == 2 &&
           !memcmp(text, "1\n", 2) && trigger_free(i);
}

static int read_level(int fd) {
    char data[3];
    return pread(fd, data, sizeof(data), 0) == 2 && data[1] == '\n' &&
        (data[0] == '0' || data[0] == '1') ? data[0]-'0' : -1;
}

bool board_check(const Board *b) {
    for (unsigned i = 0; i < 3; ++i)
        if (!trigger_free(i) || read_level(b->fd[i]) != (int)((b->mask >> (2-i)) & 1))
            return false;
    return true;
}

/* Called once on acquisition, and by systemd on abnormal exit. */
bool board_open(Board *b, bool recovery) {
    *b = (Board){0};
    char path[256], data[128] = {0};
    unsigned char handle[5];
    b->lock = open(ROOT, O_RDONLY | O_DIRECTORY | O_CLOEXEC);
    if (b->lock < 0 || flock(b->lock, LOCK_EX | LOCK_NB) < 0 ||
        read_attr(DT, "compatible", data, sizeof(data)) < (ssize_t)sizeof("thwc,jz02v10") ||
        memcmp(data, "thwc,jz02v10", sizeof("thwc,jz02v10")) ||
        read_attr(ROOT, "uevent", data, sizeof(data)) < 17 ||
        memcmp(data, "DRIVER=leds-gpio\n", 17) ||
        read_attr(DT "/soc@0/pinctrl@1000000", "phandle", handle, sizeof(handle)) != 4)
        return false;
    for (unsigned i = 0; i < 3; ++i) {
        if (!match_channel(i, handle)) return false;
        snprintf(path, sizeof(path), "%s/brightness", channels[i].dir);
        b->fd[i] = open(path, O_RDWR | O_CLOEXEC | O_NOFOLLOW);
        int level = read_level(b->fd[i]);
        if (level < 0) return false;
        b->mask |= (unsigned)level << (2-i);
    }
    b->original = b->mask;
    if (recovery || access(SAVED, F_OK) == 0) {
        if (read_attr("/run/jz02-led", "original", data, sizeof(data)) != 1 ||
            data[0] < '0' || data[0] > '7') return false;
        b->saved = true;
        b->original = (unsigned)(data[0] - '0');
        if (!board_restore(b)) return false;
    }
    return true;
}

static bool save_original(Board *b) {
    int fd = open(SAVED, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC | O_NOFOLLOW, 0600);
    if (fd < 0) return false;
    char digit = (char)('0' + b->original);
    bool ok = write(fd, &digit, 1) == 1;
    if (close(fd) || !ok) {
        unlink(SAVED);
        return false;
    }
    return b->saved = true;
}

bool board_drive(Board *b, unsigned mask) {
    if (mask == b->mask) return true;
    if (!b->saved && !save_original(b)) return false;
    bool ok = true;
    for (unsigned i = 0; i < 3; ++i) {
        unsigned bit = 4u >> i;
        if (!((mask ^ b->mask) & bit)) continue;
        if (pwrite(b->fd[i], mask & bit ? "1\n" : "0\n", 2, 0) == 2) {
            b->mask ^= bit;
            b->writes++;
        } else {
            ok = false;
        }
    }
    return ok;
}

bool board_restore(Board *b) {
    if (!b->saved) return true;
    /* Refuse to overwrite channels taken over by another controller. */
    if (!board_check(b) || !board_drive(b, b->original) || !board_check(b) || unlink(SAVED))
        return false;
    b->saved = false;
    return true;
}
