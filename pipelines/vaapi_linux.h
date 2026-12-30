#include <va/va.h>
#include <va/va_drmcommon.h>
#include <va/va_vpp.h>

typedef struct {
    VADisplay display;
    VAConfigID config;
    VAContextID context;
    int width, height;
} capture_vpp;

VAStatus capture_vpp_open(capture_vpp *v, void *display, int w, int h);
typedef struct {
    VADRMPRIMESurfaceDescriptor dma;
    VARectangle input, output;
    unsigned width, height;
} capture_cursor;
VAStatus capture_vpp_process(capture_vpp *v, VADRMPRIMESurfaceDescriptor *desc, VASurfaceID dst,
                             capture_cursor *cursor, const unsigned char *rgba, const char **stage);
void capture_vpp_close(capture_vpp *v);
