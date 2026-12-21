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
//   - Without a VoicePool only one chat plays at a time (one assistant
//     account, the MVP behavior). With Options.VoicePool each chat
//     acquires its own assistant account and chats play concurrently.
package player

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"sort"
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

// VoicePool hands out assistant-account voice sessions, one per chat,
// so several chats can play at the same time (multi-call). Acquire
// reserves a free account for ref and returns its session plus an
// idempotent release func; the player releases the account when the
// chat leaves the call, finishes, or fails to join. Acquire must not
// block indefinitely: when no account is free it returns an error
// promptly (that error is surfaced in the chat snapshot and the log),
// honoring ctx cancellation.
type VoicePool interface {
	Acquire(ctx context.Context, ref ChatRef) (VoiceSession, func(), error)
}

// QueueEntry is a resolved-but-not-yet-playing track.
type QueueEntry struct {
	// ID is a per-chat stable identifier assigned by Enqueue; queue
	// buttons (play now / remove) address entries by it.
	ID               int64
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
	// ReportPosition feeds the publisher's playback position back
	// into the player so Snapshot.Position (progress bar / elapsed
	// time in the panel and the rich player) advances on the
	// FilePublisher path too. Without it the position stayed 0 for
	// the whole track on NTgCalls/RTMP (only the RTP path updated
	// it). Publishers report a few times per second and
	// immediately on seek; while paused the position must freeze.
	ReportPosition(pos time.Duration)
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

// ErrVoiceBusy is returned by a VoiceSession Join when the assistant
// account is already in another chat's voice chat. A speculative
// pre-join (started during Resolve) that fails with it is retried once
// the worker actually owns the single-call slot.
var ErrVoiceBusy = errors.New("assistant is already in another voice chat")

const (
	frameDuration     = 20 * time.Millisecond
	samplesPerFrame   = 960 // 48000 * 0.020
	defaultSilenceLen = 5   // frames of silence at track boundaries
)

var fallbackSilence = []byte{0xF8, 0xFF, 0xFE}

// Options configures a Manager.
type Options struct {
	Preparer Preparer
	// Voice is the single assistant session used when VoicePool is
	// nil (one active call at a time, original MVP behavior).
	Voice VoiceSession
	// VoicePool, when set, replaces Voice: each chat acquires its
	// own assistant account (speculative pre-join included) and
	// chats play concurrently, bounded by the number of accounts.
	VoicePool VoicePool
	Producer  ProducerFactory
	Logger    *slog.Logger
	OnUpdate  func(Snapshot)
	Silence   []byte
	FrameDur  time.Duration // override for tests; default 20ms
	Startup   int           // frames to buffer before first music frame
	SeekStart int           // frames to buffer after a seek
	// IdleTimeout is how long the worker stays joined to the voice
	// chat after the queue empties before leaving and freeing the
	// assistant account. Zero leaves immediately; negative means
	// the default (60s). A paused track is not idle: it stays.
	IdleTimeout time.Duration
}

// Manager owns all per-chat players. Without a VoicePool it enforces
// one active call; with one, concurrency is bounded by the pool.
type Manager struct {
	preparer    Preparer
	voice       VoiceSession
	pool        VoicePool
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
	if idleTimeout < 0 {
		idleTimeout = 60 * time.Second
	}
	return &Manager{
		preparer:    opts.Preparer,
		voice:       opts.Voice,
		pool:        opts.VoicePool,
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

// ProtectedCachePaths lists cache files/keys that must never be
// evicted by the music cache cleanup: each chat's playing track, the
// track being prepared, the next queued track and the prefetching
// one. Bare cache keys protect every provider variant of the track.
func (m *Manager) ProtectedCachePaths() []string {
	m.mu.Lock()
	chats := make([]*ChatPlayer, 0, len(m.chats))
	for _, p := range m.chats {
		chats = append(chats, p)
	}
	m.mu.Unlock()
	var out []string
	for _, p := range chats {
		p.mu.Lock()
		if p.current != nil {
			if p.current.FilePath != "" {
				out = append(out, p.current.FilePath)
			}
			if p.current.CacheKey != "" {
				out = append(out, p.current.CacheKey)
			}
		}
		if p.currentEntry != nil && p.currentEntry.CacheKey != "" {
			out = append(out, p.currentEntry.CacheKey)
		}
		if len(p.queue) > 0 && p.queue[0].CacheKey != "" {
			out = append(out, p.queue[0].CacheKey)
		}
		if p.pfEntry != nil && p.pfEntry.CacheKey != "" {
			out = append(out, p.pfEntry.CacheKey)
		}
		p.mu.Unlock()
	}
	return out
}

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

type prefetchResult struct {
	prepared *PreparedTrack
	err      error
}

// maybePrefetch starts preparing (downloading/caching) the queue-front
// track in the background while another track plays. Only the next
// track is ever prefetched — never the whole queue — so quota spend is
// at most one track ahead. A prefetch error only logs; the track is
// prepared again for real when its turn comes.
func (p *ChatPlayer) maybePrefetch() {
	m := p.manager
	p.mu.Lock()
	if p.current == nil || len(p.queue) == 0 || p.stopReq {
		p.mu.Unlock()
		return
	}
	next := p.queue[0]
	if p.pfEntry != nil {
		// A prefetch is already running. Keep it if its entry is still
		// queued (it may no longer be the front after a loop repeat —
		// the file lands in cache either way); drop it if the entry
		// left the queue (stop/skip-while-idle).
		stillQueued := p.pfEntry == p.currentEntry
		for _, e := range p.queue {
			if e == p.pfEntry {
				stillQueued = true
				break
			}
		}
		if stillQueued {
			p.mu.Unlock()
			return
		}
		p.pfCancel()
		p.pfEntry, p.pfCancel, p.pfDone = nil, nil, nil
	}
	ctx, cancel := context.WithCancel(m.ctx)
	done := make(chan prefetchResult, 1)
	p.pfEntry, p.pfCancel, p.pfDone = next, cancel, done
	p.mu.Unlock()

	m.logger.Info("prefetching next track", "chat_id", p.ref.ID, "title", next.Title)
	go func() {
		prepared, err := m.preparer.Prepare(ctx, next)
		if err != nil && ctx.Err() != nil {
			// Cancelled by stop/shutdown: expected, not an error.
			m.logger.Info("prefetch cancelled", "chat_id", p.ref.ID, "title", next.Title)
		} else if err != nil {
			// Not fatal: playback of the current track is unaffected
			// and the track retries when its turn comes. Still WARN —
			// a download failure is worth seeing, not hiding.
			m.logger.Warn("prefetch failed; will retry when track plays", "chat_id", p.ref.ID, "title", next.Title, "error", err)
		} else {
			m.logger.Info("prefetch ready", "chat_id", p.ref.ID, "title", prepared.Title)
		}
		done <- prefetchResult{prepared: prepared, err: err}
	}()
}

// cancelPrefetch aborts any in-flight prefetch (stop/shutdown).
func (p *ChatPlayer) cancelPrefetch() {
	p.mu.Lock()
	cancel := p.pfCancel
	p.pfEntry, p.pfCancel, p.pfDone = nil, nil, nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// takePrefetch returns the in-flight prefetch result channel when it
// matches entry (same pointer, or same cache key for a duplicate
// request of the same song), so the track is never prepared twice.
func (p *ChatPlayer) takePrefetch(entry *QueueEntry) chan prefetchResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pfEntry == nil {
		return nil
	}
	if p.pfEntry == entry || (entry.CacheKey != "" && p.pfEntry.CacheKey == entry.CacheKey) {
		done := p.pfDone
		p.pfEntry, p.pfCancel, p.pfDone = nil, nil, nil
		return done
	}
	return nil
}

// Enqueue resolves input, appends it to the chat queue and returns the
// 1-based position (1 = playing/next-up front semantics: position counts
// queued entries after the currently-playing one).
// Enqueue resolves input (one track, or many for a playlist) and appends
// it to the chat queue. It returns a snapshot, the 1-based queue position
// of the first added entry, and how many entries were added.
func (m *Manager) Enqueue(ctx context.Context, ref ChatRef, input, requestedByName string, requestedByID int64) (Snapshot, int, int, error) {
	p := m.getOrCreate(ref)

	// Speculative pre-join: when nothing is playing or queued, start
	// entering the voice chat NOW, concurrently with Resolve+Prepare.
	// The ICE negotiation (which can burn a full first attempt on
	// NAT/STUN warm-up) then hides behind the search/download instead
	// of adding to the wait after the track is ready. The claim is
	// released if Resolve fails, leaving the call again when nobody
	// else claimed the join.
	prejoin := p.claimPrejoin()

	entries, err := m.preparer.Resolve(ctx, input, requestedByName, requestedByID)
	if err != nil {
		p.releasePrejoin(prejoin)
		return Snapshot{}, 0, 0, err
	}
	if len(entries) == 0 {
		p.releasePrejoin(prejoin)
		return Snapshot{}, 0, 0, fmt.Errorf("nenhuma música encontrada para %q", input)
	}
	p.mu.Lock()
	pos := len(p.queue) + 1
	for _, e := range entries {
		p.nextID++
		e.ID = p.nextID
	}
	p.queue = append(p.queue, entries...)
	p.lastErr = ""
	start := !p.running
	if start {
		p.running = true
		p.generation++
	}
	p.mu.Unlock()
	// The worker (new or already running) owns the join from here.
	p.releasePrejoin(prejoin)

	if start {
		go p.run()
	} else {
		p.signalWake()
		// Something is already playing: prefetch the queue front (the
		// next track) right away if it is not prepared yet.
		p.maybePrefetch()
	}
	snap := p.Snapshot()
	p.notify(snap)
	return snap, pos, len(entries), nil
}

// joinFuture is an in-flight speculative Join started by Enqueue. With
// a VoicePool it also owns the acquired account (voice+release) until
// the worker takes it over or the claim is orphaned; voice is nil when
// the pool had no free account (done then already carries that error
// and no join was attempted — the worker retries the acquire itself).
type joinFuture struct {
	done    chan error
	cancel  context.CancelFunc
	refs    int  // Enqueue claims not yet released (guarded by ChatPlayer.mu)
	taken   bool // consumed by the worker (guarded by ChatPlayer.mu)
	voice   VoiceSession
	release func()
}

// claimPrejoin starts (or claims) a speculative join when the player is
// idle with an empty queue. Returns nil when a worker is already
// running (it either is joined already or will join itself).
func (p *ChatPlayer) claimPrejoin() *joinFuture {
	m := p.manager
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running || len(p.queue) > 0 || p.currentEntry != nil {
		return nil
	}
	if p.prejoin != nil {
		p.prejoin.refs++
		return p.prejoin
	}
	ref := p.ref // capture under lock: ref.Username may be updated later
	voice := m.voice
	var release func()
	if m.pool != nil {
		v, rel, err := m.pool.Acquire(m.ctx, ref)
		if err != nil {
			// No free account right now: remember the failure so
			// the worker can retry the acquire (an account may
			// free up during Resolve) and, failing that, surface
			// it in the snapshot instead of joining silently.
			m.logger.Warn("no assistant account free for pre-join; worker will retry", "chat_id", ref.ID, "error", err)
			_, cancel := context.WithCancel(m.ctx)
			f := &joinFuture{done: make(chan error, 1), cancel: cancel, refs: 1}
			f.done <- err
			p.prejoin = f
			return f
		}
		voice, release = v, rel
	}
	joinCtx, cancel := context.WithTimeout(m.ctx, 150*time.Second)
	f := &joinFuture{done: make(chan error, 1), cancel: cancel, refs: 1, voice: voice, release: release}
	p.prejoin = f
	m.logger.Info("joining voice chat (parallel with search/download)", "chat_id", ref.ID)
	go func() {
		err := voice.Join(joinCtx, ref)
		cancel()
		f.done <- err
	}()
	return f
}

// releasePrejoin drops one Enqueue claim. When the last claim goes away
// and the worker never consumed the join (Resolve failed, nothing will
// play), the join is cancelled and, if it had already connected, the
// assistant leaves again instead of sitting in a silent call.
func (p *ChatPlayer) releasePrejoin(f *joinFuture) {
	if f == nil {
		return
	}
	p.mu.Lock()
	f.refs--
	orphan := f.refs <= 0 && !f.taken && p.prejoin == f && !p.running && len(p.queue) == 0
	if orphan {
		p.prejoin = nil
	}
	p.mu.Unlock()
	if !orphan {
		return
	}
	f.cancel()
	if err := <-f.done; err == nil && f.voice != nil {
		leaveCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = f.voice.Leave(leaveCtx, p.ref)
		cancel()
		p.manager.logger.Info("left voice chat (nothing to play)", "chat_id", p.ref.ID)
	}
	if f.release != nil {
		f.release()
	}
}

// takePrejoin hands the speculative join to the worker, if any.
func (p *ChatPlayer) takePrejoin() *joinFuture {
	p.mu.Lock()
	defer p.mu.Unlock()
	f := p.prejoin
	if f != nil {
		f.taken = true
		p.prejoin = nil
	}
	return f
}

// discardPrejoin cancels a speculative join nobody consumed, leaves
// the call if it had already connected and releases the pooled
// account, if any. fallback is the worker's voice when ownership of
// the future's voice was already transferred to the worker.
func (p *ChatPlayer) discardPrejoin(f *joinFuture, fallback VoiceSession) {
	if f == nil {
		return
	}
	voice := f.voice
	if voice == nil {
		voice = fallback
	}
	f.cancel()
	if err := <-f.done; err == nil && voice != nil {
		leaveCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = voice.Leave(leaveCtx, p.ref)
		cancel()
	}
	if f.release != nil {
		f.release()
	}
}

// startJoin launches a voice-chat join in the background and returns
// its result channel, so it overlaps the track download.
func (p *ChatPlayer) startJoin(ctx context.Context, voice VoiceSession) chan error {
	m := p.manager
	done := make(chan error, 1)
	p.mu.Lock()
	ref := p.ref
	p.mu.Unlock()
	m.logger.Info("joining voice chat (parallel with download)", "chat_id", ref.ID)
	go func() {
		joinCtx, cancel := context.WithTimeout(ctx, 150*time.Second)
		err := voice.Join(joinCtx, ref)
		cancel()
		done <- err
	}()
	return done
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

// ActiveCalls returns snapshots of the chats with a call in progress:
// worker running and preparing, playing or paused. Keep-alive chats
// sitting idle in a voice chat are not included. Sorted by chat id so
// admin listings are stable.
func (m *Manager) ActiveCalls() []Snapshot {
	m.mu.Lock()
	chats := make([]*ChatPlayer, 0, len(m.chats))
	for _, p := range m.chats {
		chats = append(chats, p)
	}
	m.mu.Unlock()
	var out []Snapshot
	for _, p := range chats {
		snap := p.Snapshot()
		if !snap.Running {
			continue
		}
		switch snap.State {
		case StatePreparing, StatePlaying, StatePaused:
			out = append(out, snap)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ChatID < out[j].ChatID })
	return out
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
	if p.currentEntry != nil && len(p.queue) == 0 && !p.loop {
		// Nothing queued behind the current track: skipping would
		// end playback and leave an empty player. Keep the current
		// track (and its paused state) untouched and report
		// ok=false; the snapshot still carries the current track
		// so the caller can say the queue is empty. With loop on,
		// skip falls through and restarts the current track.
		p.mu.Unlock()
		m.logger.Info("skip ignored, queue empty", "chat_id", ref.ID)
		return p.Snapshot(), false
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
	p.cancelPrefetch()
	p.signalWake()
	snap := p.Snapshot()
	p.notify(snap)
	return snap, had
}

// RemoveQueued deletes the queued entry with the given ID (the currently
// playing track is not in the queue). Reports whether it was found.
func (m *Manager) RemoveQueued(ref ChatRef, id int64) (Snapshot, bool) {
	p := m.getOrCreate(ref)
	p.mu.Lock()
	idx := -1
	for i, e := range p.queue {
		if e.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		p.mu.Unlock()
		return p.Snapshot(), false
	}
	removed := p.queue[idx]
	p.queue = append(p.queue[:idx], p.queue[idx+1:]...)
	wasPrefetch := p.pfEntry == removed
	p.mu.Unlock()
	if wasPrefetch {
		p.cancelPrefetch()
	} else {
		p.maybePrefetch()
	}
	snap := p.Snapshot()
	p.notify(snap)
	return snap, true
}

// PlayNowQueued moves the queued entry with the given ID to the front of
// the queue and, when a worker is running, skips the current track so it
// starts playing right away (unpausing, like Skip).
func (m *Manager) PlayNowQueued(ref ChatRef, id int64) (Snapshot, bool) {
	p := m.getOrCreate(ref)
	p.mu.Lock()
	idx := -1
	for i, e := range p.queue {
		if e.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		p.mu.Unlock()
		return p.Snapshot(), false
	}
	entry := p.queue[idx]
	p.queue = append(p.queue[:idx], p.queue[idx+1:]...)
	p.queue = append([]*QueueEntry{entry}, p.queue...)
	if p.running {
		p.skipReq = true
		p.paused = false
	}
	p.mu.Unlock()
	p.signalWake()
	p.maybePrefetch()
	snap := p.Snapshot()
	p.notify(snap)
	return snap, true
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
	nextID       int64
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

	// prejoin is a speculative voice-chat join started by Enqueue,
	// concurrent with Resolve+Prepare; consumed by the worker.
	prejoin *joinFuture

	// Prefetch of the next queued track (download/cache only), started
	// while the current track plays so skip/track-end never waits on a
	// download. Guarded by mu; the result arrives on pfDone.
	pfEntry  *QueueEntry
	pfCancel context.CancelFunc
	pfDone   chan prefetchResult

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
		// Nothing popped yet (just enqueued, or put back at the front
		// after a join failure): surface the queue-front track's
		// metadata so the first panel already has thumb/link.
		e := p.queue[0]
		snap.CurrentTitle = e.Title
		snap.CurrentThumbURL = e.ThumbnailURL
		snap.CurrentArtist = e.Artist
		snap.CurrentWebpageURL = e.WebpageURL
		// The surfaced front track is the now-current surface, so
		// snap.Queue excludes it below: it used to appear in the
		// queue list and then vanish at pop time.
		snap.Queue = append([]*QueueEntry(nil), p.queue[1:]...)
	}
	if snap.Queue == nil && p.currentEntry != nil && len(p.queue) > 0 {
		snap.Queue = append([]*QueueEntry(nil), p.queue...)
	}
	if snap.Current != nil && len(p.queue) > 0 {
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

func (p *ChatPlayer) ReportPosition(pos time.Duration) {
	if pos < 0 {
		pos = 0
	}
	p.mu.Lock()
	p.position = pos
	p.mu.Unlock()
}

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

	// Speculative join started by Enqueue, concurrent with
	// Resolve+Prepare. Consumed on the first track that needs it.
	prejoin := p.takePrejoin()
	joined := false

	// Voice ownership for this worker run. Without a pool it is the
	// single shared session and the slot below enforces one active
	// call (original behavior). With a pool the worker owns one
	// acquired account — inherited from the pre-join when Enqueue
	// already reserved it — and releases it on every exit path
	// (leave, finish, join failure, stop, shutdown).
	voice := m.voice
	var releaseVoice func()
	if m.pool != nil {
		voice = nil
		if prejoin != nil && prejoin.voice != nil {
			voice, releaseVoice = prejoin.voice, prejoin.release
			prejoin.voice, prejoin.release = nil, nil
		} else {
			// No pre-join (Resume, queue retained after a failure)
			// or the pre-join found no free account: acquire now.
			// The track stays queued on failure so /resume can
			// retry once an account frees up; the error is visible
			// in the snapshot (LastError) and the log.
			v, rel, err := m.pool.Acquire(ctx, p.ref)
			if err != nil {
				if prejoin != nil {
					// Acquire-failed future: no join was attempted,
					// done already carries the pre-join error.
					<-prejoin.done
					prejoin = nil
				}
				p.mu.Lock()
				p.state = StateIdle
				p.running = false
				p.paused = false
				p.lastErr = err.Error()
				p.mu.Unlock()
				m.logger.Warn("no assistant account available", "chat_id", p.ref.ID, "error", err)
				p.notify(p.Snapshot())
				return
			}
			voice, releaseVoice = v, rel
			if prejoin != nil {
				// Drop the acquire-failed pre-join future; the
				// first track joins fresh with the account above.
				<-prejoin.done
				prejoin = nil
			}
		}
	} else {
		// One active call at a time (single assistant account).
		select {
		case m.slots <- struct{}{}:
		case <-ctx.Done():
			p.discardPrejoin(prejoin, voice)
			p.mu.Lock()
			p.running = false
			p.mu.Unlock()
			return
		}
		defer func() { <-m.slots }()
	}

	defer func() {
		p.cancelPrefetch()
		if prejoin != nil {
			// Never consumed (stop/shutdown before the first track):
			// do not leave the assistant sitting in a silent call.
			p.discardPrejoin(prejoin, voice)
			prejoin = nil
		}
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
		if joined && voice != nil {
			leaveCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = voice.Leave(leaveCtx, p.ref)
			cancel()
		}
		if releaseVoice != nil {
			releaseVoice()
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
			if !joined {
				p.state = StateIdle
				p.mu.Unlock()
				p.notify(p.Snapshot())
				return
			}
			// Idle leave: stay joined only briefly waiting for the
			// next /play (avoids paying the join cost again on a
			// quick follow-up), then leave and free the account.
			// The deadline is fixed when the queue empties: stray
			// wakes (Resume/PlayNow/stale buffered signals) must
			// NOT restart it, or the assistant sits in a silent
			// call forever. Only real work (queued track or stop)
			// breaks the wait.
			p.state = StateIdle
			p.mu.Unlock()
			p.notify(p.Snapshot())
			idleStart := time.Now()
			deadline := idleStart.Add(m.idleTimeout)
		idleWait:
			for {
				remaining := time.Until(deadline)
				if remaining <= 0 {
					m.logger.Info("leaving voice chat (idle)", "chat_id", p.ref.ID, "idle_for", time.Since(idleStart).Round(time.Millisecond).String())
					return
				}
				timer := time.NewTimer(remaining)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-p.wake:
					timer.Stop()
					p.mu.Lock()
					work := len(p.queue) > 0 || p.stopReq
					p.mu.Unlock()
					if work {
						break idleWait
					}
					// Spurious wake: keep waiting on the same deadline.
				case <-timer.C:
					m.logger.Info("leaving voice chat (idle)", "chat_id", p.ref.ID, "idle_for", time.Since(idleStart).Round(time.Millisecond).String())
					return
				}
			}
			continue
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

		// Join and download CONCURRENTLY: the ICE negotiation (first
		// attempt often burns its whole timeout on NAT/STUN warm-up)
		// hides behind the search/download instead of adding to the
		// wait after the track is ready. The join may already be in
		// flight from Enqueue (prejoin, started during Resolve).
		var joinDone chan error
		joinWasPrejoin := false
		if !joined {
			if prejoin != nil {
				joinDone = prejoin.done
				joinWasPrejoin = true
				prejoin = nil
			} else {
				joinDone = p.startJoin(ctx, voice)
			}
		}

		// A prefetched next track is already downloaded (or in
		// flight): consume that instead of preparing twice. A failed
		// prefetch retries here, on the track's actual turn.
		var prepared *PreparedTrack
		var err error
		if pfDone := p.takePrefetch(entry); pfDone != nil {
			res := <-pfDone
			prepared, err = res.prepared, res.err
			if err != nil {
				p.mu.Lock()
				abandon := p.stopReq || p.skipReq
				p.mu.Unlock()
				if !abandon && ctx.Err() == nil {
					prepared, err = m.preparer.Prepare(ctx, entry)
				}
			}
		} else {
			prepared, err = m.preparer.Prepare(ctx, entry)
		}
		if err != nil {
			// Track failed: still collect the join result. Keep the
			// call only if more tracks are queued; otherwise leave
			// instead of sitting in a silent call.
			if joinDone != nil {
				if jerr := <-joinDone; jerr == nil {
					joined = true
					p.resetRTPCounters()
					p.mu.Lock()
					more := len(p.queue) > 0 && !p.stopReq
					p.mu.Unlock()
					if !more {
						leaveCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
						_ = voice.Leave(leaveCtx, p.ref)
						cancel()
						joined = false
						m.logger.Info("left voice chat (track failed, queue empty)", "chat_id", p.ref.ID)
					}
				} else {
					// Final join failure stays visible even though the
					// track failed first.
					m.logger.Warn("voice join failed", "chat_id", p.ref.ID, "error", jerr)
				}
			}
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
		if _, isFP := filePublisherOf(voice); !isFP {
			pctx, pcancel := context.WithCancel(ctx)
			if prod, perr := m.producer.Start(pctx, prepared.FilePath, 0); perr == nil {
				preProducer = prod
				preCancel = pcancel
			} else {
				pcancel()
				m.logger.Warn("producer prestart failed; will retry at playback", "chat_id", p.ref.ID, "error", perr)
			}
		}

		if joinDone != nil {
			err := <-joinDone
			if err != nil && joinWasPrejoin && errors.Is(err, ErrVoiceBusy) {
				// The speculative join raced another chat's call and
				// lost; this worker now owns the single-call slot, so
				// retry the join for real.
				m.logger.Info("prejoin lost to another call; joining now", "chat_id", p.ref.ID)
				err = <-p.startJoin(ctx, voice)
			}
			if err != nil {
				// Final join failure: WARN in the log and lastErr in
				// the panel — never masked. Put the track back at the
				// front and stop the worker; a human can start the
				// voice chat and use /resume.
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
			p.resetRTPCounters()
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

		// Download the next track while this one plays, so the
		// transition (natural end or skip) never waits on a download.
		p.maybePrefetch()

		oc, playErr := p.playTrack(ctx, voice, entry, prepared, preProducer)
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
			// Loop repeats on natural end, and on skip when the
			// queue behind is empty (skip = restart current).
			repeat := p.loop && (oc == outcomeEnded || (oc == outcomeSkipped && len(p.queue) == 0))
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

// resetRTPCounters starts fresh RTP sequence/timestamp for a new call
// session. Worker goroutine only.
func (p *ChatPlayer) resetRTPCounters() {
	var b [6]byte
	_, _ = rand.Read(b[:])
	p.seq = binary.BigEndian.Uint16(b[0:2])
	p.ts = binary.BigEndian.Uint32(b[2:6])
	p.prevSil = true
}

var errVoiceWrite = errors.New("voice write failed")

// filePublisherOf reports whether this chat's voice session publishes
// whole files (RTMP/NTgCalls) instead of taking RTP packets. Checked
// per session: pooled accounts each carry their own backend.
func filePublisherOf(voice VoiceSession) (FilePublisher, bool) {
	fp, ok := voice.(FilePublisher)
	return fp, ok && fp.PublishEnabled()
}

func (p *ChatPlayer) playTrack(ctx context.Context, voice VoiceSession, entry *QueueEntry, prepared *PreparedTrack, pre FrameStream) (outcome, error) {
	m := p.manager

	// RTMP/file backend: delegate the whole track to the publisher.
	if fp, ok := filePublisherOf(voice); ok {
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

		if err := voice.WriteAudio(pkt); err != nil {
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
