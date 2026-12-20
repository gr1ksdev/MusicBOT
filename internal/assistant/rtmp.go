// RTMP backend (plan B): instead of speaking WebRTC packets as a
// participant, an external ffmpeg process publishes audio+video to
// Telegram's RTMP ingest using a stream key. Telegram then serves the
// call in stream mode to listeners — very stable playback, at the cost
// of higher latency and no other participant being able to speak.
package assistant

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/tg"

	"musicbot/internal/player"
	"musicbot/internal/stream"
)

// joinRTMPURL combines the API-returned base URL and stream key into the
// full ingest URL handed to ffmpeg. The stream key is a secret: it must
// never be logged.
func joinRTMPURL(url, key string) string {
	if key == "" {
		return url
	}
	if strings.Contains(url, key) {
		return url
	}
	return strings.TrimSuffix(url, "/") + "/" + key
}

// joinRTMP creates (or reuses) an RTMP-mode group call for ref and fetches
// fresh publishing credentials. joinMu must be held and s.joined must be nil.
func (s *GotdSession) joinRTMP(ctx context.Context, ref player.ChatRef) error {
	ch, err := s.resolveChannel(ctx, ref)
	if err != nil {
		return err
	}
	peer := ch.AsInputPeer()
	api := s.client.API()

	info, err := api.PhoneGetGroupCallStreamRtmpURL(ctx, &tg.PhoneGetGroupCallStreamRtmpURLRequest{
		Peer:   peer,
		Revoke: false,
	})
	if err != nil {
		return fmt.Errorf("get RTMP stream URL (assistant must be a group admin with manage-calls permission): %w", err)
	}

	call, err := s.fullCall(ctx, ch)
	created := false
	if err == nil {
		isRTMP, verr := s.callIsRTMP(ctx, call)
		if verr != nil {
			return verr
		}
		if !isRTMP {
			return fmt.Errorf("voice chat already active in WebRTC mode; end it before using RTMP mode")
		}
	} else if errors.Is(err, ErrNoActiveCall) {
		var rnd [4]byte
		if _, rerr := rand.Read(rnd[:]); rerr != nil {
			return fmt.Errorf("random id: %w", rerr)
		}
		updates, cerr := api.PhoneCreateGroupCall(ctx, &tg.PhoneCreateGroupCallRequest{
			Peer:       peer,
			RandomID:   int(binary.BigEndian.Uint32(rnd[:])),
			RtmpStream: true,
		})
		if cerr != nil {
			return fmt.Errorf("create RTMP group call (assistant must be a group admin with manage-calls permission): %w", cerr)
		}
		call = extractInputGroupCall(updates)
		if call == nil {
			call, err = s.fullCall(ctx, ch)
			if err != nil {
				return fmt.Errorf("find created RTMP call: %w", err)
			}
		}
		created = true
	} else {
		return err
	}

	s.mu.Lock()
	r := ref
	s.joined = &r
	s.pubURL = joinRTMPURL(info.URL, info.Key)
	s.pubCall = call
	s.pubCreated = created
	s.mu.Unlock()

	s.logger.Info("joined RTMP voice chat", "chat_id", ref.ID, "call_id", call.ID, "created", created)
	return nil
}

func (s *GotdSession) callIsRTMP(ctx context.Context, call *tg.InputGroupCall) (bool, error) {
	res, err := s.client.API().PhoneGetGroupCall(ctx, &tg.PhoneGetGroupCallRequest{Call: call})
	if err != nil {
		return false, fmt.Errorf("get group call info: %w", err)
	}
	gc, ok := res.Call.(*tg.GroupCall)
	if !ok {
		return false, fmt.Errorf("unexpected group call type %T", res.Call)
	}
	return gc.RtmpStream, nil
}

func extractInputGroupCall(updates tg.UpdatesClass) *tg.InputGroupCall {
	var list []tg.UpdateClass
	switch u := updates.(type) {
	case *tg.Updates:
		list = u.Updates
	case *tg.UpdatesCombined:
		list = u.Updates
	}
	for _, upd := range list {
		if uc, ok := upd.(*tg.UpdateGroupCall); ok {
			if gc, ok := uc.Call.(*tg.GroupCall); ok {
				return &tg.InputGroupCall{ID: gc.ID, AccessHash: gc.AccessHash}
			}
		}
	}
	return nil
}

// PublishEnabled reports whether this session publishes via RTMP files
// (true) or via RTP packets (false, the WebRTC default).
func (s *GotdSession) PublishEnabled() bool { return s.mode == ModeRTMP }

