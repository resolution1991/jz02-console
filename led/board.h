#ifndef JZ02_LED_BOARD_H
#define JZ02_LED_BOARD_H
#include <stdbool.h>
#include <stdint.h>

typedef struct {
    int lock, fd[3];
    unsigned mask, original;
    uint64_t writes;
    bool saved;
} Board;

bool board_open(Board *board, bool recovery);
bool board_drive(Board *board, unsigned mask);
bool board_restore(Board *board);
bool board_check(const Board *board);
#endif
