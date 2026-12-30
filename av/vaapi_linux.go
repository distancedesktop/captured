package av

/*
#include "av.h"
#include <libavutil/hwcontext_vaapi.h>
*/
import "C"
import "unsafe"

// VAAPIDisplay borrows the display for the lifetime of the device.
func (d *HWDevice) VAAPIDisplay() unsafe.Pointer {
	if d == nil || d.Type != VAAPI || d.ref == nil {
		return nil
	}
	return unsafe.Pointer((*C.AVVAAPIDeviceContext)(d.Hwctx()).display)
}

// VAAPISurface checks the pool before exposing a display-local ID. Zero is valid.
func (f Frame) VAAPISurface(d *HWDevice, w, h int) (uint32, bool) {
	if f.f == nil || f.f.hw_frames_ctx == nil || f.f.format != C.AV_PIX_FMT_VAAPI || int(f.f.width) != w || int(f.f.height) != h || d == nil || d.ref == nil {
		return 0, false
	}
	pool := (*C.AVHWFramesContext)(unsafe.Pointer(f.f.hw_frames_ctx.data))
	if pool.sw_format != C.AV_PIX_FMT_NV12 || pool.device_ref.data != d.ref.data {
		return 0, false
	}
	return uint32(uintptr(f.Data(3))), true
}
