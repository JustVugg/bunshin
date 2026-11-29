// Shared by the pieces of the bunshin guest agent.
#ifndef BUNSHIN_AGENT_H
#define BUNSHIN_AGENT_H

#define _GNU_SOURCE
#include <errno.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#define AGENT_VERSION "0.1.0"
#define ERR_MAX 200

static inline void put16(uint8_t *p, uint16_t v) { memcpy(p, &v, 2); }
static inline void put32(uint8_t *p, uint32_t v) { memcpy(p, &v, 4); }
static inline void put64(uint8_t *p, uint64_t v) { memcpy(p, &v, 8); }
static inline uint16_t get16(const uint8_t *p) { uint16_t v; memcpy(&v, p, 2); return v; }
static inline uint32_t get32(const uint8_t *p) { uint32_t v; memcpy(&v, p, 4); return v; }
static inline uint64_t get64(const uint8_t *p) { uint64_t v; memcpy(&v, p, 8); return v; }

// x11.c
void x11_set_display(int n);
int x11_input(const uint8_t *ops, size_t n, char *err);
int x11_cursor(int *x, int *y, int *w, int *h, char *err);
int x11_screenshot(uint8_t **pixels, int *w, int *h, char *err);

#endif
