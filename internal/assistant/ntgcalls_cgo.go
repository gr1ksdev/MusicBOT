//go:build ntgcalls

package assistant

/*
#cgo CFLAGS: -I${SRCDIR}/../../third_party/ntgcalls
#cgo linux LDFLAGS: -L${SRCDIR}/../../third_party/ntgcalls -lntgcalls -lm -lz -Wl,-rpath,${SRCDIR}/../../third_party/ntgcalls
#include "ntgcalls.h"
#include <stdlib.h>

extern void musicbotNTGConnection(ntg_instance* handle, int64_t chatID, ntg_connection_info state, void* userData);
extern void musicbotNTGStreamEnd(ntg_instance* handle, int64_t chatID, ntg_stream_type type, ntg_stream_device device, void* userData);
extern void musicbotNTGLog(ntg_log_message message, void* userData);
*/
import "C"

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"runtime/cgo"
	"strings"
	"sync"
	"unsafe"
)

// Minimal own wrapper over the official NTgCalls C bindings
// (ntgcalls.h from the pinned release, see scripts/fetch-ntgcalls.sh).
// Only the calls the music session needs are bound. The v4 C API is
// synchronous: calls return an ntg_result directly, with
// ntg_last_error carrying the message on failure.
//
// Why v4 (rc) and not the stable v2.2.5/v3.0.7: those cap the Opus
// encoder at 32 kbps with no bitrate knob anywhere in the header
// (measured in a real call: min/max 32000 bps, ptime 60 — audibly
// much worse than the gotd path). v4's ntg_audio_description carries
// an explicit bitrate (and Opus passthrough for file sources), which
// is the only route to full-quality audio through NTgCalls today.

type cgoNTGEngine struct {
	handle *C.ntg_instance
	logger *slog.Logger
	h      cgo.Handle
	cUser  *C.uintptr_t

	mu     sync.Mutex
	connCB func(chatID int64, state ntgConnectionState)
}

var ntgLogSink struct {
	mu     sync.Mutex
	logger *slog.Logger
	debug  bool
}

func newNTGEngine(logger *slog.Logger) (ntgEngine, error) {
	if logger == nil {
		logger = slog.Default()
	}
	debug := ntgDebugEnabled()
	ntgLogSink.mu.Lock()
	ntgLogSink.logger = logger
	ntgLogSink.debug = debug
	ntgLogSink.mu.Unlock()
	// The native logger is process-global; registering the same
	// callback again is harmless.
	C.ntg_set_log_callback((C.ntg_log_cb)(unsafe.Pointer(C.musicbotNTGLog)), nil)

	e := &cgoNTGEngine{logger: logger}
	e.h = cgo.NewHandle(e)
	e.cUser = (*C.uintptr_t)(C.malloc(C.size_t(unsafe.Sizeof(C.uintptr_t(0)))))
	*e.cUser = C.uintptr_t(e.h)
	e.handle = C.ntg_instance_create()
	if e.handle == nil {
		e.h.Delete()
		C.free(unsafe.Pointer(e.cUser))
		return nil, fmt.Errorf("ntgcalls ntg_instance_create returned null")
	}
	if err := e.check("on_connection_change", C.ntg_on_connection_change_callback(e.handle,
		(C.ntg_connection_change_callback_cb)(unsafe.Pointer(C.musicbotNTGConnection)), unsafe.Pointer(e.cUser))); err != nil {
		e.Close()
		return nil, err
	}
	if err := e.check("on_stream_end", C.ntg_on_stream_end_callback(e.handle,
		(C.ntg_stream_end_callback_cb)(unsafe.Pointer(C.musicbotNTGStreamEnd)), unsafe.Pointer(e.cUser))); err != nil {
		e.Close()
		return nil, err
	}
	logger.Info("ntgcalls engine initialized", "version", e.Version(), "lib_log_debug", debug)
	return e, nil
}

// ntgDebugEnabled: NTGCALLS_DEBUG=1 (or true/yes) lets the native
// lib's INFO/DEBUG firehose through; by default only real WARN/ERROR
// from the lib are logged (see ntgLibLogLevel).
func ntgDebugEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("NTGCALLS_DEBUG"))) {
	case "1", "true", "yes":
		return true
	}
	return false
}

func (e *cgoNTGEngine) check(op string, res C.ntg_result) error {
	if res == C.NTG_OK {
		return nil
	}
	msg := ""
	if cMsg := C.ntg_last_error(); cMsg != nil {
		msg = C.GoString(cMsg)
	}
	if msg != "" {
		return fmt.Errorf("ntgcalls %s: %s (code %d)", op, msg, int(res))
	}
	return fmt.Errorf("ntgcalls %s: error code %d", op, int(res))
}

//export musicbotNTGConnection
func musicbotNTGConnection(handle *C.ntg_instance, chatID C.int64_t, info C.ntg_connection_info, userData unsafe.Pointer) {
	e := cgo.Handle(*(*C.uintptr_t)(userData)).Value().(*cgoNTGEngine)
	var state ntgConnectionState
	switch info.state {
	case C.NTG_CONNECTION_STATE_CONNECTING:
		state = ntgStateConnecting
	case C.NTG_CONNECTION_STATE_CONNECTED:
		state = ntgStateConnected
	case C.NTG_CONNECTION_STATE_TIMEOUT:
		state = ntgStateTimeout
	case C.NTG_CONNECTION_STATE_FAILED:
		state = ntgStateFailed
	case C.NTG_CONNECTION_STATE_CLOSED:
		state = ntgStateClosed
	default:
		state = ntgStateFailed
	}
	e.mu.Lock()
	cb := e.connCB
	e.mu.Unlock()
	if cb != nil {
		cb(int64(chatID), state)
	}
}

