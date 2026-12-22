#include "render.h"
#include <assert.h>
#include <stdio.h>

int main(void) {
    Scene s = {.effect = LED_STEADY, .started_ms = 10, .brightness = 100, .count = 1,
               .colors = {0xff00ff}};
    Frame f = render(&s, 123456789);
    assert(f.mask == 5 && f.next_us == 0);
    s.effect = LED_OFF;
    assert(!render(&s, 10000).mask && !render(&s, 10000).next_us);
    s.effect = LED_SLOW;
    s.period_ms = 2000;
    assert(render(&s, 10000).next_us == 1010000);
    assert(render(&s, 1009999).mask == 5);
    assert(render(&s, 1010000).mask == 0 && render(&s, 1010000).next_us == 2010000);
    s.effect = LED_FAST;
    s.period_ms = 401;
    assert(render(&s, 210499).mask == 5 && render(&s, 210500).mask == 0);
    assert(render(&s, 411000).mask == 5);
    s.brightness = 50;
    assert(render(&s, 10000).next_us == 12500 && render(&s, 12500).mask == 0);
    assert(render(&s, 210001).next_us == 210500);
    s.effect = LED_BREATHE;
    s.brightness = 100;
    s.period_ms = 4000;
    assert(render(&s, 10000).mask == 0);
    assert(render(&s, 1010000).next_us == 1012500);
    assert(render(&s, 2014999).mask == 5);
    assert(render(&s, 3012500).mask == 0);
    assert(render(&s, 4010000).mask == 0);
    s.effect = LED_GRADIENT;
    s.count = 3;
    s.colors[0] = 0xff0000;
    s.colors[1] = 0x00ff00;
    s.colors[2] = 0x0000ff;
    s.period_ms = 3000;
    assert(render(&s, 10000).mask == 4);
    assert(render(&s, 510000).mask == 4 && render(&s, 512500).mask == 2);
    assert(render(&s, 1010000).mask == 2);
    assert(render(&s, 2010000).mask == 1);
    assert(render(&s, 2510000).mask == 1 && render(&s, 2512500).mask == 4);
    assert(render(&s, 3010000).mask == 4);
    unsigned wakes = 0;
    for (uint64_t t = 10000; t < 3010000;) {
        f = render(&s, t);
        assert(f.mask == 1 || f.mask == 2 || f.mask == 4);
        assert(f.next_us > t);
        t = f.next_us;
        ++wakes;
    }
    assert(wakes <= 1200);
    s.colors[1] = 0x12ff34;
    assert(render(&s, 1010000).mask == 7 && render(&s, 1012500).mask == 2);
    for (int effect = LED_OFF; effect <= LED_GRADIENT; ++effect) {
        s.effect = (Effect)effect;
        s.period_ms = effect < LED_SLOW ? 0 : 3007;
        for (unsigned level = 1; level <= 100; level += 9) {
            s.brightness = level;
            for (uint64_t now = 10000; now < 10000000; now += 517) {
                f = render(&s, now);
                assert(f.mask <= 7 && (!f.next_us || f.next_us > now));
                if (f.next_us) assert(render(&s, f.next_us - 1).mask == f.mask);
            }
        }
    }
    s = (Scene){.effect=LED_BREATHE, .brightness=1, .period_ms=4000, .count=1};
    assert(render(&s, 7777).next_us == 0);
    s.colors[0] = 0x808080;
    assert(render(&s, 0).mask == 0);
    assert(render(&s, 2000200).mask == 7);
    s.effect = LED_STEADY;
    s.colors[0] = 0x010000;
    assert(render(&s, 200).mask == 4 && render(&s, 301).mask == 0);
    s.colors[0] = 0xff0000;
    assert(render(&s, 0).next_us == 325);
    s.brightness = 2;
    assert(render(&s, 0).next_us == 350);
    s.brightness = 100;
    s.colors[1] = 0xff0000;
    s.count = 2;
    s.effect = LED_GRADIENT;
    assert(render(&s, 1919).mask == 4 && !render(&s, 1919).next_us);
    puts("render tests OK");
}
