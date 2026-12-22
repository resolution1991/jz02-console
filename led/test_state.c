#include "state.h"

#include <assert.h>
#include <stdio.h>
#include <string.h>

#define MANUAL "set manual 10 0 steady 0 100 00ff08"
#define PREVIEW "set preview 200 10000 breathe 4000 75 0000ff"

static void rejected(State *s, const char *line, bool root, uint64_t now, const char *error) {
    unsigned char before[sizeof(*s)];
    memcpy(before, s, sizeof(*s));
    const char *actual = state_command(s, line, root, now);
    assert(actual && strcmp(actual, error) == 0);
    assert(memcmp(before, s, sizeof(*s)) == 0);
}

static void selected(State *s, uint64_t now, const char *source, uint64_t started) {
    const Scene *x = state_active(s, now);
    assert(strcmp(x->source, source) == 0);
    assert(x->started_ms == started);
}

static void test_default_and_json(void) {
    State s;
    char data[1024];
    state_init(&s, 0);
    const Scene *x = state_active(&s, 0);
    assert(x->effect == LED_OFF && x->colors[0] == 0 && x->serial == 0);
    state_init(&s, 0xFF0000);
    assert(!state_command(&s, "status", false, 10));
    assert(state_deadline(&s) == 0);
    assert(state_json(&s, 10, data, sizeof(data)));
    assert(strcmp(data, "{\"ok\":true,\"active\":{\"source\":\"default\",\"priority\":0,"
                        "\"remaining_ms\":0,\"effect\":\"steady\",\"period_ms\":0,\"brightness\":100,"
                        "\"colors\":[\"FF0000\"]},\"manual\":null}") == 0);
    size_t length = strlen(data);
    assert(!state_json(&s, 10, data, length));
    assert(state_json(&s, 10, data, length + 1));
    assert(!state_command(&s, MANUAL, false, 10));
    assert(!state_command(&s, PREVIEW, false, 21));
    assert(state_json(&s, 30, data, sizeof(data)));
    assert(strcmp(data, "{\"ok\":true,\"active\":{\"source\":\"preview\",\"priority\":200,"
                        "\"remaining_ms\":9991,\"effect\":\"breathe\",\"period_ms\":4000,"
                        "\"brightness\":75,\"colors\":[\"0000FF\"]},\"manual\":{\"source\":\"manual\","
                        "\"priority\":10,\"remaining_ms\":0,\"effect\":\"steady\",\"period_ms\":0,"
                        "\"brightness\":100,\"colors\":[\"00FF08\"]}}") == 0);
    assert(state_json(&s, 10021, data, sizeof(data)) && !strstr(data, "preview"));
    assert(state_active(&s, 10021)->serial == 1);
}

static void test_overlays(void) {
    State s;
    state_init(&s, 0xFF0000);
    assert(!state_command(&s, MANUAL, false, 10));
    assert(!state_command(&s, "set wifi 50 300 slow 800 70 fff000", true, 20));
    assert(!state_command(&s, "set wan 50 500 fast 200 70 ffffff", true, 20));
    selected(&s, 20, "wan", 20);
    assert(!state_command(&s, "set wifi 50 100 slow 900 100 ffff00", true, 30));
    selected(&s, 30, "wifi", 30);
    assert(state_deadline(&s) == 130);
    selected(&s, 129, "wifi", 30);
    selected(&s, 130, "wan", 20);
    assert(state_deadline(&s) == 520);
    assert(!state_command(&s, PREVIEW, false, 300));
    selected(&s, 300, "preview", 300);
    assert(state_deadline(&s) == 520);
    selected(&s, 520, "preview", 300); /* expiring hidden source */
    assert(state_deadline(&s) == 10300);
    selected(&s, 10300, "manual", 10);
    assert(state_deadline(&s) == 0);
    assert(!state_command(&s, PREVIEW, false, 10301));
    assert(!state_command(&s, MANUAL, false, 10302));
    selected(&s, 10302, "manual", 10302);
    assert(state_deadline(&s) == 0);
    assert(!state_command(&s, "set alert 255 0 off 0 100 000000", true, 10302));
    assert(!state_command(&s, PREVIEW, false, 10303));
    selected(&s, 10303, "alert", 10302);
    assert(!state_command(&s, "reset", false, 10304));
    selected(&s, 10304, "alert", 10302);
    assert(!state_command(&s, "clear alert", true, 10305));
    assert(!state_command(&s, "clear alert", true, 10305));
    selected(&s, 10305, "default", 0);
    assert(state_deadline(&s) == 0);
}