//export musicbotNTGStreamEnd
func musicbotNTGStreamEnd(handle *C.ntg_instance, chatID C.int64_t, streamType C.ntg_stream_type, device C.ntg_stream_device, userData unsafe.Pointer) {
	e := cgo.Handle(*(*C.uintptr_t)(userData)).Value().(*cgoNTGEngine)
	e.logger.Info("ntgcalls stream end", "chat_id", int64(chatID), "stream_type", int(streamType))
}

//export musicbotNTGLog
func musicbotNTGLog(message C.ntg_log_message, userData unsafe.Pointer) {
	ntgLogSink.mu.Lock()
	logger := ntgLogSink.logger
	debug := ntgLogSink.debug
	ntgLogSink.mu.Unlock()
	if logger == nil {
		return
	}
	msg := C.GoString(message.message)
	level, emit := ntgLibLogLevel(int(message.level), msg, debug)
	if !emit {
		return
	}
	logger.Log(context.Background(), level, "ntgcalls", "message", msg)
}

func (e *cgoNTGEngine) OnConnectionChange(cb func(chatID int64, state ntgConnectionState)) {
	e.mu.Lock()
	e.connCB = cb
	e.mu.Unlock()
}

func (e *cgoNTGEngine) Version() string {
	if v := C.ntg_get_version(); v != nil {
		return C.GoString(v)
	}
	return "unknown"
}

func (e *cgoNTGEngine) CreateCall(chatID int64) (string, error) {
	var out *C.char
	if err := e.check("create_call", C.ntg_create_call(e.handle, C.int64_t(chatID), &out)); err != nil {
		return "", err
	}
	if out == nil {
		return "", fmt.Errorf("ntgcalls create_call: empty join payload")
	}
	defer C.ntg_string_free(out)
	return C.GoString(out), nil
}

// SetExternalSource declares the microphone as external PCM frames
// with an explicit Opus encoder bitrate — the whole point of the v4
// lib: without it the encoder sits at the 32 kbps voice default.
func (e *cgoNTGEngine) SetExternalSource(chatID int64, sampleRate uint32, channels uint8, bitrate uint32) error {
	input := C.CString("")
	defer C.free(unsafe.Pointer(input))
	cBitrate := (*C.uint32_t)(C.malloc(C.size_t(unsafe.Sizeof(C.uint32_t(0)))))
	defer C.free(unsafe.Pointer(cBitrate))
	*cBitrate = C.uint32_t(bitrate)
	cFormat := (*C.ntg_format)(C.malloc(C.size_t(unsafe.Sizeof(C.ntg_format(0)))))
	defer C.free(unsafe.Pointer(cFormat))
	*cFormat = C.NTG_FORMAT_PCM
	mic := C.ntg_audio_description{
		media_source:  C.NTG_MEDIA_SOURCE_EXTERNAL,
		sample_rate:   C.uint32_t(sampleRate),
		channel_count: C.uint8_t(channels),
		input:         input,
		keep_open:     C.bool(true),
		bitrate:       cBitrate,
		format:        cFormat,
	}
	desc := C.ntg_media_description{microphone: &mic}
	return e.check("set_stream_sources",
		C.ntg_set_stream_sources(e.handle, C.int64_t(chatID), C.NTG_STREAM_MODE_CAPTURE, desc))
}

func (e *cgoNTGEngine) Connect(chatID int64, params string) error {
	cParams := C.CString(params)
	defer C.free(unsafe.Pointer(cParams))
	return e.check("connect",
		C.ntg_connect(e.handle, C.int64_t(chatID), cParams, C.bool(false)))
}

func (e *cgoNTGEngine) SendFrame(chatID int64, pcm []byte, captureMs int64) error {
	if len(pcm) == 0 {
		return nil
	}
	// Stamp the capture time like the lib's own readers do
	// (stream_manager sets TimeMillis() before send_data); a zero
	// timestamp skews the receiver's arrival-time clock.
	frameData := C.ntg_frame_data{absolute_capture_timestamp_ms: C.int64_t(captureMs)}
	return e.check("send_external_frame",
		C.ntg_send_external_frame(e.handle, C.int64_t(chatID), C.NTG_STREAM_DEVICE_MICROPHONE,
			(*C.uint8_t)(unsafe.Pointer(&pcm[0])), C.size_t(len(pcm)),
			frameData))
}

func (e *cgoNTGEngine) Pause(chatID int64) error {
	var out C.bool
	return e.check("pause", C.ntg_pause(e.handle, C.int64_t(chatID), &out))
}

func (e *cgoNTGEngine) Resume(chatID int64) error {
	var out C.bool
	return e.check("resume", C.ntg_resume(e.handle, C.int64_t(chatID), &out))
}

func (e *cgoNTGEngine) Stop(chatID int64) error {
	return e.check("stop", C.ntg_stop(e.handle, C.int64_t(chatID)))
}

func (e *cgoNTGEngine) Close() {
	if e.handle != nil {
		C.ntg_instance_destroy(e.handle)
		e.handle = nil
	}
	e.h.Delete()
	C.free(unsafe.Pointer(e.cUser))
}
