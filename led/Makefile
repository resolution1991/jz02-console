CC ?= cc
CFLAGS ?= -O2 -std=c11 -Wall -Wextra -Werror
OUT ?= .
SOURCES = main.c board.c render.c state.c
HEADERS = board.h render.h state.h

.PHONY: all test
all: $(OUT)/jz02-led

$(OUT)/jz02-led: $(SOURCES) $(HEADERS)
	mkdir -p $(OUT)
	$(CC) $(CFLAGS) $(SOURCES) $(LDFLAGS) -o $@

test:
	mkdir -p $(OUT)
	$(CC) $(CFLAGS) test_render.c render.c -o $(OUT)/test-render
	$(CC) $(CFLAGS) test_state.c state.c -o $(OUT)/test-state
	$(OUT)/test-render
	$(OUT)/test-state
