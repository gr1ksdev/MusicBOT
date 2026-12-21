// NTgCalls voice engine: the native NTgCalls library (C bindings via
// CGO, build tag "ntgcalls") negotiates and transmits the group call
// instead of gotd/pion, whose ICE join can burn tens of seconds on some
// networks (measured ~25s with the track already cached). The assistant
// account, session and all MTProto signaling stay on gotd: CreateCall
// produces the join payload, phone.joinGroupCall goes through gotd, and
// the response params go back into NTgCalls Connect.
//
// NTgCalls does not consume RTP packets, so this session implements
// player.FilePublisher: Publish
// receives the prepared cache file and feeds NTgCalls external PCM
// frames (s16le, 48 kHz stereo, 10 ms chunks paced in real time) from
// an ffmpeg pipe, with the Opus encoder bitrate set explicitly
// (ntgAudioBitrate — the lib default is the 32 kbps voice rate).
//
// Frame size is load-bearing: the lib's audio sink works in 10 ms
// frames (AudioSink::frame_time/frame_size_of in the v4 source) and
// send_pcm ignores the byte count it is handed, declaring
// sample_rate/100 samples per call. Feeding 20 ms chunks therefore
// drops the second half of every chunk — measured in a real call as
// chopped audio and a flickering "speaking" indicator. Frames here
// are exactly 10 ms, paced at 10 ms, each stamped with its capture
// time like the lib's own readers do.
// Pause/resume map to the native NTgCalls controls; skip/stop/seek
// restart or stop the pipe.
//
// Without the build tag this file still compiles; only the native
// engine constructor is stubbed (ntgcalls_stub.go) and selecting
// VOICE_ENGINE=ntgcalls fails fast with build instructions instead of
// silently falling back.
package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"

	"github.com/gotd/td/tg"

	"musicbot/internal/player"
	"musicbot/internal/stream"
)

// Voice engines selectable via VOICE_ENGINE.
const (
	EngineGotd     = "gotd"
	EngineNTgCalls = "ntgcalls"
)

// ntgConnectionState mirrors ntg_connection_state_enum.
type ntgConnectionState int

const (
	ntgStateConnecting ntgConnectionState = iota
	ntgStateConnected
	ntgStateTimeout
	ntgStateFailed
	ntgStateClosed
)

func (s ntgConnectionState) String() string {
	switch s {
	case ntgStateConnecting:
		return "connecting"
	case ntgStateConnected:
		return "connected"
	case ntgStateTimeout:
		return "timeout"
	case ntgStateFailed:
		return "failed"
	case ntgStateClosed:
		return "closed"
	default:
		return fmt.Sprintf("state(%d)", int(s))
	}
}

// ntgEngine is the slice of the NTgCalls C API this session needs. The
// real implementation is CGO (ntgcalls_cgo.go, build tag ntgcalls);
// tests use a fake.
type ntgEngine interface {
	// CreateCall creates the call object and returns the join payload
	// JSON for phone.joinGroupCall params.
	CreateCall(chatID int64) (string, error)
	// SetExternalSource declares the microphone as external PCM frames
	// at the given sample rate / channel count, with the Opus encoder
	// bitrate in bps (the v4 lib honors it; older libs capped at
	// 32 kbps with no knob).
	SetExternalSource(chatID int64, sampleRate uint32, channels uint8, bitrate uint32) error
	// Connect hands the joinGroupCall response params to the engine.
	Connect(chatID int64, params string) error
	// SendFrame sends one 10 ms PCM frame stamped with its capture
	// time (unix ms), mirroring the lib's internal readers.
	SendFrame(chatID int64, pcm []byte, captureMs int64) error
	Pause(chatID int64) error
	Resume(chatID int64) error
	Stop(chatID int64) error
	// OnConnectionChange registers the (single) connection callback.
	OnConnectionChange(cb func(chatID int64, state ntgConnectionState))
	Version() string
	Close()
}

// NewVoiceSession wraps base with the selected voice engine. "gotd"
// returns base unchanged (pion WebRTC). "ntgcalls" returns a session
// whose join/transmit go through NTgCalls while base keeps the MTProto
// account (signaling, media download, group resolution).
func NewVoiceSession(base *GotdSession, engine string, logger *slog.Logger) (player.VoiceSession, error) {
	switch engine {
	case "", EngineGotd:
		return base, nil
	case EngineNTgCalls:
		eng, err := newNTGEngine(logger)
		if err != nil {
			return nil, err
		}
		return newNTGSession(base, eng, logger), nil
	default:
		return nil, fmt.Errorf("VOICE_ENGINE desconhecido %q (use \"gotd\" ou \"ntgcalls\")", engine)
	}
}

