// Package player owns per-chat music queues and realtime playback into a
// Telegram group voice chat.
//
// Design notes (audio-cleanliness):
//   - Tracks are downloaded completely before playback; playback never
//     depends on the origin network mid-song.
//   - A producer goroutine pushes Opus frames into a small read-ahead
//     buffer; the sender emits exactly one packet every 20 ms.
//   - RTP sequence numbers and timestamps are continuous for the whole
//     call session and are never reset between tracks. Pause, buffering,
//     seek and track changes emit silence frames instead of freezing the
//     RTP clock.
//   - Only one chat plays at a time in the MVP (one assistant account).
package player

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/pion/rtp"
)

// ChatRef identifies a Telegram chat for playback purposes.
type ChatRef struct {
	ID       int64
	Username string
}

// VoiceSession is the transport used to speak into a voice chat.
type VoiceSession interface {
	Join(ctx context.Context, ref ChatRef) error
	WriteAudio(pkt *rtp.Packet) error
	Leave(ctx context.Context, ref ChatRef) error
}

// QueueEntry is a resolved-but-not-yet-playing track.
type QueueEntry struct {
	Input            string
	Title            string
	RequestedByName  string
	RequestedByID    int64
	DurationEstimate time.Duration
	StreamURL        string
	MimeType         string
	CacheKey         string
	WebpageURL       string
	ThumbnailURL     string
	Artist           string
	// Source is the provider that resolved the entry ("fallen" or
	// "typetube"); empty means legacy/TypeTube. The actual download may
	// still come from the reserve provider — see PreparedTrack.Source.
	Source string
	// SourceURL is the provider's track page URL, used to download the
	// track through the primary provider (FallenAPI /api/track).
	SourceURL string

	// Media is retained by resolver implementations only if needed; the
	// player itself works with the fields above. Kept unexported semantics:
	// implementations may store adapter data here via StreamURL/MimeType.
}

// PreparedTrack is a track ready to be framed by a ProducerFactory.
type PreparedTrack struct {
	Title           string
	FilePath        string
	MimeType        string
	Duration        time.Duration
	RequestedByName string
	Input           string
	WebpageURL      string
	ThumbnailURL    string
	Artist          string
	CacheKey        string
	// Source is the provider whose file is actually on disk
	// ("fallen" or "typetube").
	Source string
}

// Preparer resolves user input to queue entries and downloads files.
type Preparer interface {
	Resolve(ctx context.Context, input, requestedByName string, requestedByID int64) ([]*QueueEntry, error)
	Prepare(ctx context.Context, entry *QueueEntry) (*PreparedTrack, error)
}

// FrameStream yields Opus frames (20 ms each) from a local file.
type FrameStream interface {
	Frames() <-chan []byte
	Close() error
}

// ProducerFactory starts a FrameStream for a local file at an offset.
type ProducerFactory interface {
	Start(ctx context.Context, path string, offset time.Duration) (FrameStream, error)
}

// PlayOutcome is returned by a FilePublisher for one track.
type PlayOutcome int

const (
	PlayEnded PlayOutcome = iota
	PlaySkipped
	PlayStopped
	PlayError
)

// TrackController exposes playback control state to a FilePublisher
// (e.g. the RTMP backend), so pause/skip/stop/seek keep working regardless
// of the transport in use.
type TrackController interface {
	Paused() bool
	TakeSkip() bool
	TakeStop() bool
	Seeks() <-chan time.Duration
}

// FilePublisher is an optional VoiceSession capability used instead of
// RTP packet publishing: the backend receives the prepared local file and
// drives playback itself (e.g. ffmpeg pushing RTMP to Telegram).
// PublishEnabled must return false when the backend should use the RTP
// path instead (a session may implement Publish for one mode only).
type FilePublisher interface {
	PublishEnabled() bool
	Publish(ctx context.Context, ref ChatRef, prepared *PreparedTrack, ctl TrackController) (PlayOutcome, error)
}

type State string

const (
	StateIdle      State = "idle"
	StatePreparing State = "preparing"
	StatePlaying   State = "playing"
	StatePaused    State = "paused"
)

