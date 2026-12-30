#pragma once
#include <stdint.h>

struct capture_pw;
struct capture_image {
    uint8_t *pixels;
    int fd, opaque;
    uint32_t stride, offset;
    uint64_t modifier;
};
struct capture_pw *capture_create(void);
int capture_connect(struct capture_pw *, uint32_t node, int w, int h, int fps);
enum { CAPTURE_IDLE = 1 };
int capture_next(struct capture_pw *, struct capture_image *, int first);
void capture_release(struct capture_pw *);
void capture_interrupt(struct capture_pw *);
void capture_destroy(struct capture_pw *);