type ntgSession struct {
	base    *GotdSession
	engine  ntgEngine
	logger  *slog.Logger
	bitrate uint32

	mu       sync.Mutex
	joined   *player.ChatRef
	call     *tg.InputGroupCall
	source   int // audio SSRC from the join payload, for phone.leaveGroupCall
	connWait chan error
}

func newNTGSession(base *GotdSession, eng ntgEngine, logger *slog.Logger) *ntgSession {
	if logger == nil {
		logger = slog.Default()
	}
	s := &ntgSession{base: base, engine: eng, logger: logger, bitrate: ntgBitrateFromEnv(logger)}
	eng.OnConnectionChange(s.onConnectionChange)
	return s
}

func (s *ntgSession) onConnectionChange(chatID int64, state ntgConnectionState) {
	s.logger.Info("ntgcalls connection state", "chat_id", chatID, "state", state.String())
	s.mu.Lock()
	wait := s.connWait
	joined := s.joined
	s.mu.Unlock()
	if wait == nil || joined == nil || joined.ID != chatID {
		return
	}
	switch state {
	case ntgStateConnected:
		select {
		case wait <- nil:
		default:
		}
	case ntgStateFailed, ntgStateTimeout, ntgStateClosed:
		select {
		case wait <- fmt.Errorf("ntgcalls connection %s", state):
		default:
		}
	}
}

// Join enters the active voice chat via NTgCalls, with gotd carrying
// the phone.joinGroupCall signaling. Join duration is logged in parts
// so it can be compared with the gotd/pion join on the same network.
func (s *ntgSession) Join(ctx context.Context, ref player.ChatRef) error {
	if err := s.base.waitReady(ctx); err != nil {
		return err
	}
	s.base.joinMu.Lock()
	defer s.base.joinMu.Unlock()

	s.mu.Lock()
	if s.joined != nil {
		joinedID := s.joined.ID
		s.mu.Unlock()
		if joinedID == ref.ID {
			return nil
		}
		return ErrBusy
	}
	s.mu.Unlock()

	s.base.mu.Lock()
	self := s.base.self
	s.base.mu.Unlock()
	if self == nil {
		return ErrNotConnected
	}

	started := time.Now()
	call, err := s.base.resolveGroupCall(ctx, ref)
	if err != nil {
		return err
	}
	resolveDur := time.Since(started)

	payload, err := s.engine.CreateCall(ref.ID)
	if err != nil {
		s.logger.Warn("ntgcalls join failed", "chat_id", ref.ID, "stage", "create_call", "error", err)
		return fmt.Errorf("ntgcalls create call: %w", err)
	}
	// From here on, any failure must tear the engine call down so a
	// retry starts clean; the failure itself stays visible (WARN here,
	// player WARN + panel error upstream).
	fail := func(stage string, err error) error {
		_ = s.engine.Stop(ref.ID)
		s.mu.Lock()
		s.joined = nil
		s.call = nil
		s.connWait = nil
		s.mu.Unlock()
		s.logger.Warn("ntgcalls join failed", "chat_id", ref.ID, "stage", stage, "duration", time.Since(started).String(), "error", err)
		return err
	}

	if err := s.engine.SetExternalSource(ref.ID, ntgSampleRate, ntgChannels, s.bitrate); err != nil {
		return fail("set_stream_sources", fmt.Errorf("ntgcalls set stream sources: %w", err))
	}

	wait := make(chan error, 1)
	s.mu.Lock()
	r := ref
	s.joined = &r
	s.call = call
	s.source = parseJoinSSRC(payload)
	s.connWait = wait
	s.mu.Unlock()

	rpcStarted := time.Now()
	updates, err := s.base.client.API().PhoneJoinGroupCall(ctx, &tg.PhoneJoinGroupCallRequest{
		Muted:        false,
		VideoStopped: true,
		Call:         call,
		JoinAs:       &tg.InputPeerUser{UserID: self.ID, AccessHash: self.AccessHash},
		Params:       tg.DataJSON{Data: payload},
	})
	if err != nil {
		return fail("join_group_call", fmt.Errorf("phone.joinGroupCall: %w", err))
	}
	rpcDur := time.Since(rpcStarted)

	resultParams, found := extractConnectionParams(updates)
	if !found {
		// The official example falls back to a null transport; the
		// engine then fails visibly in Connect/wait instead of us
		// inventing params.
		s.logger.Warn("ntgcalls join: no updateGroupCallConnection in join response", "chat_id", ref.ID)
		resultParams = `{"transport": null}`
	}
	if err := s.engine.Connect(ref.ID, resultParams); err != nil {
		return fail("connect", fmt.Errorf("ntgcalls connect: %w", err))
	}

	connectStarted := time.Now()
	select {
	case err := <-wait:
		if err != nil {
			return fail("connection", err)
		}
	case <-ctx.Done():
		return fail("connection", fmt.Errorf("ntgcalls join: %w", ctx.Err()))
	case <-time.After(ntgJoinTimeout):
		return fail("connection", fmt.Errorf("ntgcalls join timed out after %s waiting for connected state", ntgJoinTimeout))
	}
	s.mu.Lock()
	s.connWait = nil
	s.mu.Unlock()

	s.logger.Info("joined voice chat (ntgcalls)",
		"chat_id", ref.ID, "call_id", call.ID,
		"join_duration", time.Since(started).String(),
		"resolve_duration", resolveDur.String(),
		"join_rpc_duration", rpcDur.String(),
		"connect_duration", time.Since(connectStarted).String(),
		"ntgcalls_version", s.engine.Version())
	return nil
}

