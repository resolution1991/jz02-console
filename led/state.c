#include "state.h"

#include <inttypes.h>
#include <stdio.h>
#include <string.h>

#define LEN(a) (sizeof(a) / sizeof((a)[0]))

static const struct {
    const char *name;
    unsigned min_ms, max_ms;
} effects[] = {
    [LED_OFF]      = {"off",          0,     0},
    [LED_STEADY]   = {"steady",       0,     0},
    [LED_SLOW]     = {"slow",       800, 10000},
    [LED_FAST]     = {"fast",       200,   799},
    [LED_BREATHE]  = {"breathe",   1000, 30000},
    [LED_GRADIENT] = {"gradient",  1500, 60000},
};

void state_init(State *s, uint32_t rgb) {
    rgb &= 0xFFFFFF;
    *s = (State){.fallback = {
        .source = "default", .effect = rgb ? LED_STEADY : LED_OFF,
        .brightness = 100, .count = 1, .colors = {rgb}
    }};
}

const Scene *state_active(State *s, uint64_t now_ms) {
    const Scene *best = &s->fallback;
    size_t keep = 0;
    for (size_t i = 0; i < s->count; ++i) {
        uint64_t expiry = s->scenes[i].expires_ms;
        if (expiry && expiry <= now_ms)
            continue;
        if (i != keep)
            s->scenes[keep] = s->scenes[i];
        /* Stable compaction preserves submission order for equal priorities. */
        if (s->scenes[keep].priority >= best->priority)
            best = &s->scenes[keep];
        ++keep;
    }
    s->count = keep;
    return best;
}

uint64_t state_deadline(const State *s) {
    uint64_t next = 0;
    for (size_t i = 0; i < s->count; ++i) {
        uint64_t expiry = s->scenes[i].expires_ms;
        if (expiry && (!next || expiry < next))
            next = expiry;
    }
    return next;
}

/* Only set shares a slot across a reserved prefix. A delayed clear must
   still match the full name so it cannot cancel a newer group member. */
static void remove_source(State *s, const char *source, bool match_group) {
    static const char *const groups[] = {"auto-", "job-", "msg-"};
    size_t length = strlen(source) + 1; /* Include the NUL for exact matches. */
    if (match_group) {
        for (size_t i = 0; i < LEN(groups); ++i) {
            size_t prefix = strlen(groups[i]);
            if (strncmp(source, groups[i], prefix) == 0) {
                length = prefix;
                break;
            }
        }
    }
    for (size_t i = 0; i < s->count; ++i) {
        if (strncmp(s->scenes[i].source, source, length) == 0) {
            --s->count;
            if (i < s->count)
                memmove(&s->scenes[i], &s->scenes[i + 1],
                        (s->count - i) * sizeof(Scene));
            return;
        }
    }
}

static bool source_ok(const char *p) {
    if (*p < 'a' || *p > 'z' || strlen(p) >= sizeof(((Scene *)0)->source)
        || strcmp(p, "default") == 0)
        return false;
    return p[strspn(p, "abcdefghijklmnopqrstuvwxyz0123456789_-")] == '\0';
}

static bool number(const char *p, unsigned limit, unsigned *result) {
    unsigned value = 0;
    if (!*p)
        return false;
    for (; *p; ++p) {
        unsigned d = (unsigned)(*p - '0');
        if (d > 9 || d > limit || value > (limit - d) / 10)
            return false;
        value = value * 10 + d;
    }
    *result = value;
    return true;
}

static bool color(const char *p, uint32_t *result) {
    uint32_t rgb = 0;
    if (strlen(p) != 6)
        return false;
    for (; *p; ++p) {
        rgb <<= 4;
        if (*p >= '0' && *p <= '9')
            rgb |= *p - '0';
        else if (*p >= 'A' && *p <= 'F')
            rgb |= *p - 'A' + 10;
        else if (*p >= 'a' && *p <= 'f')
            rgb |= *p - 'a' + 10;
        else
            return false;
    }
    *result = rgb;
    return true;
}

