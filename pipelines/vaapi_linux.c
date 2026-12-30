#include "vaapi_linux.h"

void capture_vpp_close(capture_vpp *v) {
    if (v->context != VA_INVALID_ID)
        vaDestroyContext(v->display, v->context);
    if (v->config != VA_INVALID_ID)
        vaDestroyConfig(v->display, v->config);
    v->context = v->config = VA_INVALID_ID;
}

VAStatus capture_vpp_open(capture_vpp *v, void *display, int w, int h) {
    *v = (capture_vpp){display, VA_INVALID_ID, VA_INVALID_ID, w, h};
    VAStatus s = vaCreateConfig(display, VAProfileNone, VAEntrypointVideoProc,
                                NULL, 0, &v->config);
    if (s != VA_STATUS_SUCCESS)
        return s;
    s = vaCreateContext(display, v->config, w, h, VA_PROGRESSIVE, NULL, 0, &v->context);
    if (s != VA_STATUS_SUCCESS)
        capture_vpp_close(v);
    return s;
}

static VAStatus import_rgb(VADisplay d, VADRMPRIMESurfaceDescriptor *desc, VASurfaceID *src) {
    VASurfaceAttrib attrs[] = {
        {VASurfaceAttribMemoryType, VA_SURFACE_ATTRIB_SETTABLE,
         {VAGenericValueTypeInteger, {.i = VA_SURFACE_ATTRIB_MEM_TYPE_DRM_PRIME_2}}},
        {VASurfaceAttribExternalBufferDescriptor, VA_SURFACE_ATTRIB_SETTABLE,
         {VAGenericValueTypePointer, {.p = desc}}},
        {VASurfaceAttribPixelFormat, VA_SURFACE_ATTRIB_SETTABLE,
         {VAGenericValueTypeInteger, {.i = desc->fourcc}}},
    };
    return vaCreateSurfaces(d, VA_RT_FORMAT_RGB32, desc->width, desc->height,
                            src, 1, attrs, 3);
}

static void keep_error(VAStatus *status, VAStatus next) {
    if (*status == VA_STATUS_SUCCESS)
        *status = next;
}

// XFixes pixels arrive as tight premultiplied RGBA. Request BGRA for drivers
// that only expose that RGB layout, and honor the derived image's pitch.
static VAStatus upload_cursor(VADisplay d, const capture_cursor *c, const unsigned char *rgba,
                              const VAProcPipelineCaps *caps, VASurfaceID *surface) {
    unsigned w = c->width, h = c->height;
    if (w < caps->min_input_width) w = caps->min_input_width;
    if (h < caps->min_input_height) h = caps->min_input_height;
    VASurfaceAttrib format = {VASurfaceAttribPixelFormat, VA_SURFACE_ATTRIB_SETTABLE,
                              {VAGenericValueTypeInteger, {.i = VA_FOURCC_BGRA}}};
    VAStatus s = vaCreateSurfaces(d, VA_RT_FORMAT_RGB32, w, h, surface, 1, &format, 1);
    if (s != VA_STATUS_SUCCESS)
        return s;
    VAImage image;
    s = vaDeriveImage(d, *surface, &image);
    if (s != VA_STATUS_SUCCESS)
        return s;
    if (image.format.fourcc != VA_FOURCC_BGRA || image.num_planes != 1 ||
        image.width < c->width || image.height < c->height || image.pitches[0] < 4*c->width ||
        image.offsets[0] + (uint64_t)(c->height-1)*image.pitches[0] + 4*c->width > image.data_size) {
        s = VA_STATUS_ERROR_INVALID_IMAGE_FORMAT;
    } else {
        void *data;
        s = vaMapBuffer(d, image.buf, &data);
        if (s == VA_STATUS_SUCCESS) {
            for (unsigned y = 0; y < c->height; y++) {
                unsigned char *row = (unsigned char *)data + image.offsets[0] + y*image.pitches[0];
                for (unsigned x = 0; x < c->width; x++, rgba += 4, row += 4) {
                    row[0] = rgba[2];
                    row[1] = rgba[1];
                    row[2] = rgba[0];
                    row[3] = rgba[3];
                }
            }
            s = vaUnmapBuffer(d, image.buf);
        }
    }
    keep_error(&s, vaDestroyImage(d, image.image_id));
    return s;
}

