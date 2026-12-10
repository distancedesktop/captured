#import <ScreenCaptureKit/ScreenCaptureKit.h>
#import <CoreMedia/CoreMedia.h>
#include "capsckaudio_darwin.h"

// Sample buffers are converted to interleaved stereo float32 and queued as
// segments: a header with the buffer's host-clock time, then the samples.
// The queue holds about a second; the oldest segment goes first if the reader
// stalls.
typedef struct {
    double pts; // seconds, host clock
    int frames;
} CapAudioSeg;

#define CAP_AUDIO_MAX_SEGS 128

// Assign properties: objects are allocated once and released in
// cap_sckaudio_stop.
@interface CapSCKAudio : NSObject <SCStreamOutput, SCStreamDelegate>
@property(nonatomic, assign) SCStream *stream;
@property(nonatomic, assign) dispatch_queue_t queue;
@property(nonatomic, assign) NSCondition *cond;
@property(nonatomic, assign) NSMutableArray *segs;
@property(nonatomic, assign) NSError *err;
@property(nonatomic) BOOL stopped;
@end

@implementation CapSCKAudio

- (void)fail:(NSString *)msg {
    [_cond lock];
    if (!_err)
        _err = [[NSError errorWithDomain:@"captured" code:2
                                userInfo:@{NSLocalizedDescriptionKey : msg}] retain];
    [_cond broadcast];
    [_cond unlock];
}

- (void)stream:(SCStream *)stream
    didOutputSampleBuffer:(CMSampleBufferRef)sb
                   ofType:(SCStreamOutputType)type {
    // SCStreamOutputTypeAudio is 1 (macOS 13); screen frames (0) are
    // registered only so SCStream doesn't log dropped frames, and ignored.
    if ((NSInteger)type != 1 || !CMSampleBufferIsValid(sb) || !CMSampleBufferDataIsReady(sb))
        return;
    CMFormatDescriptionRef fd = CMSampleBufferGetFormatDescription(sb);
    const AudioStreamBasicDescription *asbd =
        fd ? CMAudioFormatDescriptionGetStreamBasicDescription(fd) : NULL;
    if (!asbd || asbd->mFormatID != kAudioFormatLinearPCM ||
        !(asbd->mFormatFlags & kAudioFormatFlagIsFloat) || asbd->mBitsPerChannel != 32 ||
        asbd->mChannelsPerFrame < 1) {
        [self fail:@"ScreenCaptureKit delivered audio that is not float32 PCM"];
        return;
    }
    CMItemCount n = CMSampleBufferGetNumSamples(sb);
    if (n <= 0)
        return;

    size_t ablSize = 0;
    OSStatus st = CMSampleBufferGetAudioBufferListWithRetainedBlockBuffer(sb, &ablSize, NULL, 0,
                                                                          NULL, NULL, 0, NULL);
    if (st != noErr || ablSize == 0) {
        [self fail:[NSString stringWithFormat:@"audio buffer list size: OSStatus %d", (int)st]];
        return;
    }
    AudioBufferList *abl = (AudioBufferList *)malloc(ablSize);
    CMBlockBufferRef bb = NULL;
    st = CMSampleBufferGetAudioBufferListWithRetainedBlockBuffer(
        sb, NULL, abl, ablSize, NULL, NULL, kCMSampleBufferFlag_AudioBufferList_Assure16ByteAlignment, &bb);
    if (st != noErr) {
        free(abl);
        [self fail:[NSString stringWithFormat:@"audio buffer list: OSStatus %d", (int)st]];
        return;
    }

    UInt32 ch = asbd->mChannelsPerFrame;
    BOOL planar = (asbd->mFormatFlags & kAudioFormatFlagIsNonInterleaved) != 0;
    NSMutableData *d = [[NSMutableData alloc] initWithLength:sizeof(CapAudioSeg) + (size_t)n * 2 * sizeof(float)];
    CapAudioSeg *hdr = (CapAudioSeg *)d.mutableBytes;
    float *out = (float *)((uint8_t *)d.mutableBytes + sizeof(CapAudioSeg));
    hdr->pts = CMTimeGetSeconds(CMSampleBufferGetPresentationTimeStamp(sb));
    hdr->frames = (int)n;
    BOOL ok = YES;
    for (CMItemCount i = 0; i < n && ok; i++) {
        for (int c = 0; c < 2; c++) {
            // Mono is duplicated, more than two channels keep the first two.
            UInt32 sc = c < (int)ch ? (UInt32)c : 0;
            const float *src;
            if (planar) {
                if (sc >= abl->mNumberBuffers) { ok = NO; break; }
                if (abl->mBuffers[sc].mDataByteSize < (UInt32)((i + 1) * sizeof(float))) { ok = NO; break; }
                src = (const float *)abl->mBuffers[sc].mData + i;
            } else {
                if (abl->mNumberBuffers < 1 ||
                    abl->mBuffers[0].mDataByteSize < (UInt32)((i + 1) * ch * sizeof(float))) { ok = NO; break; }
                src = (const float *)abl->mBuffers[0].mData + i * ch + sc;
            }
            out[i * 2 + c] = *src;
        }
    }
    free(abl);
    if (bb)
        CFRelease(bb);
    if (!ok) {
        [d release];
        [self fail:@"ScreenCaptureKit audio buffer is shorter than its sample count"];
        return;
    }
    [_cond lock];
    [_segs addObject:d];
    if (_segs.count > CAP_AUDIO_MAX_SEGS)
        [_segs removeObjectAtIndex:0];
    [_cond signal];
    [_cond unlock];
    [d release];
}