static bool parse_scene(Scene *x, char **args, size_t n, uint64_t now_ms) {
    unsigned duration;
    if (!number(args[2], 255, &x->priority) || x->priority == 0
        || !number(args[3], 86400000, &duration) || (duration && duration < 100)
        || duration > UINT64_MAX - now_ms
        || !number(args[6], 100, &x->brightness) || x->brightness == 0)
        return false;
    size_t k = 0;
    while (k < LEN(effects) && strcmp(args[4], effects[k].name) != 0)
        ++k;
    if (k == LEN(effects) || !number(args[5], effects[k].max_ms, &x->period_ms)
        || x->period_ms < effects[k].min_ms)
        return false;
    x->effect = (Effect)k;
    x->count = (unsigned)(n - 7);
    if (x->effect == LED_GRADIENT ? x->count < 2 : x->count != 1)
        return false;
    for (unsigned i = 0; i < x->count; ++i)
        if (!color(args[7 + i], &x->colors[i]))
            return false;
    if (x->effect == LED_OFF && (x->brightness != 100 || x->colors[0] != 0))
        return false;
    memcpy(x->source, args[1], strlen(args[1]) + 1);
    x->started_ms = now_ms;
    x->expires_ms = duration ? now_ms + duration : 0;
    return true;
}

const char *state_command(State *s, const char *line, bool root, uint64_t now_ms) {
    char buf[256], *args[7 + LEN(((Scene *)0)->colors)];
    size_t n = 0;
    if (!line || strlen(line) >= sizeof(buf))
        return "invalid";
    memcpy(buf, line, strlen(line) + 1);
    char *p = buf;
    while (p) {
        if (!*p || *p == ' ' || n == LEN(args))
            return "invalid";
        args[n++] = p;
        p = strchr(p, ' ');
        if (p)
            *p++ = '\0';
    }

    if (n == 1 && strcmp(args[0], "status") == 0) {
        state_active(s, now_ms);
        return NULL;
    }
    if (n == 1 && strcmp(args[0], "reset") == 0) {
        state_active(s, now_ms);
        remove_source(s, "manual", false);
        remove_source(s, "preview", false);
        return NULL;
    }
    if (n < 2 || !source_ok(args[1]))
        return "invalid";
    if (n == 2 && strcmp(args[0], "clear") == 0) {
        if (!root)
            return "forbidden";
        state_active(s, now_ms);
        remove_source(s, args[1], false);
        return NULL;
    }
    Scene x = {0};
    if (n < 8 || strcmp(args[0], "set") != 0 || !parse_scene(&x, args, n, now_ms))
        return "invalid";
    bool manual = strcmp(x.source, "manual") == 0;
    bool preview = strcmp(x.source, "preview") == 0;
    if ((manual && (x.priority != 10 || x.expires_ms))
        || (preview && (x.priority != 200 || !x.expires_ms || x.expires_ms - now_ms != 10000))
        || (!manual && !preview && !root))
        return "forbidden";

    /* Validation and authorization are complete. Any removal guarantees
       a free slot, so a rejected set leaves all live scenes intact. */
    state_active(s, now_ms);
    remove_source(s, x.source, true);
    if (manual)
        remove_source(s, "preview", false);
    if (s->count == LEN(s->scenes))
        return "full";
    x.serial = ++s->serial;
    s->scenes[s->count++] = x;
    return NULL;
}

static bool describe(const Scene *x, uint64_t now_ms, char *out, size_t size) {
    char colors[9 * LEN(x->colors)];
    size_t used = 0;
    for (unsigned i = 0; i < x->count; ++i) {
        int n = snprintf(colors + used, sizeof(colors) - used, "%s\"%06" PRIX32 "\"",
                         i ? "," : "", x->colors[i]);
        if (n < 0 || (size_t)n >= sizeof(colors) - used)
            return false;
        used += (size_t)n;
    }
    int n = snprintf(out, size,
                     "{\"source\":\"%s\",\"priority\":%u,\"remaining_ms\":%" PRIu64
                     ",\"effect\":\"%s\",\"period_ms\":%u,\"brightness\":%u,\"colors\":[%s]}",
                     x->source, x->priority, x->expires_ms ? x->expires_ms - now_ms : 0,
                     effects[x->effect].name, x->period_ms, x->brightness, colors);
    return n >= 0 && (size_t)n < size;
}

bool state_json(State *s, uint64_t now_ms, char *out, size_t size) {
    char active[320], manual[320] = "null";
    if (!describe(state_active(s, now_ms), now_ms, active, sizeof(active)))
        return false;
    for (size_t i = 0; i < s->count; ++i) {
        const Scene *x = &s->scenes[i];
        if (strcmp(x->source, "manual") == 0 && !describe(x, now_ms, manual, sizeof(manual)))
            return false;
    }
    int n = snprintf(out, size, "{\"ok\":true,\"active\":%s,\"manual\":%s}", active, manual);
    return n >= 0 && (size_t)n < size;
}