// Snapshot is an immutable view of a chat player for UI rendering.
type Snapshot struct {
	ChatID       int64
	ChatUsername string
	State        State
	Current      *PreparedTrack
	CurrentTitle string
	// Current* expose display metadata for the now-playing panel even
	// while the current track is still being prepared (Current == nil).
	CurrentThumbURL   string
	CurrentArtist     string
	CurrentWebpageURL string
	Queue             []*QueueEntry
	Paused            bool
	Loop              bool
	Generation        int64
	Position          time.Duration
	LastError         string
	Running           bool
	WaitingForVC      bool
}

var ErrNothingPlaying = errors.New("nothing playing")

const (
	frameDuration     = 20 * time.Millisecond
	samplesPerFrame   = 960 // 48000 * 0.020
	defaultSilenceLen = 5   // frames of silence at track boundaries
)

var fallbackSilence = []byte{0xF8, 0xFF, 0xFE}

// Options configures a Manager.
type Options struct {
	Preparer  Preparer
	Voice     VoiceSession
	Producer  ProducerFactory
	Logger    *slog.Logger
	OnUpdate  func(Snapshot)
	Silence   []byte
	FrameDur  time.Duration // override for tests; default 20ms
	Startup   int           // frames to buffer before first music frame
	SeekStart int           // frames to buffer after a seek
	// IdleTimeout is how long the worker stays joined to the voice chat
	// after the queue empties before leaving. Default 10 minutes.
	IdleTimeout time.Duration
}

// Manager owns all per-chat players and enforces one active call (MVP).
type Manager struct {
	preparer    Preparer
	voice       VoiceSession
	producer    ProducerFactory
	logger      *slog.Logger
	onUpdate    func(Snapshot)
	silence     []byte
	frameDur    time.Duration
	startup     int
	seekBuf     int
	idleTimeout time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	slots  chan struct{}

	mu    sync.Mutex
	chats map[int64]*ChatPlayer
}

func NewManager(opts Options) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	silence := opts.Silence
	if len(silence) == 0 {
		silence = fallbackSilence
	}
	frameDur := opts.FrameDur
	if frameDur <= 0 {
		frameDur = frameDuration
	}
	startup := opts.Startup
	if startup <= 0 {
		startup = 50 // 1 second at 20ms
	}
	seekBuf := opts.SeekStart
	if seekBuf <= 0 {
		seekBuf = 10
	}
	idleTimeout := opts.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = 10 * time.Minute
	}
	return &Manager{
		preparer:    opts.Preparer,
		voice:       opts.Voice,
		producer:    opts.Producer,
		logger:      logger,
		onUpdate:    opts.OnUpdate,
		silence:     silence,
		frameDur:    frameDur,
		startup:     startup,
		seekBuf:     seekBuf,
		idleTimeout: idleTimeout,
		ctx:         ctx,
		cancel:      cancel,
		slots:       make(chan struct{}, 1),
		chats:       make(map[int64]*ChatPlayer),
	}
}

// Shutdown cancels all workers.
func (m *Manager) Shutdown() { m.cancel() }

func (m *Manager) getOrCreate(ref ChatRef) *ChatPlayer {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.chats[ref.ID]
	if !ok {
		p = &ChatPlayer{
			manager:    m,
			ref:        ref,
			state:      StateIdle,
			generation: 1,
			seeks:      make(chan time.Duration, 4),
			wake:       make(chan struct{}, 1),
		}
		m.chats[ref.ID] = p
		return p
	}
	if ref.Username != "" {
		p.mu.Lock()
		p.ref.Username = ref.Username
		p.mu.Unlock()
	}
	return p
}

// signalWake non-blockingly wakes a worker waiting in keep-alive idle.
func (p *ChatPlayer) signalWake() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Enqueue resolves input, appends it to the chat queue and returns the
// 1-based position (1 = playing/next-up front semantics: position counts
// queued entries after the currently-playing one).
// Enqueue resolves input (one track, or many for a playlist) and appends
// it to the chat queue. It returns a snapshot, the 1-based queue position
// of the first added entry, and how many entries were added.
func (m *Manager) Enqueue(ctx context.Context, ref ChatRef, input, requestedByName string, requestedByID int64) (Snapshot, int, int, error) {
	entries, err := m.preparer.Resolve(ctx, input, requestedByName, requestedByID)
	if err != nil {
		return Snapshot{}, 0, 0, err
	}
	if len(entries) == 0 {
		return Snapshot{}, 0, 0, fmt.Errorf("nenhuma música encontrada para %q", input)
	}
	p := m.getOrCreate(ref)
	p.mu.Lock()
	pos := len(p.queue) + 1
	p.queue = append(p.queue, entries...)
	p.lastErr = ""
	start := !p.running
	if start {
		p.running = true
		p.generation++
	}
	p.mu.Unlock()

	if start {
		go p.run()
	} else {
		p.signalWake()
	}
	snap := p.Snapshot()
	p.notify(snap)
	return snap, pos, len(entries), nil
}

