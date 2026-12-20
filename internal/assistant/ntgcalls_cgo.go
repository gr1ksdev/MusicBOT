//go:build ntgcalls

package assistant

/*
#cgo CFLAGS: -I${SRCDIR}/../../third_party/ntgcalls
#cgo linux LDFLAGS: -L${SRCDIR}/../../third_party/ntgcalls -lntgcalls -lm -lz -Wl,-rpath,${SRCDIR}/../../third_party/ntgcalls
#include "ntgcalls.h"
#include <stdlib.h>

extern void musicbotNTGPromise(void* userData);
extern void musicbotNTGConnection(uintptr_t ptr, int64_t chatID, ntg_network_info_struct info, void* userData);
extern void musicbotNTGStreamEnd(uintptr_t ptr, int64_t chatID, ntg_stream_type_enum streamType, ntg_stream_device_enum device, void* userData);
extern void musicbotNTGLog(ntg_log_message_struct message);
*/
import "C"

import (
	"fmt"
	"log/slog"
	"runtime/cgo"
	"sync"
	"time"
	"unsafe"
)

// Minimal own wrapper over the official NTgCalls C bindings
// (ntgcalls.h from the pinned release, see scripts/fetch-ntgcalls.sh).
// Only the calls the music session needs are bound. Async C calls
// complete through the ntg_async_struct promise callback; a cgo.Handle
// carries the Go future across.

// ntgFuture bridges one async native call. The fields the native side
// writes through (error code/message, userData) live in C memory: the
// async struct is retained by the library until the promise fires, so
// it must not contain Go pointers.
type ntgFuture struct {
	done     chan struct{}
	handle   cgo.Handle
	cErrCode *C.int
	cErrMsg  **C.char
	cUser    *C.uintptr_t
}

func newNTGFuture() *ntgFuture {
	f := &ntgFuture{done: make(chan struct{}, 1)}
	f.handle = cgo.NewHandle(f)
	f.cErrCode = (*C.int)(C.calloc(1, C.size_t(unsafe.Sizeof(C.int(0)))))
	f.cErrMsg = (**C.char)(C.calloc(1, C.size_t(unsafe.Sizeof(uintptr(0)))))
	f.cUser = (*C.uintptr_t)(C.malloc(C.size_t(unsafe.Sizeof(C.uintptr_t(0)))))
	*f.cUser = C.uintptr_t(f.handle)
	return f
}

func (f *ntgFuture) cStruct() C.ntg_async_struct {
	var s C.ntg_async_struct
	s.userData = unsafe.Pointer(f.cUser)
	s.errorCode = f.cErrCode
	s.errorMessage = f.cErrMsg
	s.promise = (C.ntg_async_callback)(unsafe.Pointer(C.musicbotNTGPromise))
	return s
}

func (f *ntgFuture) free() {
	C.free(unsafe.Pointer(f.cErrCode))
	C.free(unsafe.Pointer(f.cErrMsg))
	C.free(unsafe.Pointer(f.cUser))
}

//export musicbotNTGPromise
func musicbotNTGPromise(userData unsafe.Pointer) {
	f := cgo.Handle(*(*C.uintptr_t)(userData)).Value().(*ntgFuture)
	select {
	case f.done <- struct{}{}:
	default:
	}
}

func (f *ntgFuture) wait(op string) error {
	select {
	case <-f.done:
	case <-time.After(30 * time.Second):
		// Leak the handle on purpose: the native side may still call
		// the promise later, and deleting it would crash.
		return fmt.Errorf("ntgcalls %s: timed out waiting for native completion", op)
	}
	f.handle.Delete()
	defer f.free()
	if *f.cErrCode != 0 {
		msg := ""
		if *f.cErrMsg != nil {
			msg = C.GoString(*f.cErrMsg)
			C.free(unsafe.Pointer(*f.cErrMsg))
		}
		if msg != "" {
			return fmt.Errorf("ntgcalls %s: %s (code %d)", op, msg, int(*f.cErrCode))
		}
		return fmt.Errorf("ntgcalls %s: error code %d", op, int(*f.cErrCode))
	}
	return nil
}

type cgoNTGEngine struct {
	ptr    C.uintptr_t
	logger *slog.Logger
	handle cgo.Handle
	cUser  *C.uintptr_t

	mu     sync.Mutex
	connCB func(chatID int64, state ntgConnectionState)
}

var ntgLoggerOnce sync.Once
var ntgLogSink struct {
	mu     sync.Mutex
	logger *slog.Logger
}

func newNTGEngine(logger *slog.Logger) (ntgEngine, error) {
	if logger == nil {
		logger = slog.Default()
	}
	ntgLoggerOnce.Do(func() {
		C.ntg_register_logger((C.ntg_log_message_callback)(unsafe.Pointer(C.musicbotNTGLog)))
	})
	ntgLogSink.mu.Lock()
	ntgLogSink.logger = logger
	ntgLogSink.mu.Unlock()

	e := &cgoNTGEngine{logger: logger}
	e.handle = cgo.NewHandle(e)
	e.cUser = (*C.uintptr_t)(C.malloc(C.size_t(unsafe.Sizeof(C.uintptr_t(0)))))
	*e.cUser = C.uintptr_t(e.handle)
	e.ptr = C.ntg_init()
	if e.ptr == 0 {
		e.handle.Delete()
		return nil, fmt.Errorf("ntgcalls ntg_init returned null")
	}
	C.ntg_on_connection_change(e.ptr, (C.ntg_connection_callback)(unsafe.Pointer(C.musicbotNTGConnection)), unsafe.Pointer(e.cUser))
	C.ntg_on_stream_end(e.ptr, (C.ntg_stream_callback)(unsafe.Pointer(C.musicbotNTGStreamEnd)), unsafe.Pointer(e.cUser))
	logger.Info("ntgcalls engine initialized", "version", e.Version())
	return e, nil
}

