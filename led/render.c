#include "render.h"

/* Integer smoothstep (3x² - 2x³), scaled to 0..10000. */
static unsigned ease(uint64_t position, unsigned span) {
    uint64_t x = position * 10000 / span;
    return (unsigned)(x * x * (30000 - 2 * x) / 100000000);
}

static bool basic(unsigned rgb) {
    for (unsigned i = 0; i < 3; ++i, rgb >>= 8)
        if ((rgb & 255) != 0 && (rgb & 255) != 255) return false;
    return true;
}

static unsigned bits(unsigned rgb) {
    return (rgb & 0xff0000 ? 4 : 0) | (rgb & 0xff00 ? 2 : 0) | (rgb & 0xff ? 1 : 0);
}

/* On this board 50..100 us pulses are often lost to scheduler latency. Map
 * the lowest 12% of non-black keyframes to a 6..12% peak. Preserve the
 * component ratios and apply the breathing envelope AFTER this correction,
 * so a fade still reaches black. Scale is in 1/256 us per color unit. */
static unsigned scale(unsigned rgb, unsigned brightness) {
    unsigned peak = 0;
    for (unsigned i = 0; i < 3; ++i, rgb >>= 8)
        if ((rgb & 255) > peak) peak = rgb & 255;
    if (!peak) return 0;
    unsigned top = (peak * brightness * PWM_US + 12750) / 25500;
    if (top < 600) top = 300 + top / 2;
    return (top * 256 + peak / 2) / peak;
}

static unsigned quantize(unsigned width) {
    if (width < 150) return width < 75 ? 0 : 150;
    if (width > PWM_US - 150) return width > PWM_US - 75 ? PWM_US : PWM_US - 150;
    return width;
}

static bool uniform(const Scene *s) {
    for (unsigned i = 1; i < s->count; ++i)
        if (s->colors[i] != s->colors[0]) return false;
    return true;
}

/* Absolute phase also applies on resuming an interrupted lower-priority scene.
 * A late wake jumps to the current output, never replays a backlog of edges. */
Frame render(const Scene *s, uint64_t now_us) {
    Frame out = {0, 0};
    unsigned a = s->colors[0], b = a, mix = 0, envelope = 10000;
    Effect effect = s->effect;
    if (effect == LED_GRADIENT && uniform(s)) effect = LED_STEADY;
    if (effect == LED_OFF || (!a && effect != LED_GRADIENT)) return out;
    uint64_t elapsed = now_us - s->started_ms * 1000;
    unsigned period = s->period_ms * 1000;
    unsigned offset = (unsigned)(elapsed % PWM_US);
    unsigned phase = period ? (unsigned)((elapsed - offset) % period) : 0;
    if (effect == LED_SLOW || effect == LED_FAST) {
        unsigned pos = (unsigned)(elapsed % period);
        if (pos >= period / 2) return (Frame){0, now_us + period - pos};
        out.next_us = now_us + period / 2 - pos;
    } else if (effect == LED_BREATHE) {
        unsigned distance = phase < period / 2 ? phase : period - phase;
        envelope = ease(distance, period / 2);
        out.next_us = now_us + PWM_US - offset;
    } else if (effect == LED_GRADIENT) {
        unsigned step = phase * s->count;
        unsigned index = step / period;
        a = s->colors[index];
        b = s->colors[(index + 1) % s->count];
        mix = ease(step % period, period);
        out.next_us = now_us + PWM_US - offset;
    }
    /* Put incoming basic colors at the end of the PWM frame. Both
     * transitions share a wakeup and avoid an all-dark gap. */
    if (effect == LED_GRADIENT && s->brightness == 100 && basic(a) && basic(b)) {
        unsigned edge = quantize(PWM_US * (10000 - mix) / 10000);
        out.mask = bits(offset < edge ? a : b);
        if (offset < edge && a != b) out.next_us = now_us - offset + edge;
        return out;
    }
    unsigned sa = scale(a, s->brightness), sb = a == b ? sa : scale(b, s->brightness);
    for (unsigned i = 0; i < 3; ++i, a >>= 8, b >>= 8) {
        uint64_t level = (uint64_t)(a & 255) * sa * (10000 - mix) +
                         (uint64_t)(b & 255) * sb * mix;
        const uint64_t divisor = 256ull * 10000 * 10000;
        unsigned width = quantize((unsigned)((level * envelope + divisor / 2) / divisor));
        if (width > offset) out.mask |= 1u << i;
        if (width > 0 && width < PWM_US) {
            uint64_t edge = now_us - offset + (width > offset ? width : PWM_US);
            if (!out.next_us || edge < out.next_us) out.next_us = edge;
        }
    }
    return out;
}