- (void)stream:(SCStream *)stream didStopWithError:(NSError *)error {
    [_cond lock];
    _stopped = YES;
    if (!_err)
        _err = [error retain];
    [_cond broadcast];
    [_cond unlock];
}

@end

static void cap_audio_err(char *errbuf, int errlen, NSString *fmt, ...) {
    if (!errbuf || errlen <= 0)
        return;
    va_list ap;
    va_start(ap, fmt);
    NSString *s = [[NSString alloc] initWithFormat:fmt arguments:ap];
    va_end(ap);
    snprintf(errbuf, errlen, "%s", [s UTF8String]);
    [s release];
}

void *cap_sckaudio_start(int rate, char *errbuf, int errlen) {
    @autoreleasepool {
        if (@available(macOS 13.0, *)) {
        } else {
            cap_audio_err(errbuf, errlen, @"system audio capture needs macOS 13 or newer");
            return NULL;
        }
        dispatch_semaphore_t sem = dispatch_semaphore_create(0);
        __block SCShareableContent *content = nil;
        __block NSError *serr = nil;
        [SCShareableContent getShareableContentWithCompletionHandler:^(SCShareableContent *c, NSError *e) {
            content = [c retain];
            serr = [e retain];
            dispatch_semaphore_signal(sem);
        }];
        dispatch_semaphore_wait(sem, DISPATCH_TIME_FOREVER);
        if (serr || !content || content.displays.count == 0) {
            cap_audio_err(errbuf, errlen, @"shareable content: %@ (screen recording permission?)",
                          serr ? serr : @"no displays");
            [serr release];
            [content release];
            dispatch_release(sem);
            return NULL;
        }
        // The filter needs a display. Audio is the whole system's regardless,
        // so a tiny, slow video stream is all this one needs.
        SCDisplay *display = content.displays.firstObject;
        SCStreamConfiguration *cfg = [[SCStreamConfiguration alloc] init];
        cfg.width = 2;
        cfg.height = 2;
        cfg.minimumFrameInterval = CMTimeMake(1, 1);
        cfg.pixelFormat = kCVPixelFormatType_32BGRA;
        cfg.showsCursor = NO;
        if (@available(macOS 13.0, *)) {
            cfg.capturesAudio = YES;
            cfg.excludesCurrentProcessAudio = YES;
            cfg.sampleRate = rate;
            cfg.channelCount = 2;
        }
        SCContentFilter *filter =
            [[SCContentFilter alloc] initWithDisplay:display excludingWindows:@[]];

        CapSCKAudio *s = [[CapSCKAudio alloc] init];
        s.cond = [[NSCondition alloc] init];
        s.segs = [[NSMutableArray alloc] init];
        s.queue = dispatch_queue_create("captured.sck.audio", DISPATCH_QUEUE_SERIAL);
        s.stream = [[SCStream alloc] initWithFilter:filter configuration:cfg delegate:s];
        [cfg release];
        [filter release];
        [content release];
        __block NSError *sstartErr = nil;
        if (!s.stream) {
            cap_audio_err(errbuf, errlen, @"SCStream init failed");
            goto fail;
        }
        NSError *aerr = nil;
        if (@available(macOS 13.0, *)) {
            if (![s.stream addStreamOutput:s type:(SCStreamOutputType)1
                        sampleHandlerQueue:s.queue error:&aerr]) {
                cap_audio_err(errbuf, errlen, @"addStreamOutput(audio): %@", aerr);
                goto fail;
            }
        }
        if (![s.stream addStreamOutput:s type:SCStreamOutputTypeScreen
                    sampleHandlerQueue:s.queue error:&aerr]) {
            cap_audio_err(errbuf, errlen, @"addStreamOutput: %@", aerr);
            goto fail;
        }
        [s.stream startCaptureWithCompletionHandler:^(NSError *e) {
            sstartErr = [e retain];
            dispatch_semaphore_signal(sem);
        }];
        dispatch_semaphore_wait(sem, DISPATCH_TIME_FOREVER);
        dispatch_release(sem);
        if (sstartErr) {
            cap_audio_err(errbuf, errlen, @"startCapture: %@", sstartErr);
            [sstartErr release];
            sem = NULL;
            goto fail;
        }
        return (void *)s;
    fail:
        if (sem)
            dispatch_release(sem);
        [s.stream release];
        dispatch_release(s.queue);
        [s.segs release];
        [s.cond release];
        [s release];
        return NULL;
    }
}