func (m *Manager) Snapshot(ref ChatRef) (Snapshot, bool) {
	m.mu.Lock()
	p, ok := m.chats[ref.ID]
	m.mu.Unlock()
	if !ok {
		return Snapshot{ChatID: ref.ID, ChatUsername: ref.Username, State: StateIdle, Generation: 1}, false
	}
	return p.Snapshot(), true
}

// Resume (re)starts the worker for a chat with a non-empty queue. Used after
// a voice-chat join failure (admin starts the VC, then retries).
func (m *Manager) Resume(ref ChatRef) (Snapshot, error) {
	p := m.getOrCreate(ref)
	p.mu.Lock()
	if p.running {
		snap := p.snapshotLocked()
		p.mu.Unlock()
		p.signalWake()
		return snap, nil
	}
	if len(p.queue) == 0 && p.currentEntry == nil {
		p.mu.Unlock()
		return Snapshot{}, ErrNothingPlaying
	}
	p.running = true
	p.generation++
	p.mu.Unlock()
	go p.run()
	snap := p.Snapshot()
	p.notify(snap)
	return snap, nil
}

func (m *Manager) TogglePause(ref ChatRef) (Snapshot, bool) {
	p := m.getOrCreate(ref)
	p.mu.Lock()
	if p.state != StatePlaying && p.state != StatePaused && p.state != StatePreparing &&
		p.current == nil && p.currentEntry == nil && len(p.queue) == 0 {
		p.mu.Unlock()
		return p.Snapshot(), false
	}
	p.paused = !p.paused
	if p.current != nil {
		if p.paused {
			p.state = StatePaused
		} else {
			p.state = StatePlaying
		}
	}
	m.logger.Info("pause toggled", "chat_id", ref.ID, "paused", p.paused)
	p.mu.Unlock()
	snap := p.Snapshot()
	p.notify(snap)
	return snap, true
}

func (m *Manager) ToggleLoop(ref ChatRef) (Snapshot, bool) {
	p := m.getOrCreate(ref)
	p.mu.Lock()
	p.loop = !p.loop
	loop := p.loop
	p.mu.Unlock()
	snap := p.Snapshot()
	p.notify(snap)
	return snap, loop
}

func (m *Manager) Skip(ref ChatRef) (Snapshot, bool) {
	p := m.getOrCreate(ref)
	p.mu.Lock()
	if !p.running {
		// Worker is not running (e.g. waiting for a voice chat): dropping
		// the front entry is the sensible equivalent.
		if len(p.queue) == 0 {
			p.mu.Unlock()
			return p.Snapshot(), false
		}
		p.queue = p.queue[1:]
		p.mu.Unlock()
		snap := p.Snapshot()
		p.notify(snap)
		return snap, true
	}
	p.skipReq = true
	// Skipping explicitly means "play the next one": clear any paused
	// state so the next track starts audibly instead of in silence.
	p.paused = false
	p.mu.Unlock()
	m.logger.Info("skip requested", "chat_id", ref.ID)
	snap := p.Snapshot()
	p.notify(snap)
	return snap, true
}

func (m *Manager) Stop(ref ChatRef) (Snapshot, bool) {
	p := m.getOrCreate(ref)
	p.mu.Lock()
	had := p.running || len(p.queue) > 0 || p.currentEntry != nil
	p.queue = nil
	p.stopReq = true
	p.skipReq = true
	p.paused = false
	p.mu.Unlock()
	p.signalWake()
	snap := p.Snapshot()
	p.notify(snap)
	return snap, had
}

func (m *Manager) Seek(ref ChatRef, delta time.Duration) bool {
	p := m.getOrCreate(ref)
	select {
	case p.seeks <- delta:
		return true
	default:
		return false
	}
}