// Publish implements player.FilePublisher: it drives one ffmpeg RTMP
// publisher process for the prepared file, restarting it on seek/pause
// and switching to a silence+black-video "hold" loop while paused.
func (s *GotdSession) Publish(ctx context.Context, ref player.ChatRef, prepared *player.PreparedTrack, ctl player.TrackController) (player.PlayOutcome, error) {
	if s.mode != ModeRTMP {
		return player.PlayError, fmt.Errorf("Publish called on a non-RTMP session")
	}
	s.mu.Lock()
	joined := s.joined != nil && s.joined.ID == ref.ID
	pubURL := s.pubURL
	s.mu.Unlock()
	if !joined || pubURL == "" {
		return player.PlayError, ErrNotConnected
	}

	duration := prepared.Duration
	if duration <= 0 {
		if probe, err := stream.ProbeFile(ctx, s.ffprobePath, prepared.FilePath); err == nil {
			duration = probe.Duration
		}
	}

	var (
		cmd        *exec.Cmd
		cancel     context.CancelFunc
		done       chan error
		stderrBuf  *bytes.Buffer
		holdActive bool
	)
	stop := func() {
		if cancel == nil {
			return
		}
		cancel()
		if done != nil {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				if cmd != nil && cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				<-done
			}
		}
		cmd, cancel, done, stderrBuf = nil, nil, nil, nil
		holdActive = false
	}
	start := func(args []string, hold bool) error {
		ctx2, cancel2 := context.WithCancel(ctx)
		c := exec.CommandContext(ctx2, s.ffmpegPath, args...)
		buf := &bytes.Buffer{}
		c.Stderr = buf
		if err := c.Start(); err != nil {
			cancel2()
			return fmt.Errorf("start ffmpeg RTMP publisher: %w", err)
		}
		cmd, cancel, stderrBuf = c, cancel2, buf
		done = make(chan error, 1)
		d := done
		go func() { d <- c.Wait() }()
		holdActive = hold
		return nil
	}
	defer stop()

	paused := ctl.Paused()
	pos := time.Duration(0)
	ctl.ReportPosition(pos)
	if paused {
		if err := start(buildRTMPHoldArgs(pubURL), true); err != nil {
			return player.PlayError, err
		}
	} else {
		if err := start(buildRTMPFileArgs(prepared.FilePath, 0, pubURL), false); err != nil {
			return player.PlayError, err
		}
	}
	s.logger.Info("RTMP publishing started", "title", prepared.Title, "paused", paused)

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			stop()
			return player.PlayStopped, nil

		case err := <-done:
			// Current publisher exited on its own.
			tail := ""
			if stderrBuf != nil {
				tail = tailString(stderrBuf.String(), 300)
			}
			cmd, cancel, done, stderrBuf = nil, nil, nil, nil
			wasHold := holdActive
			holdActive = false
			if ctx.Err() != nil {
				return player.PlayStopped, nil
			}
			if wasHold {
				return player.PlayError, fmt.Errorf("RTMP hold publisher exited: %v %s", err, tail)
			}
			if err != nil && !(duration > 0 && pos >= duration-2*time.Second) {
				return player.PlayError, fmt.Errorf("RTMP publisher exited early: %v %s", err, tail)
			}
			return player.PlayEnded, nil

		case delta := <-ctl.Seeks():
			target := pos + delta
			if target < 0 {
				target = 0
			}
			if duration > 0 {
				maxPos := duration - time.Second
				if maxPos < 0 {
					maxPos = 0
				}
				if target > maxPos {
					target = maxPos
				}
			}
			stop()
			pos = target
			ctl.ReportPosition(pos) // seek reflects immediately
			var err error
			if paused {
				err = start(buildRTMPHoldArgs(pubURL), true)
			} else {
				err = start(buildRTMPFileArgs(prepared.FilePath, target, pubURL), false)
			}
			if err != nil {
				return player.PlayError, err
			}

		case <-ticker.C:
			if ctl.TakeStop() {
				stop()
				return player.PlayStopped, nil
			}
			if ctl.TakeSkip() {
				stop()
				return player.PlaySkipped, nil
			}
			if ctl.Paused() != paused {
				paused = ctl.Paused()
				stop()
				var err error
				if paused {
					err = start(buildRTMPHoldArgs(pubURL), true)
				} else {
					err = start(buildRTMPFileArgs(prepared.FilePath, pos, pubURL), false)
				}
				if err != nil {
					return player.PlayError, err
				}
				continue
			}
			if !paused && !holdActive {
				pos += 100 * time.Millisecond
				if duration > 0 && pos > duration {
					pos = duration
				}
				ctl.ReportPosition(pos)
			}
		}
	}
}

func tailString(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}

const (
	rtmpVideoSize    = "640x360"
	rtmpVideoRate    = "15"
	rtmpVideoBitrate = "800k"
	rtmpAudioBitrate = "256k"
)

// buildRTMPFileArgs builds the ffmpeg command publishing one audio file
// (with a silent black video loop, as Telegram RTMP ingest expects video)
// to the RTMP output. -re paces both inputs in real time.
func buildRTMPFileArgs(file string, offset time.Duration, output string) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-re"}
	if offset > 0 {
		args = append(args, "-ss", strconv.FormatFloat(offset.Seconds(), 'f', 3, 64))
	}
	args = append(args,
		"-i", file,
		"-re", "-f", "lavfi", "-i", "color=c=black:s="+rtmpVideoSize+":r="+rtmpVideoRate,
		"-map", "0:a:0", "-map", "1:v:0",
	)
	args = append(args, rtmpEncodeArgs()...)
	args = append(args, "-shortest", "-f", "flv", "-rtmp_live", "live", "-rtmp_buffer", "100", output)
	return args
}

// buildRTMPHoldArgs builds the pause "hold" publisher: black video loop
// plus silence, looping indefinitely until replaced.
func buildRTMPHoldArgs(output string) []string {
	args := []string{"-hide_banner", "-loglevel", "error",
		"-re", "-f", "lavfi", "-i", "color=c=black:s=" + rtmpVideoSize + ":r=" + rtmpVideoRate,
		"-re", "-f", "lavfi", "-i", "anullsrc=channel_layout=stereo:sample_rate=44100",
		"-map", "1:a:0", "-map", "0:v:0",
	}
	args = append(args, rtmpEncodeArgs()...)
	args = append(args, "-f", "flv", "-rtmp_live", "live", "-rtmp_buffer", "100", output)
	return args
}

func rtmpEncodeArgs() []string {
	return []string{
		"-c:v", "libx264", "-preset", "veryfast",
		"-b:v", rtmpVideoBitrate, "-maxrate", rtmpVideoBitrate, "-bufsize", "1600k",
		"-pix_fmt", "yuv420p", "-r", rtmpVideoRate, "-g", rtmpVideoRate,
		"-c:a", "aac", "-b:a", rtmpAudioBitrate, "-ac", "2", "-ar", "44100",
	}
}