//export musicbotNTGConnection
func musicbotNTGConnection(ptr C.uintptr_t, chatID C.int64_t, info C.ntg_network_info_struct, userData unsafe.Pointer) {
	e := cgo.Handle(*(*C.uintptr_t)(userData)).Value().(*cgoNTGEngine)
	var state ntgConnectionState
	switch info.state {
	case C.NTG_STATE_CONNECTING:
		state = ntgStateConnecting
	case C.NTG_STATE_CONNECTED:
		state = ntgStateConnected
	case C.NTG_STATE_TIMEOUT:
		state = ntgStateTimeout
	case C.NTG_STATE_FAILED:
		state = ntgStateFailed
	case C.NTG_STATE_CLOSED:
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
func musicbotNTGStreamEnd(ptr C.uintptr_t, chatID C.int64_t, streamType C.ntg_stream_type_enum, device C.ntg_stream_device_enum, userData unsafe.Pointer) {
	e := cgo.Handle(*(*C.uintptr_t)(userData)).Value().(*cgoNTGEngine)
	e.logger.Info("ntgcalls stream end", "chat_id", int64(chatID), "stream_type", int(streamType))
}

//export musicbotNTGLog
func musicbotNTGLog(message C.ntg_log_message_struct) {
	ntgLogSink.mu.Lock()
	logger := ntgLogSink.logger
	ntgLogSink.mu.Unlock()
	if logger == nil {
		return
	}
	msg := C.GoString(message.message)
	switch message.level {
	case C.NTG_LOG_ERROR:
		logger.Error("ntgcalls", "message", msg)
	case C.NTG_LOG_WARNING:
		logger.Warn("ntgcalls", "message", msg)
	case C.NTG_LOG_INFO:
		logger.Info("ntgcalls", "message", msg)
	default:
		logger.Debug("ntgcalls", "message", msg)
	}
}

func (e *cgoNTGEngine) OnConnectionChange(cb func(chatID int64, state ntgConnectionState)) {
	e.mu.Lock()
	e.connCB = cb
	e.mu.Unlock()
}

func (e *cgoNTGEngine) Version() string {
	var buf *C.char
	if C.ntg_get_version(&buf) != 0 || buf == nil {
		return "unknown"
	}
	defer C.free(unsafe.Pointer(buf))
	return C.GoString(buf)
}

func (e *cgoNTGEngine) CreateCall(chatID int64) (string, error) {
	var buf *C.char
	f := newNTGFuture()
	C.ntg_create(e.ptr, C.int64_t(chatID), &buf, f.cStruct())
	if err := f.wait("create"); err != nil {
		return "", err
	}
	if buf == nil {
		return "", fmt.Errorf("ntgcalls create: empty join payload")
	}
	defer C.free(unsafe.Pointer(buf))
	return C.GoString(buf), nil
}

func (e *cgoNTGEngine) SetExternalSource(chatID int64, sampleRate uint32, channels uint8) error {
	input := C.CString("")
	defer C.free(unsafe.Pointer(input))
	mic := C.ntg_audio_description_struct{
		mediaSource:  C.NTG_EXTERNAL,
		input:        input,
		sampleRate:   C.uint32_t(sampleRate),
		channelCount: C.uint8_t(channels),
		keepOpen:     C.bool(true),
	}
	desc := C.ntg_media_description_struct{microphone: &mic}
	f := newNTGFuture()
	C.ntg_set_stream_sources(e.ptr, C.int64_t(chatID), C.NTG_STREAM_CAPTURE, desc, f.cStruct())
	return f.wait("set_stream_sources")
}

func (e *cgoNTGEngine) Connect(chatID int64, params string) error {
	cParams := C.CString(params)
	defer C.free(unsafe.Pointer(cParams))
	f := newNTGFuture()
	C.ntg_connect(e.ptr, C.int64_t(chatID), cParams, C.bool(false), f.cStruct())
	return f.wait("connect")
}

func (e *cgoNTGEngine) SendFrame(chatID int64, pcm []byte) error {
	if len(pcm) == 0 {
		return nil
	}
	f := newNTGFuture()
	C.ntg_send_external_frame(e.ptr, C.int64_t(chatID), C.NTG_STREAM_MICROPHONE,
		(*C.uint8_t)(unsafe.Pointer(&pcm[0])), C.int(len(pcm)),
		C.ntg_frame_data_struct{}, f.cStruct())
	return f.wait("send_external_frame")
}

func (e *cgoNTGEngine) Pause(chatID int64) error {
	f := newNTGFuture()
	C.ntg_pause(e.ptr, C.int64_t(chatID), f.cStruct())
	return f.wait("pause")
}

func (e *cgoNTGEngine) Resume(chatID int64) error {
	f := newNTGFuture()
	C.ntg_resume(e.ptr, C.int64_t(chatID), f.cStruct())
	return f.wait("resume")
}

func (e *cgoNTGEngine) Stop(chatID int64) error {
	f := newNTGFuture()
	C.ntg_stop(e.ptr, C.int64_t(chatID), f.cStruct())
	return f.wait("stop")
}

func (e *cgoNTGEngine) Close() {
	if e.ptr != 0 {
		C.ntg_destroy(e.ptr)
		e.ptr = 0
	}
	e.handle.Delete()
	C.free(unsafe.Pointer(e.cUser))
}