// ---- ChatPlayer ----

type ChatPlayer struct {
	manager *Manager
	ref     ChatRef

	mu           sync.Mutex
	queue        []*QueueEntry
	currentEntry *QueueEntry
	current      *PreparedTrack
	state        State
	paused       bool
	loop         bool
	running      bool
	stopReq      bool
	skipReq      bool
	lastErr      string
	generation   int64
	position     time.Duration
	seeks        chan time.Duration
	wake         chan struct{} // buffered(1) signal: new work / stop while idle-waiting

	// RTP counters: only touched by the worker goroutine that owns playback.
	seq     uint16
	ts      uint32
	prevSil bool
}

func (p *ChatPlayer) Snapshot() Snapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.snapshotLocked()
}

func (p *ChatPlayer) snapshotLocked() Snapshot {
	snap := Snapshot{
		ChatID:       p.ref.ID,
		ChatUsername: p.ref.Username,
		State:        p.state,
		Paused:       p.paused,
		Loop:         p.loop,
		Generation:   p.generation,
		Position:     p.position,
		LastError:    p.lastErr,
		Running:      p.running,
	}
	if p.current != nil {
		cur := *p.current
		snap.Current = &cur
		snap.CurrentTitle = cur.Title
		snap.CurrentThumbURL = cur.ThumbnailURL
		snap.CurrentArtist = cur.Artist
		snap.CurrentWebpageURL = cur.WebpageURL
	} else if p.currentEntry != nil {
		snap.CurrentTitle = p.currentEntry.Title
		snap.CurrentThumbURL = p.currentEntry.ThumbnailURL
		snap.CurrentArtist = p.currentEntry.Artist
		snap.CurrentWebpageURL = p.currentEntry.WebpageURL
	} else if len(p.queue) > 0 {
		// Nothing popped yet (just enqueued): surface the queue-front
		// track's metadata so the first panel already has thumb/link.
		e := p.queue[0]
		snap.CurrentTitle = e.Title
		snap.CurrentThumbURL = e.ThumbnailURL
		snap.CurrentArtist = e.Artist
		snap.CurrentWebpageURL = e.WebpageURL
	}
	if len(p.queue) > 0 {
		snap.Queue = append([]*QueueEntry(nil), p.queue...)
	}
	if p.state == StateIdle && len(p.queue) > 0 && !p.running {
		snap.WaitingForVC = true
	}
	return snap
}

// --- TrackController implementation (used by FilePublisher backends) ---

func (p *ChatPlayer) Paused() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.paused
}

func (p *ChatPlayer) TakeSkip() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	v := p.skipReq
	p.skipReq = false
	return v
}

func (p *ChatPlayer) TakeStop() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	v := p.stopReq
	p.stopReq = false
	return v
}

func (p *ChatPlayer) Seeks() <-chan time.Duration { return p.seeks }

func (p *ChatPlayer) notify(snap Snapshot) {
	if p.manager.onUpdate != nil {
		p.manager.onUpdate(snap)
	}
}

type outcome int

const (
	outcomeEnded outcome = iota
	outcomeSkipped
	outcomeStopped
	outcomeError
)

