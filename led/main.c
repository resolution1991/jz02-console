#define _GNU_SOURCE
#include "board.h"
#include "render.h"

#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/socket.h>
#include <sys/time.h>
#include <sys/un.h>
#include <time.h>
#include <unistd.h>

#define ADDRESS "/run/jz02-led.sock"
#define CLIENTS 8
#define IDLE_US 15000000u
#define INPUT_US 1000000u

static volatile sig_atomic_t stopping;

static void stop(int sig) {
    (void)sig;
    stopping = 1;
}

static uint64_t clock_us(void) {
    struct timespec t;
    if (clock_gettime(CLOCK_MONOTONIC, &t) != 0) abort();
    return (uint64_t)t.tv_sec * 1000000 + t.tv_nsec / 1000;
}

static uint64_t sooner(uint64_t a, uint64_t b) {
    return !a || (b && b < a) ? b : a;
}

static uint32_t rgb(unsigned mask) {
    return ((mask & 4) ? 0xff0000 : 0) | ((mask & 2) ? 0xff00 : 0) |
           ((mask & 1) ? 0xff : 0);
}

static const char *command(int fd, State *s, uint64_t now_ms) {
    char request[256];
    struct ucred peer;
    socklen_t len = sizeof(peer);
    if (getsockopt(fd, SOL_SOCKET, SO_PEERCRED, &peer, &len) || len != sizeof(peer))
        return "forbidden";
    ssize_t n = recv(fd, request, sizeof(request), MSG_TRUNC);
    if (n <= 0 || (size_t)n >= sizeof(request) || memchr(request, 0, (size_t)n))
        return "invalid";
    request[n] = 0;
    return state_command(s, request, peer.uid == 0, now_ms);
}

/* A connection contains exactly one packet. The socket unit limits connection
 * permission to root and jz02-console. Only root can publish system events. */
static bool transact(int fd, Board *b, State *s) {
    char reply[1024];
    uint64_t now = clock_us();
    const char *error = command(fd, s, now / 1000);
    bool healthy = true;
    if (!error) {
        Frame frame = render(state_active(s, now / 1000), now);
        healthy = board_check(b) && board_drive(b, frame.mask) && board_check(b);
        if (!healthy) error = "hardware";
        else if (!state_json(s, now / 1000, reply, sizeof(reply))) error = "internal";
    }
    if (error)
        snprintf(reply, sizeof(reply), "{\"ok\":false,\"error\":\"%s\"}", error);
    (void)send(fd, reply, strlen(reply), MSG_NOSIGNAL);
    return healthy;
}

static bool dispatch(int listener, Board *b, const sigset_t *waitmask) {
    State state;
    state_init(&state, rgb(b->original));
    struct pollfd fds[1 + CLIENTS];
    uint64_t timeout[1 + CLIENTS] = {0};
    for (int i = 0; i <= CLIENTS; ++i)
        fds[i] = (struct pollfd){.fd = i ? -1 : listener, .events = POLLIN};

    uint64_t idle = 0, timer = 0;
    while (!stopping) {
        uint64_t now = clock_us();
        const Scene *scene = state_active(&state, now / 1000);
        /* At minimum CPU frequency a wakeup can take longer than a dim
         * pulse. Still emit its leading edge once, with no catch-up loop.
         * All following edges keep their absolute deadlines. */
        uint64_t start = scene->started_ms * 1000;
        bool frame_start = timer && timer >= start && now - timer < PWM_US / 5 &&
                           (timer - start) % PWM_US == 0;
        Frame frame = render(scene, frame_start ? timer : now);
        timer = 0;
        if (!board_drive(b, frame.mask)) return false;
        uint64_t next = sooner(frame.next_us, state_deadline(&state) * 1000);
        int free_slot = 0, nfds = 1;
        for (int i = 1; i <= CLIENTS; ++i) {
            if (fds[i].fd >= 0 && now >= timeout[i]) {
                close(fds[i].fd);
                fds[i].fd = -1;
            }
            if (fds[i].fd < 0) {
                if (!free_slot) free_slot = i;
            } else {
                nfds = i + 1;
                next = sooner(next, timeout[i]);
            }
        }
        fds[0].fd = free_slot ? listener : -1;
        if (!state.count && !next) {
            if (!idle) idle = now + IDLE_US;
            if (now >= idle) break;
            next = idle;
        } else idle = 0;

        /* Sleep through a constant level, wake only for a changed GPIO,
         * command or expiry. Block signals outside ppoll to avoid lost stops. */
        now = clock_us();
        uint64_t wait = next > now ? next - now : 0;
        struct timespec ts = {(time_t)(wait / 1000000), (long)(wait % 1000000) * 1000};
        int n = ppoll(fds, nfds, next ? &ts : NULL, waitmask);
        if (n < 0 && errno == EINTR) continue;
        if (n < 0 || (fds[0].revents & (POLLERR | POLLNVAL | POLLHUP))) return false;
        if (!n) {
            timer = next;
            continue;
        }
        for (int i = 1; i < nfds; ++i) {
            if (!fds[i].revents) continue;
            if ((fds[i].revents & POLLIN) && !transact(fds[i].fd, b, &state)) return false;
            close(fds[i].fd);
            fds[i].fd = -1;
        }
        if (fds[0].revents & POLLIN) {
            int fd = accept4(listener, NULL, NULL, SOCK_NONBLOCK | SOCK_CLOEXEC);
            if (fd >= 0) {
                fds[free_slot].fd = fd;
                timeout[free_slot] = clock_us() + INPUT_US;
            } else if (errno != EAGAIN && errno != EINTR && errno != ECONNABORTED) {
                return false;
            }
        }
    }
    return true;
}

