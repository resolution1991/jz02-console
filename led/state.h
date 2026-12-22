#ifndef JZ02_LED_STATE_H
#define JZ02_LED_STATE_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

typedef enum { LED_OFF, LED_STEADY, LED_SLOW, LED_FAST, LED_BREATHE, LED_GRADIENT } Effect;

typedef struct {
    char source[32];
    unsigned priority;
    uint64_t expires_ms, started_ms, serial;
    Effect effect;
    unsigned period_ms, brightness, count;
    uint32_t colors[8];
} Scene;

typedef struct {
    Scene fallback;
    Scene scenes[16];   /* oldest to newest, no duplicate sources */
    size_t count;
    uint64_t serial;
} State;

/* All timestamps use the same monotonic clock. A zero expiry means indefinite. */
void state_init(State *s, uint32_t rgb);
/* Borrowed result. Copy it before the next mutation if comparing transitions. */
const Scene *state_active(State *s, uint64_t now_ms);
uint64_t state_deadline(const State *s);
/* One NUL-terminated command without newline. NULL means success. */
const char *state_command(State *s, const char *line, bool root, uint64_t now_ms);
bool state_json(State *s, uint64_t now_ms, char *out, size_t size);

#endif