func (p *ChatPlayer) run() {
	m := p.manager
	ctx := m.ctx

	// One active call at a time (single assistant account in the MVP).
	select {
	case m.slots <- struct{}{}:
	case <-ctx.Done():
		p.mu.Lock()
		p.running = false
		p.mu.Unlock()
		return
	}
	defer func() { <-m.slots }()

	joined := false
	defer func() {
		p.mu.Lock()
		p.state = StateIdle
		p.current = nil
		p.currentEntry = nil
		p.running = false
		// A stopped/failed worker must not stay "paused" forever:
		// /resume after a join failure should start playing audibly.
		p.paused = false
		p.skipReq = false
		p.mu.Unlock()
		if joined {
			leaveCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = m.voice.Leave(leaveCtx, p.ref)
			cancel()
		}
		p.notify(p.Snapshot())
	}()

	for {
		if ctx.Err() != nil {
			return
		}

		p.mu.Lock()
		if p.stopReq {
			p.queue = nil
			p.stopReq = false
			p.skipReq = false
			p.state = StateIdle
			p.mu.Unlock()
			p.notify(p.Snapshot())
			return
		}
		if len(p.queue) == 0 {
			if !joined || m.idleTimeout <= 0 {
				p.state = StateIdle
				p.mu.Unlock()
				p.notify(p.Snapshot())
				return
			}
			// Keep-alive: stay joined to the voice chat waiting for the
			// next /play instead of leaving and paying the ICE join
			// cost again. Wakes on Enqueue/Stop/Resume or idle timeout.
			p.state = StateIdle
			p.mu.Unlock()
			p.notify(p.Snapshot())
			timer := time.NewTimer(m.idleTimeout)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-p.wake:
				timer.Stop()
				continue
			case <-timer.C:
				return
			}
		}
		entry := p.queue[0]
		p.queue = p.queue[1:]
		p.currentEntry = entry
		p.current = nil
		p.state = StatePreparing
		p.lastErr = ""
		p.position = 0
		p.mu.Unlock()
		p.notify(p.Snapshot())

		// Download/validate BEFORE joining: joining first can take a
		// minute of ICE retries, during which the resolved stream URL
		// ages and the user sits in a silent call. Preparing first also
		// means a failed join retry hits the download cache.
		prepared, err := m.preparer.Prepare(ctx, entry)
		if err != nil {
			p.mu.Lock()
			p.currentEntry = nil
			p.lastErr = err.Error()
			p.mu.Unlock()
			m.logger.Warn("prepare track failed", "chat_id", p.ref.ID, "title", entry.Title, "error", err)
			p.notify(p.Snapshot())
			continue
		}
		m.logger.Info("track prepared", "chat_id", p.ref.ID, "title", prepared.Title, "duration", prepared.Duration.String(), "file", prepared.FilePath)

		// Producer overlap (RTP path only): start ffmpeg now so frames
		// buffer while the ICE join below negotiates, instead of
		// starting it after the call connects.
		var preProducer FrameStream
		var preCancel context.CancelFunc
		cleanupPre := func() {
			if preProducer != nil {
				_ = preProducer.Close()
				preProducer = nil
			}
			if preCancel != nil {
				preCancel()
				preCancel = nil
			}
		}
		if _, isFP := m.filePublisher(); !isFP {
			pctx, pcancel := context.WithCancel(ctx)
			if prod, perr := m.producer.Start(pctx, prepared.FilePath, 0); perr == nil {
				preProducer = prod
				preCancel = pcancel
			} else {
				pcancel()
				m.logger.Warn("producer prestart failed; will retry at playback", "chat_id", p.ref.ID, "error", perr)
			}
		}

		if !joined {
			joinCtx, cancel := context.WithTimeout(ctx, 150*time.Second)
			err := m.voice.Join(joinCtx, p.ref)
			cancel()
			if err != nil {
				// Put the track back at the front and stop the worker.
				// A human can start the voice chat and use /resume.
				p.mu.Lock()
				p.queue = append([]*QueueEntry{entry}, p.queue...)
				p.currentEntry = nil
				p.state = StateIdle
				p.paused = false
				p.lastErr = err.Error()
				p.mu.Unlock()
				m.logger.Warn("voice join failed", "chat_id", p.ref.ID, "error", err)
				p.notify(p.Snapshot())
				cleanupPre()
				return
			}
			joined = true
			// Fresh RTP counters for this call session only.
			var b [6]byte
			_, _ = rand.Read(b[:])
			p.seq = binary.BigEndian.Uint16(b[0:2])
			p.ts = binary.BigEndian.Uint32(b[2:6])
			p.prevSil = true
		}

		p.mu.Lock()
		if p.stopReq {
			p.queue = nil
			p.stopReq = false
			p.skipReq = false
			p.currentEntry = nil
			p.state = StateIdle
			p.mu.Unlock()
			p.notify(p.Snapshot())
			cleanupPre()
			return
		}
		if p.skipReq {
			p.skipReq = false
			p.currentEntry = nil
			p.mu.Unlock()
			p.notify(p.Snapshot())
			cleanupPre()
			continue
		}
		p.current = prepared
		if p.paused {
			p.state = StatePaused
		} else {
			p.state = StatePlaying
		}
		p.mu.Unlock()
		p.notify(p.Snapshot())

		oc, playErr := p.playTrack(ctx, entry, prepared, preProducer)
		if preCancel != nil {
			preCancel()
			preCancel = nil
		}
		preProducer = nil

		p.mu.Lock()
		switch oc {
		case outcomeStopped:
			p.queue = nil
			p.stopReq = false
			p.skipReq = false
			p.current = nil
			p.currentEntry = nil
			p.state = StateIdle
			p.mu.Unlock()
			p.notify(p.Snapshot())
			return
		case outcomeError:
			p.current = nil
			p.currentEntry = nil
			p.state = StateIdle
			if playErr != nil {
				p.lastErr = playErr.Error()
			}
			// Voice errors are usually fatal for this session: requeue
			// the track and stop the worker so the user can retry.
			if playErr != nil && errors.Is(playErr, errVoiceWrite) {
				p.queue = append([]*QueueEntry{entry}, p.queue...)
				p.mu.Unlock()
				m.logger.Warn("playback voice error", "chat_id", p.ref.ID, "error", playErr)
				p.notify(p.Snapshot())
				return
			}
			p.mu.Unlock()
			m.logger.Warn("playback error, skipping track", "chat_id", p.ref.ID, "error", playErr)
			p.notify(p.Snapshot())
			continue
		default: // ended or skipped
			if oc == outcomeSkipped {
				p.paused = false
			}
			repeat := p.loop && oc == outcomeEnded
			p.current = nil
			p.currentEntry = nil
			p.state = StatePreparing
			if repeat {
				p.queue = append([]*QueueEntry{entry}, p.queue...)
			}
			p.mu.Unlock()
			p.notify(p.Snapshot())
			continue
		}
	}
}