const ntgJoinTimeout = 20 * time.Second

// WriteAudio is not used with NTgCalls (no RTP input); Publish feeds
// external PCM frames instead. Kept to satisfy player.VoiceSession.
func (s *ntgSession) WriteAudio(*rtp.Packet) error {
	return fmt.Errorf("ntgcalls engine does not accept RTP packets (audio is published as external PCM frames)")
}

func (s *ntgSession) Leave(ctx context.Context, ref player.ChatRef) error {
	s.base.joinMu.Lock()
	defer s.base.joinMu.Unlock()

	s.mu.Lock()
	if s.joined == nil || s.joined.ID != ref.ID {
		s.mu.Unlock()
		return nil
	}
	call := s.call
	source := s.source
	s.joined = nil
	s.call = nil
	s.connWait = nil
	s.mu.Unlock()

	stopErr := s.engine.Stop(ref.ID)
	if call != nil {
		leaveCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := s.base.client.API().PhoneLeaveGroupCall(leaveCtx, &tg.PhoneLeaveGroupCallRequest{
			Call:   call,
			Source: source,
		})
		cancel()
		if err != nil {
			s.logger.Warn("ntgcalls leave: phone.leaveGroupCall failed", "chat_id", ref.ID, "error", err)
		}
	}
	if stopErr != nil {
		return fmt.Errorf("ntgcalls stop: %w", stopErr)
	}
	s.logger.Info("left voice chat (ntgcalls)", "chat_id", ref.ID)
	return nil
}

// PublishEnabled: NTgCalls always publishes files (external frames).
func (s *ntgSession) PublishEnabled() bool { return true }

// Close releases the native engine. The accounts pool closes each
// account's voice session on removal/shutdown; a closed session must
// not join again.
func (s *ntgSession) Close() error {
	s.engine.Close()
	return nil
}

const (
	ntgSampleRate = 48000
	ntgChannels   = 2
	// Opus encoder bitrate for the external PCM source. Matches the
	// gotd path's 192k transcode; without it NTgCalls encodes at the
	// 32 kbps voice default (measured in a real call, audibly worse).
	ntgAudioBitrate = 192000
	// 10 ms of s16le stereo at 48 kHz — the lib sink's frame size
	// (see the package comment; 20 ms chunks get half dropped).
	ntgFrameBytes = ntgSampleRate / 100 * ntgChannels * 2
	ntgFrameDur   = 10 * time.Millisecond
)

// ntgBitrateFromEnv lets Gabriel A/B the encoder bitrate without a
// rebuild (NTGCALLS_BITRATE_BPS=96000). Invalid values fall back to
// the default with a WARN instead of failing the join.
func ntgBitrateFromEnv(logger *slog.Logger) uint32 {
	raw := strings.TrimSpace(os.Getenv("NTGCALLS_BITRATE_BPS"))
	if raw == "" {
		return ntgAudioBitrate
	}
	v, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || v < 16000 || v > 510000 {
		logger.Warn("NTGCALLS_BITRATE_BPS inválido, usando padrão",
			"value", raw, "default_bps", ntgAudioBitrate)
		return ntgAudioBitrate
	}
	return uint32(v)
}