static void test_source_groups(void) {
    State s;
    state_init(&s, 0);
    assert(!state_command(&s, MANUAL, false, 1));
    assert(!state_command(&s, PREVIEW, false, 2));
    assert(!state_command(&s, "set auto_external 15 0 steady 0 100 123456", true, 3));
    assert(!state_command(&s, "set auto-lte 20 0 steady 0 100 00ff00", true, 4));
    assert(!state_command(&s, "set job-start 30 500 slow 800 100 0000ff", true, 5));
    assert(!state_command(&s, "set msg-old 40 0 steady 0 100 ff0000", true, 6));
    assert(s.count == 6);
    rejected(&s, "set auto-lan 20 0 steady 0 100 ABCDEZ", true, 7, "invalid");
    rejected(&s, "set job-end 30 0 steady 0 100 0000ff", false, 7, "forbidden");
    rejected(&s, "clear msg-old", false, 7, "forbidden");
    assert(!state_command(&s, "set auto-lan 20 0 steady 0 100 0000ff", true, 8));
    assert(!state_command(&s, "set job-end 30 0 steady 0 100 00ff00", true, 9));
    assert(!state_command(&s, "set msg-new 40 0 steady 0 100 123456", true, 10));
    assert(!state_command(&s, "clear auto-lte", true, 11));
    assert(!state_command(&s, "clear job-start", true, 12));
    assert(!state_command(&s, "clear msg-old", true, 13));
    assert(!state_command(&s, "clear msg-", true, 14));
    assert(s.count == 6 && state_deadline(&s) == 10002);
    selected(&s, 14, "preview", 2);
    selected(&s, 10002, "msg-new", 10);
    assert(!state_command(&s, "clear msg-new", true, 10003));
    selected(&s, 10003, "job-end", 9);
    assert(!state_command(&s, "clear job-end", true, 10004));
    selected(&s, 10004, "auto-lan", 8);
    assert(!state_command(&s, "clear auto-lan", true, 10005));
    selected(&s, 10005, "auto_external", 3);
    assert(!state_command(&s, "clear auto_external", true, 10006));
    selected(&s, 10006, "manual", 1);
}

static void test_group_at_capacity(void) {
    State s;
    char cmd[128];
    state_init(&s, 0);
    assert(!state_command(&s, "set auto-old 50 0 steady 0 100 00ff00", true, 0));
    for (int i = 0; i < 15; ++i) {
        snprintf(cmd, sizeof(cmd), "set external-%d 50 0 steady 0 100 0000ff", i);
        assert(!state_command(&s, cmd, true, 1));
    }
    assert(s.count == 16);
    rejected(&s, "set auto-new 50 100 fast 0 100 0000ff", true, 2, "invalid");
    rejected(&s, "set auto-new 50 100 steady 0 100 0000ff", false, 2, "forbidden");
    rejected(&s, "set msg-new 50 100 steady 0 100 0000ff", true, 2, "full");
    assert(!state_command(&s, "set auto-new 50 100 steady 0 100 ff0000", true, 3));
    assert(s.count == 16);
    selected(&s, 3, "auto-new", 3); /* Same priority, newest submission wins. */
    selected(&s, 103, "external-14", 1);
    assert(s.count == 15);
}