var errVoiceWrite = errors.New("voice write failed")

func (m *Manager) filePublisher() (FilePublisher, bool) {
	fp, ok := m.voice.(FilePublisher)
	return fp, ok && fp.PublishEnabled()
}

func (p *ChatPlayer) playTrack(ctx context.Context, entry *QueueEntry, prepared *PreparedTrack, pre FrameStream) (outcome, error) {
	m := p.manager

	// RTMP/file backend: delegate the whole track to the publisher.
	if fp, ok := m.filePublisher(); ok {
		oc, err := fp.Publish(ctx, p.ref, prepared, p)
		switch oc {
		case PlayEnded:
			return outcomeEnded, err
		case PlaySkipped:
			return outcomeSkipped, err
		case PlayStopped:
			return outcomeStopped, err
		default:
			return outcomeError, err
		}
	}

	prodCtx, cancelProd := context.WithCancel(ctx)
	defer cancelProd()

	producer := pre
	if producer != nil {
		m.logger.Debug("using prestarted producer", "chat_id", p.ref.ID, "title", prepared.Title)
	}
	if producer == nil {
		var err error
		producer, err = m.producer.Start(prodCtx, prepared.FilePath, 0)
		if err != nil {
			return outcomeError, fmt.Errorf("start producer: %w", err)
		}
	}
	defer func() { _ = producer.Close() }()

	frames := producer.Frames()
	var buffer [][]byte
	bufHead := 0
	buffered := func() int { return len(buffer) - bufHead }
	pop := func() []byte {
		f := buffer[bufHead]
		buffer[bufHead] = nil
		bufHead++
		if bufHead == len(buffer) {
			buffer = buffer[:0]
			bufHead = 0
		} else if bufHead >= 512 {
			buffer = append(buffer[:0], buffer[bufHead:]...)
			bufHead = 0
		}
		return f
	}

	sourceEOF := false
	started := false
	startup := m.startup
	var offsetFrames int64
	var playedFrames int64
	silenceRemaining := 0
	var pending outcome = -1

	framesPerSec := int64(time.Second / m.frameDur)
	if framesPerSec <= 0 {
		framesPerSec = 50
	}
	durationFrames := int64(0)
	if prepared.Duration > 0 {
		durationFrames = int64(prepared.Duration/time.Millisecond) * framesPerSec / 1000
	}

	ticker := time.NewTicker(m.frameDur)
	defer ticker.Stop()

	for {
		// Handle seek requests between ticks.
		select {
		case <-ctx.Done():
			return outcomeStopped, nil
		case delta := <-p.seeks:
			if pending != -1 {
				// Seeking while flushing silence: cancel the pending end.
				pending = -1
				silenceRemaining = 0
			}
			curPos := time.Duration(offsetFrames+playedFrames) * m.frameDur
			target := curPos + delta
			if target < 0 {
				target = 0
			}
			if prepared.Duration > 0 && target > prepared.Duration-time.Second {
				target = prepared.Duration - time.Second
				if target < 0 {
					target = 0
				}
			}
			_ = producer.Close()
			next, serr := m.producer.Start(prodCtx, prepared.FilePath, target)
			if serr != nil {
				return outcomeError, fmt.Errorf("seek producer: %w", serr)
			}
			producer = next
			frames = producer.Frames()
			buffer = buffer[:0]
			bufHead = 0
			sourceEOF = false
			started = false
			startup = m.seekBuf
			offsetFrames = int64(target/time.Millisecond) * framesPerSec / 1000
			playedFrames = 0
			silenceRemaining = 3
			p.mu.Lock()
			p.position = target
			p.mu.Unlock()
			p.notify(p.Snapshot())
			continue
		case <-ticker.C:
		}

		// Poll shared flags on each tick.
		p.mu.Lock()
		paused := p.paused
		stop := p.stopReq
		skip := p.skipReq
		if skip {
			p.skipReq = false
		}
		p.mu.Unlock()

		if stop && pending == -1 {
			p.mu.Lock()
			p.stopReq = false
			p.mu.Unlock()
			pending = outcomeStopped
			silenceRemaining = defaultSilenceLen
			_ = producer.Close()
			cancelProd()
			sourceEOF = true
		} else if skip && pending == -1 {
			pending = outcomeSkipped
			silenceRemaining = defaultSilenceLen
			_ = producer.Close()
			cancelProd()
			sourceEOF = true
		}

		// Drain producer into the local read-ahead buffer (non-blocking).
		if pending == -1 && !paused && !sourceEOF {
		drain:
			for {
				select {
				case f, ok := <-frames:
					if !ok {
						sourceEOF = true
						break drain
					}
					buffer = append(buffer, f)
					if buffered() >= 1000 {
						break drain
					}
				default:
					break drain
				}
			}
		}

		// Decide the next packet payload.
		var payload []byte
		isMusic := false
		finishing := false

		switch {
		case pending != -1:
			payload = m.silence
			silenceRemaining--
			finishing = silenceRemaining <= 0
		case paused:
			payload = m.silence
		case buffered() > 0 && (started || buffered() >= startup):
			payload = pop()
			isMusic = true
			if !started {
				m.logger.Info("playback started (first music frame)", "chat_id", p.ref.ID, "title", prepared.Title)
			}
			started = true
			playedFrames++
			if durationFrames > 0 && offsetFrames+playedFrames >= durationFrames {
				// Natural end by the clock (producer EOF normally wins).
				pending = outcomeEnded
				silenceRemaining = defaultSilenceLen
			}
		case sourceEOF && buffered() == 0:
			if !started && offsetFrames == 0 && playedFrames == 0 {
				return outcomeError, fmt.Errorf("no audio frames produced for %q", prepared.Title)
			}
			pending = outcomeEnded
			silenceRemaining = defaultSilenceLen
			payload = m.silence
			silenceRemaining--
			finishing = silenceRemaining <= 0
		default:
			// Buffering/underrun: keep the RTP clock alive with silence.
			payload = m.silence
		}

		marker := isMusic && p.prevSil
		pkt := &rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				Marker:         marker,
				PayloadType:    111,
				SequenceNumber: p.seq,
				Timestamp:      p.ts,
			},
			Payload: payload,
		}
		p.seq++
		p.ts += samplesPerFrame
		p.prevSil = !isMusic

		if err := m.voice.WriteAudio(pkt); err != nil {
			return outcomeError, fmt.Errorf("%w: %v", errVoiceWrite, err)
		}

		p.mu.Lock()
		p.position = time.Duration(offsetFrames+playedFrames) * m.frameDur
		p.mu.Unlock()

		if finishing && pending != -1 {
			return pending, nil
		}
		if pending == outcomeEnded && silenceRemaining <= 0 && isMusic {
			// Ended by duration clock on a music frame; the following
			// silence frames above will finish it. (pending handled there.)
		}
		_ = entry
	}
}