int cap_sckaudio_read(void *h, void *buf, int cap, int timeout_ms, int *frames, double *age_s,
                      char *errbuf, int errlen) {
    CapSCKAudio *s = (CapSCKAudio *)h;
    *frames = 0;
    [s.cond lock];
    while (s.segs.count == 0 && !s.stopped && !s.err) {
        // Runs on the Go capture thread, which has no autorelease pool.
        @autoreleasepool {
            NSDate *deadline = [NSDate dateWithTimeIntervalSinceNow:timeout_ms / 1000.0];
            if (![s.cond waitUntilDate:deadline]) {
                [s.cond unlock];
                return 1;
            }
        }
    }
    if (s.segs.count == 0) {
        NSError *e = s.err;
        cap_audio_err(errbuf, errlen, @"%@", e ? e : @"stream stopped");
        [s.cond unlock];
        return -1;
    }
    NSData *d = [[s.segs objectAtIndex:0] retain];
    [s.segs removeObjectAtIndex:0];
    [s.cond unlock];

    const CapAudioSeg *hdr = (const CapAudioSeg *)d.bytes;
    size_t bytes = (size_t)hdr->frames * 2 * sizeof(float);
    if (bytes > (size_t)cap) {
        cap_audio_err(errbuf, errlen, @"audio buffer of %d frames is larger than the read buffer", hdr->frames);
        [d release];
        return -2;
    }
    memcpy(buf, (const uint8_t *)d.bytes + sizeof(CapAudioSeg), bytes);
    *frames = hdr->frames;
    double now = CMTimeGetSeconds(CMClockGetTime(CMClockGetHostTimeClock()));
    *age_s = now - hdr->pts;
    if (*age_s < 0)
        *age_s = 0;
    [d release];
    return 0;
}

void cap_sckaudio_stop(void *h) {
    CapSCKAudio *s = (CapSCKAudio *)h;
    if (!s)
        return;
    dispatch_semaphore_t sem = dispatch_semaphore_create(0);
    [s.stream stopCaptureWithCompletionHandler:^(NSError *e) {
        dispatch_semaphore_signal(sem);
    }];
    dispatch_semaphore_wait(sem, DISPATCH_TIME_FOREVER);
    dispatch_release(sem);
    [s.cond lock];
    s.stopped = YES;
    [s.cond broadcast];
    [s.cond unlock];
    [s.stream release];
    dispatch_release(s.queue);
    [s.segs release];
    [s.cond release];
    [s.err release];
    [s release];
}