static void test_bounds(void) {
    State s;
    char data[1024], cmd[256];
    state_init(&s, 0);
    const char *longest = "set a123456789012345678901234567890 255 86400000 gradient 60000 100 "
                          "abcdef 000000 112233 445566 778899 aabbcc 001100 FFFFFF";
    assert(!state_command(&s, longest, true, 0));
    assert(state_active(&s, 0)->count == 8);
    assert(state_json(&s, 0, data, sizeof(data)));
    assert(strstr(data, "\"remaining_ms\":86400000"));
    assert(strstr(data, "\"ABCDEF\",\"000000\",\"112233\",\"445566\",\"778899\","
                        "\"AABBCC\",\"001100\",\"FFFFFF\""));
    state_init(&s, 0);
    for (int i = 0; i < 15; ++i) {
        snprintf(cmd, sizeof(cmd), "set e_%d-x 1 0 steady 0 1 000000", i);
        assert(!state_command(&s, cmd, true, 0));
    }
    assert(!state_command(&s, PREVIEW, false, 0));
    rejected(&s, longest, true, 0, "full");
    assert(!state_command(&s, MANUAL, false, 1)); /* preview slot reused */
    selected(&s, 1, "manual", 1);
    assert(!state_command(&s, "set e_3-x 255 100 steady 0 1 000000", true, 1));
    rejected(&s, PREVIEW, false, 100, "full");
    assert(!state_command(&s, PREVIEW, false, 101)); /* reclaim expired slot */
    selected(&s, 101, "preview", 101);
    assert(!state_command(&s, "clear manual", true, 101));
    assert(!state_command(&s, "clear preview", true, 101));
    selected(&s, 101, "e_14-x", 0);
}

static void test_invalid(void) {
    State s;
    state_init(&s, 0);
    assert(!state_command(&s, MANUAL, false, 0));
    assert(!state_command(&s, PREVIEW, false, 0));
    const char *bad[] = {
        NULL, "", " status", "status ", "status\n", "reset x", "clear", "clear default",
        "clear  a", "clear a b", "set", "remove", "clear a.b", "clear _a", "clear A",
        "clear a1234567890123456789012345678901",
        "set default 100 0 steady 0 100 000000", "set x 1 0 slow 800 1",
        "set x 0 0 slow 800 1 FF0000", "set x 256 0 slow 800 1 FF0000",
        "set x 1 99 slow 800 1 FF0000", "set x 1 86400001 slow 800 1 FF0000",
        "set x 1 -1 steady 0 100 FF0000", "set x 1 0 steady 0 +1 FF0000",
        "set x 1 0 steady 0 0 FF0000", "set x 1 0 steady 0 101 FF0000",
        "set x 1 999999999999999999999 steady 0 100 FF0000",
        "set manual 10 0 off 0 100 000001", "set manual 10 0 off 0 50 000000",
        "set manual 10 0 steady 0 100 #FF0000", "set manual 10 0 steady 0 100 abcdeG",
        "set manual 10 0 steady 0 100 FF0000 FF0000", "set x 1 0 steady 1 100 FF0000",
        "set x 1 0 slow 799 100 FF0000", "set x 1 0 slow 10001 100 FF0000",
        "set x 1 0 fast 199 100 FF0000", "set x 1 0 fast 800 100 FF0000",
        "set x 1 0 breathe 999 100 FF0000", "set x 1 0 breathe 30001 100 FF0000",
        "set x 1 0 gradient 9000 100 FF0000", "set x 1 0 glow 1000 100 FF0000",
        "set x 1 0 gradient 1499 100 FF0000 000000", "set x 1 0 gradient 60001 100 FF0000 000000",
        "set x 1 0 gradient 9000 100 000000 000000 000000 000000 000000 000000 000000 000000 000000"
    };
    for (size_t i = 0; i < sizeof(bad) / sizeof(bad[0]); ++i)
        rejected(&s, bad[i], true, 1, "invalid");
    const char *reserved[] = {
        "set manual 11 0 steady 0 100 FF0000", "set manual 10 100 steady 0 100 FF0000",
        "set preview 200 0 steady 0 100 FF0000", "set preview 201 10000 steady 0 100 FF0000",
        "set preview 200 10001 steady 0 100 FF0000"
    };
    for (size_t i = 0; i < sizeof(reserved) / sizeof(reserved[0]); ++i) {
        rejected(&s, reserved[i], true, 1, "forbidden");
        rejected(&s, reserved[i], false, 1, "forbidden");
    }
    rejected(&s, "clear manual", false, 1, "forbidden");
    rejected(&s, "set alert 1 0 steady 0 100 FF0000", false, 1, "forbidden");
    rejected(&s, PREVIEW, true, UINT64_MAX - 9999, "invalid");
    rejected(&s, reserved[2], true, UINT64_MAX - 9999, "forbidden");
}

int main(void) {
    test_default_and_json();
    test_overlays();
    test_source_groups();
    test_group_at_capacity();
    test_bounds();
    test_invalid();
    puts("LED state tests passed");
    return 0;
}