// Publish implements player.FilePublisher: ffmpeg decodes the cache
// file to PCM and frames are paced into NTgCalls in real time.
// Pause/resume use the native engine controls (feeding stops while
// paused); seek restarts ffmpeg at the offset; skip/stop end the
// track without leaving the call.
func (s *ntgSession) Publish(ctx context.Context, ref player.ChatRef, prepared *player.PreparedTrack, ctl player.TrackController) (player.PlayOutcome, error) {
	s.mu.Lock()
	joined := s.joined != nil && s.joined.ID == ref.ID
	s.mu.Unlock()
	if !joined {
		return player.PlayError, ErrNotConnected
	}

	duration := prepared.Duration
	if duration <= 0 {
		if probe, err := stream.ProbeFile(ctx, s.base.ffprobePath, prepared.FilePath); err == nil {
			duration = probe.Duration
		}
	}

	paused := ctl.Paused()
	pos := time.Duration(0)
	ctl.ReportPosition(pos)

	type pcmSource struct {
		r      io.ReadCloser
		cancel context.CancelFunc
		done   chan error
		stderr *bytes.Buffer
	}
	var src *pcmSource
	stopSrc := func() {
		if src == nil {
			return
		}
		src.cancel()
		_ = src.r.Close()
		select {
		case <-src.done:
		case <-time.After(5 * time.Second):
		}
		src = nil
	}
	startSrc := func(offset time.Duration) error {
		stopSrc()
		cctx, cancel := context.WithCancel(ctx)
		cmd := exec.CommandContext(cctx, s.base.ffmpegPath, buildNTGPCMArgs(prepared.FilePath, offset)...)
		buf := &bytes.Buffer{}
		cmd.Stderr = buf
		// Own pipe instead of StdoutPipe: cmd.Wait closes a StdoutPipe
		// when the process exits, discarding PCM still buffered in it.
		stdout, pipeW, err := os.Pipe()
		if err != nil {
			cancel()
			return fmt.Errorf("ffmpeg PCM pipe: %w", err)
		}
		cmd.Stdout = pipeW
		if err := cmd.Start(); err != nil {
			cancel()
			_ = stdout.Close()
			_ = pipeW.Close()
			return fmt.Errorf("start ffmpeg PCM decoder: %w", err)
		}
		_ = pipeW.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		src = &pcmSource{r: stdout, cancel: cancel, done: done, stderr: buf}
		return nil
	}
	defer stopSrc()

	if err := startSrc(0); err != nil {
		return player.PlayError, err
	}
	if paused {
		_ = s.engine.Pause(ref.ID)
	}
	s.logger.Info("ntgcalls publishing started", "chat_id", ref.ID, "title", prepared.Title, "paused", paused,
		"route", "external-pcm", "bitrate_bps", s.bitrate, "frame_ms", ntgFrameDur.Milliseconds())

	frame := make([]byte, ntgFrameBytes)
	// Pacing instrumentation: a healthy publish sends one frame per
	// 10 ms tick; gaps mean our loop (or the machine) stalled and
	// the call heard silence. Summarized once at the end so the log
	// stays clean during playback.
	var framesSent, lateFrames int64
	var maxGap time.Duration
	var lastSend time.Time
	defer func() {
		if framesSent > 0 {
			s.logger.Info("ntgcalls publishing stats", "chat_id", ref.ID,
				"frames", framesSent, "late_frames", lateFrames,
				"max_gap_ms", maxGap.Milliseconds())
		}
	}()
	ticker := time.NewTicker(ntgFrameDur)
	defer ticker.Stop()
	seekCh := ctl.Seeks()
	controlTicker := time.NewTicker(50 * time.Millisecond)
	defer controlTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return player.PlayStopped, nil

		case delta := <-seekCh:
			target := pos + delta
			if target < 0 {
				target = 0
			}
			if duration > 0 && target > duration-time.Second {
				target = duration - time.Second
				if target < 0 {
					target = 0
				}
			}
			if err := startSrc(target); err != nil {
				return player.PlayError, err
			}
			pos = target
			ctl.ReportPosition(pos) // seek reflects immediately

		case <-controlTicker.C:
			if ctl.TakeStop() {
				return player.PlayStopped, nil
			}
			if ctl.TakeSkip() {
				return player.PlaySkipped, nil
			}
			if ctl.Paused() != paused {
				paused = ctl.Paused()
				if paused {
					if err := s.engine.Pause(ref.ID); err != nil {
						s.logger.Warn("ntgcalls pause failed", "chat_id", ref.ID, "error", err)
					}
				} else {
					if err := s.engine.Resume(ref.ID); err != nil {
						s.logger.Warn("ntgcalls resume failed", "chat_id", ref.ID, "error", err)
					}
				}
			}

		case <-ticker.C:
			if paused {
				continue
			}
			n, err := io.ReadFull(src.r, frame)
			if n > 0 {
				// Pad a short final chunk with silence so the engine
				// always receives whole 10 ms frames.
				for i := n; i < len(frame); i++ {
					frame[i] = 0
				}
				now := time.Now()
				if serr := s.engine.SendFrame(ref.ID, frame, now.UnixMilli()); serr != nil {
					return player.PlayError, fmt.Errorf("ntgcalls send frame: %w", serr)
				}
				if !lastSend.IsZero() {
					if gap := now.Sub(lastSend); gap > maxGap {
						maxGap = gap
					}
					if now.Sub(lastSend) > 25*time.Millisecond {
						lateFrames++
					}
				}
				lastSend = now
				framesSent++
				pos += ntgFrameDur
				// ~4 reports/s keeps the progress bar honest
				// without locking the player per frame. Paused
				// never reaches here, so the position freezes.
				if framesSent%25 == 0 {
					ctl.ReportPosition(pos)
				}
			}
			if err != nil {
				if ctx.Err() != nil {
					return player.PlayStopped, nil
				}
				if err == io.EOF || err == io.ErrUnexpectedEOF {
					if duration > 0 && pos < duration-2*time.Second {
						tail := tailString(src.stderr.String(), 300)
						return player.PlayError, fmt.Errorf("ffmpeg PCM decoder ended early at %s of %s %s", pos, duration, tail)
					}
					return player.PlayEnded, nil
				}
				return player.PlayError, fmt.Errorf("read PCM frames: %w", err)
			}
		}
	}
}

