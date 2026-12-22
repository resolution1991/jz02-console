#ifndef JZ02_LED_RENDER_H
#define JZ02_LED_RENDER_H

#include "state.h"

/* Bits 2, 1, 0 drive red, green, blue. No deadline means a static output. */
typedef struct {
    unsigned mask;
    uint64_t next_us;
} Frame;

#define PWM_US 5000u
Frame render(const Scene *scene, uint64_t now_us);
#endif