VAStatus capture_vpp_process(capture_vpp *v, VADRMPRIMESurfaceDescriptor *desc, VASurfaceID dst,
                             capture_cursor *cursor, const unsigned char *rgba, const char **stage) {
    VADisplay d = v->display;
    VASurfaceID src, overlay = VA_INVALID_ID;
    VABufferID buffers[2];
    int created = 0;
    *stage = "desktop PRIME import";
    VAStatus s = import_rgb(d, desc, &src);
    if (s != VA_STATUS_SUCCESS)
        return s;

    VARectangle input = {0, 0, desc->width, desc->height};
    VARectangle output = {0, 0, v->width, v->height};
    VABlendState blend = {.flags = VA_BLEND_PREMULTIPLIED_ALPHA};
    VAProcPipelineParameterBuffer params[2] = {{
        .surface = src, .surface_region = &input, .output_region = &output,
        .surface_color_standard = VAProcColorStandardBT709,
        .input_color_properties.color_range = VA_SOURCE_RANGE_FULL,
        .output_color_standard = VAProcColorStandardBT709,
        .output_color_properties.color_range = VA_SOURCE_RANGE_REDUCED,
        .output_background_color = 0xff000000,
    }};
    if (cursor) {
        VAProcPipelineCaps caps = {0};
        *stage = "cursor VPP capability query";
        s = vaQueryVideoProcPipelineCaps(d, v->context, NULL, 0, &caps);
        if (s != VA_STATUS_SUCCESS)
            goto done;
        if (!(caps.blend_flags & VA_BLEND_PREMULTIPLIED_ALPHA)) {
            *stage = "premultiplied cursor blending unsupported";
            s = VA_STATUS_ERROR_UNIMPLEMENTED;
            goto done;
        }
        if (rgba) {
            *stage = "cursor BGRA upload";
            s = upload_cursor(d, cursor, rgba, &caps, &overlay);
        } else {
            *stage = "cursor PRIME import";
            s = import_rgb(d, &cursor->dma, &overlay);
        }
        if (s != VA_STATUS_SUCCESS)
            goto done;
        params[1] = params[0];
        params[1].surface = overlay;
        params[1].surface_region = &cursor->input;
        params[1].output_region = &cursor->output;
        params[1].output_background_color = 0;
        params[1].blend_state = &blend;
    }

    *stage = cursor ? "VPP cursor composition" : "VPP conversion";
    for (; created < (cursor ? 2 : 1); created++) {
        s = vaCreateBuffer(d, v->context, VAProcPipelineParameterBufferType,
                           sizeof(params[0]), 1, &params[created], &buffers[created]);
        if (s != VA_STATUS_SUCCESS)
            goto done;
    }
    s = vaBeginPicture(d, v->context, dst);
    if (s == VA_STATUS_SUCCESS) {
        for (int i = 0; i < created && s == VA_STATUS_SUCCESS; i++)
            s = vaRenderPicture(d, v->context, &buffers[i], 1);
        // Even a failed render may have submitted work on the borrowed images.
        keep_error(&s, vaEndPicture(d, v->context));
        keep_error(&s, vaSyncSurface(d, dst));
    }
done:
    while (created)
        keep_error(&s, vaDestroyBuffer(d, buffers[--created]));
    if (overlay != VA_INVALID_ID)
        keep_error(&s, vaDestroySurfaces(d, &overlay, 1));
    keep_error(&s, vaDestroySurfaces(d, &src, 1));
    return s;
}