// buildNTGPCMArgs decodes a cache file to raw s16le 48 kHz stereo PCM
// on stdout, starting at offset. Pacing is done by the caller.
func buildNTGPCMArgs(file string, offset time.Duration) []string {
	args := []string{"-hide_banner", "-loglevel", "error"}
	if offset > 0 {
		args = append(args, "-ss", strconv.FormatFloat(offset.Seconds(), 'f', 3, 64))
	}
	args = append(args,
		"-i", file,
		"-vn", "-ac", strconv.Itoa(ntgChannels), "-ar", strconv.Itoa(ntgSampleRate),
		"-f", "s16le", "pipe:1",
	)
	return args
}

// extractConnectionParams pulls the updateGroupCallConnection params
// (non-presentation) out of a phone.joinGroupCall response.
func extractConnectionParams(updates tg.UpdatesClass) (string, bool) {
	var list []tg.UpdateClass
	switch u := updates.(type) {
	case *tg.Updates:
		list = u.Updates
	case *tg.UpdatesCombined:
		list = u.Updates
	}
	for _, upd := range list {
		if uc, ok := upd.(*tg.UpdateGroupCallConnection); ok && !uc.Presentation {
			return uc.Params.Data, true
		}
	}
	return "", false
}

// parseJoinSSRC reads the audio SSRC from a CreateCall join payload,
// for phone.leaveGroupCall's source field. Returns 0 when absent.
func parseJoinSSRC(payload string) int {
	var p struct {
		SSRC int `json:"ssrc"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return 0
	}
	return p.SSRC
}

// Native lib log levels (ntg_log_level in the C header).
const (
	ntgLogDebug   = 1
	ntgLogInfo    = 2
	ntgLogWarning = 4
	ntgLogError   = 8
)

// ntgHarmlessLibLogs are WARN/ERROR lines the native lib emits on
// every healthy join (no sound device in a bot, STUN skipped because
// Telegram's transport params carry the servers). They are not
// failures; by default they are suppressed so a real WARN stands
// out. With NTGCALLS_DEBUG they appear at debug level.
var ntgHarmlessLibLogs = []string{
	"Unable to set playout device",
	"Failed to initialize recording",
	"No STUN server configured",
	// v4 codec factory registers VP8/VP9/AV1 twice and warns about
	// its own duplicates on every join; audio-only bot, no effect.
	"Factory produced duplicate codecs",
}

// ntgLibLogLevel decides how a native lib log line is surfaced.
// Default: only real WARN/ERROR. The lib's INFO/DEBUG firehose
// (network lists every 2s, ICE candidates, TLS steps) and the known
// harmless lines only appear with NTGCALLS_DEBUG=1.
func ntgLibLogLevel(level int, msg string, debug bool) (slog.Level, bool) {
	for _, harmless := range ntgHarmlessLibLogs {
		if strings.Contains(msg, harmless) {
			return slog.LevelDebug, debug
		}
	}
	switch level {
	case ntgLogError:
		return slog.LevelError, true
	case ntgLogWarning:
		return slog.LevelWarn, true
	case ntgLogInfo:
		return slog.LevelInfo, debug
	default:
		return slog.LevelDebug, debug
	}
}

// tailString returns the last n bytes of s (trimmed), for error logs
// carrying an ffmpeg stderr tail.
func tailString(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}