static int serve(void) {
    int type;
    socklen_t len = sizeof(type);
    if (getsockopt(3, SOL_SOCKET, SO_TYPE, &type, &len) || type != SOCK_SEQPACKET ||
        fcntl(3, F_SETFL, O_NONBLOCK)) {
        fputs("expected jz02-led.socket on fd 3\n", stderr);
        return 1;
    }
    struct sigaction action = {.sa_handler = stop};
    sigemptyset(&action.sa_mask);
    sigset_t blocked, previous;
    sigemptyset(&blocked);
    sigaddset(&blocked, SIGTERM);
    sigaddset(&blocked, SIGINT);
    sigaddset(&blocked, SIGHUP);
    if (sigaction(SIGTERM, &action, NULL) || sigaction(SIGINT, &action, NULL) ||
        sigaction(SIGHUP, &action, NULL) || sigprocmask(SIG_BLOCK, &blocked, &previous))
        return 1;
    /* No realtime scheduling or busy loops. */
    (void)prctl(PR_SET_TIMERSLACK, 10000UL, 0, 0, 0);
    Board b;
    if (!board_open(&b, false)) {
        fputs("board mismatch, busy GPIOs or unsupported trigger\n", stderr);
        return 1;
    }
    bool ok = dispatch(3, &b, &previous);
    if (!board_restore(&b) || !ok) {
        fputs("LED control or restore failed\n", stderr);
        return 1;
    }
    return 0;
}

static int client(int argc, char **argv) {
    char packet[256], answer[4096];
    size_t used = 0;
    for (int i = 1; i < argc; ++i) {
        int n = snprintf(packet + used, sizeof(packet) - used, "%s%s", i > 1 ? " " : "", argv[i]);
        if (n < 0 || (size_t)n >= sizeof(packet) - used) return 2;
        used += (size_t)n;
    }
    struct sockaddr_un addr = {.sun_family = AF_UNIX, .sun_path = ADDRESS};
    int fd = socket(AF_UNIX, SOCK_SEQPACKET | SOCK_CLOEXEC, 0);
    struct timeval timeout = {.tv_sec = 3};
    if (fd < 0 || setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &timeout, sizeof(timeout)) ||
        setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &timeout, sizeof(timeout)) ||
        connect(fd, (struct sockaddr *)&addr, sizeof(addr)) ||
        send(fd, packet, used, MSG_NOSIGNAL) != (ssize_t)used) {
        perror("jz02-led");
        return 1;
    }
    ssize_t n = recv(fd, answer, sizeof(answer), MSG_TRUNC);
    if (n <= 0 || (size_t)n >= sizeof(answer)) {
        fputs("missing LED service response\n", stderr);
        return 1;
    }
    answer[n] = 0;
    puts(answer);
    return strncmp(answer, "{\"ok\":true,", 11) ? 2 : 0;
}

int main(int argc, char **argv) {
    if (argc == 2 && !strcmp(argv[1], "serve")) return serve();
    if (argc == 2 && !strcmp(argv[1], "recover")) {
        if (access("/run/jz02-led/original", F_OK) != 0) return errno != ENOENT;
        Board b;
        return !board_open(&b, true);
    }
    if (argc < 2 || !strcmp(argv[1], "--help")) {
        puts("jz02-led status | reset | clear SOURCE\n"
             "jz02-led set SOURCE PRIORITY DURATION_MS EFFECT PERIOD_MS BRIGHTNESS RRGGBB...\n"
             "  EFFECT: off, steady, slow, fast, breathe, gradient");
        return argc < 2 ? 2 : 0;
    }
    return client(argc, argv);
}
