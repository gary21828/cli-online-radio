package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxStderrBytes = 8 << 10
	defaultRetries = 2
	defaultBackoff = 1500 * time.Millisecond
)

type PlaybackKind int

const (
	PlaybackEnded PlaybackKind = iota
	PlaybackRetrying
	PlaybackFailed
)

// PlaybackEvent is emitted when a stream fails, ends, or enters a retry.
// Intentional stops are not reported.
type PlaybackEvent struct {
	Kind       PlaybackKind
	Station    Station
	Err        error
	Generation uint64
	Attempt    int
}

// MetadataEvent carries an ICY track title received over mpv's IPC socket.
type MetadataEvent struct {
	Station    Station
	Generation uint64
	Track      string
}

type playback struct {
	cmd         *exec.Cmd
	station     Station
	backend     string
	backendPath string
	generation  uint64

	stopped  atomic.Bool
	stopOnce sync.Once
	stopCh   chan struct{}

	retriesLeft int
	attempts    int

	ipc        *ipcClient
	socketPath string
}

func (pb *playback) stop() {
	pb.stopOnce.Do(func() {
		pb.stopped.Store(true)
		close(pb.stopCh)
	})
}

func (pb *playback) wait(d time.Duration) bool {
	if d <= 0 {
		return !pb.stopped.Load()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-pb.stopCh:
		return false
	case <-timer.C:
		return !pb.stopped.Load()
	}
}

type Player struct {
	mu         sync.Mutex
	active     *playback
	current    *Station
	generation uint64
	events     chan PlaybackEvent
	metadata   chan MetadataEvent

	// maxRetries is the number of automatic reconnects after the first
	// attempt. retryDelay is multiplied by the attempt number.
	maxRetries int
	retryDelay time.Duration
	volume     float64
	paused     bool
}

func NewPlayer() *Player {
	return &Player{
		events:     make(chan PlaybackEvent, 8),
		metadata:   make(chan MetadataEvent, 8),
		maxRetries: defaultRetries,
		retryDelay: defaultBackoff,
		volume:     1,
	}
}

// Events delivers playback-end notifications. The channel is never closed.
func (p *Player) Events() <-chan PlaybackEvent { return p.events }

// Metadata delivers ICY track titles from mpv. The channel is never closed.
func (p *Player) Metadata() <-chan MetadataEvent { return p.metadata }

func (p *Player) SetRetryPolicy(maxRetries int, delay time.Duration) {
	if maxRetries < 0 {
		maxRetries = 0
	}
	if delay < 0 {
		delay = 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.maxRetries = maxRetries
	p.retryDelay = delay
}

func (p *Player) Play(s Station) error {
	url := s.StreamURL()
	if url == "" {
		return fmt.Errorf("station has no stream URL")
	}

	var backend, backendPath string
	if path, err := exec.LookPath("mpv"); err == nil {
		backend, backendPath = "mpv", path
	} else if path, err := exec.LookPath("ffplay"); err == nil {
		backend, backendPath = "ffplay", path
	} else {
		return fmt.Errorf("neither mpv nor ffplay found in PATH")
	}

	// Only stop the existing stream once we know we can start the new one.
	p.Stop()

	pb := &playback{
		station:     s,
		backend:     backend,
		backendPath: backendPath,
		stopCh:      make(chan struct{}),
	}
	current := s

	p.mu.Lock()
	p.generation++
	pb.generation = p.generation
	pb.retriesLeft = p.maxRetries
	p.paused = false
	p.active = pb
	p.current = &current
	volume := p.volume
	p.mu.Unlock()

	stderr := &limitedBuffer{}
	if err := pb.start(p, stderr, volume); err != nil {
		p.mu.Lock()
		if p.active == pb {
			p.active = nil
			p.current = nil
		}
		p.mu.Unlock()
		return err
	}

	ClickStation(s.StationUUID)

	go p.reap(pb, stderr)
	return nil
}

// start launches one playback attempt. It is the only place that mutates
// pb.cmd, and it does so under the player lock so Stop cannot race with it.
func (pb *playback) start(p *Player, stderr *limitedBuffer, volume float64) error {
	pb.attempts++
	args := make([]string, 0, 8)
	if pb.backend == "mpv" {
		pb.socketPath = ipcSocketPath(int(pb.generation)*100 + pb.attempts)
		// A stale socket from a previous process with a reused PID would make
		// mpv fail to listen, so clear it first.
		_ = os.Remove(pb.socketPath)
		args = append(args,
			"--no-video",
			"--force-window=no",
			"--quiet",
			fmt.Sprintf("--volume=%.0f", volume*100),
			"--input-ipc-server="+pb.socketPath,
		)
	} else {
		args = append(args, "-nodisp", "-autoexit", "-loglevel", "error")
	}
	args = append(args, pb.station.StreamURL())

	cmd := exec.Command(pb.backendPath, args...)
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return err
	}

	p.mu.Lock()
	pb.cmd = cmd
	backend := pb.backend
	p.mu.Unlock()

	if backend == "mpv" {
		go p.watchIPC(pb, pb.socketPath)
	}
	return nil
}

// reap is the single owner of cmd.Wait. Stop deliberately does not wait, which
// avoids concurrent Wait calls and keeps the UI goroutine responsive.
func (p *Player) reap(pb *playback, stderr *limitedBuffer) {
	for {
		err := pb.cmd.Wait()
		p.closeIPC(pb)

		if pb.stopped.Load() || p.superseded(pb) {
			return
		}

		if pb.retriesLeft > 0 {
			pb.retriesLeft--
			p.emitPlayback(PlaybackEvent{
				Kind:       PlaybackRetrying,
				Station:    pb.station,
				Generation: pb.generation,
				Attempt:    pb.attempts,
				Err:        err,
			})

			delay := p.retryDelay * time.Duration(pb.attempts)
			if !pb.wait(delay) || pb.stopped.Load() || p.superseded(pb) {
				return
			}

			stderr.Reset()
			p.mu.Lock()
			volume := p.volume
			p.mu.Unlock()
			if startErr := pb.start(p, stderr, volume); startErr != nil {
				p.finish(pb, fmt.Errorf("reconnect failed: %w", startErr), stderr)
				return
			}
			continue
		}

		p.finish(pb, err, stderr)
		return
	}
}

func (p *Player) emitPlayback(event PlaybackEvent) {
	select {
	case p.events <- event:
	default: // nobody is listening; never block the reaper
	}
}

func (p *Player) emitMetadata(pb *playback, track string) {
	if track == "" || pb.stopped.Load() {
		return
	}
	select {
	case p.metadata <- MetadataEvent{Station: pb.station, Generation: pb.generation, Track: track}:
	default:
	}
}

func (p *Player) superseded(pb *playback) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active != pb
}

func (p *Player) finish(pb *playback, err error, stderr *limitedBuffer) {
	if err != nil {
		if detail := sanitizeText(stderr.String()); detail != "" {
			err = fmt.Errorf("%w: %s", err, shorten(detail, 300))
		}
	}

	kind := PlaybackEnded
	if err != nil {
		kind = PlaybackFailed
	}

	p.mu.Lock()
	if p.active == pb {
		p.active = nil
		p.current = nil
	}
	p.mu.Unlock()

	p.emitPlayback(PlaybackEvent{
		Kind:       kind,
		Station:    pb.station,
		Err:        err,
		Generation: pb.generation,
		Attempt:    pb.attempts,
	})
}

func (p *Player) Stop() {
	p.mu.Lock()
	pb := p.active
	p.active = nil
	p.current = nil
	p.mu.Unlock()

	if pb == nil {
		return
	}
	pb.stop()
	p.mu.Lock()
	cmd := pb.cmd
	p.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	p.closeIPC(pb)
}

func (p *Player) closeIPC(pb *playback) {
	p.mu.Lock()
	client := pb.ipc
	pb.ipc = nil
	p.mu.Unlock()
	client.close()
}

// SetVolume stores a 0..1 volume and applies it to the active mpv player.
// With the ffplay fallback it changes the value used for the next stream.
func (p *Player) SetVolume(v float64) error {
	if v < 0 {
		v = 0
	}
	if v > 1 {
		v = 1
	}

	p.mu.Lock()
	p.volume = v
	pb := p.active
	var client *ipcClient
	if pb != nil {
		client = pb.ipc
	}
	p.mu.Unlock()

	if pb != nil && pb.backend != "mpv" {
		return fmt.Errorf("volume control requires mpv")
	}
	if client == nil || pb == nil {
		return nil // applied when mpv connects, or on the next Play
	}
	return client.send([]interface{}{"set_property", "volume", v * 100})
}

func (p *Player) SetPaused(paused bool) error {
	p.mu.Lock()
	p.paused = paused
	pb := p.active
	client := (*ipcClient)(nil)
	if pb != nil {
		client = pb.ipc
	}
	p.mu.Unlock()

	if pb == nil {
		return nil
	}
	if pb.backend != "mpv" {
		return fmt.Errorf("pause requires mpv")
	}
	if client == nil {
		return nil // applied when mpv connects
	}
	return client.send([]interface{}{"set_property", "pause", paused})
}

func (p *Player) Volume() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.volume
}

func (p *Player) Paused() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.paused
}

func (p *Player) Backend() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active == nil {
		return ""
	}
	return p.active.backend
}

func (p *Player) Current() *Station {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == nil {
		return nil
	}
	s := *p.current
	return &s
}

func (p *Player) IsPlaying() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active != nil
}

func (p *Player) Generation() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.generation
}

// limitedBuffer keeps the first maxStderrBytes written to it. It is written
// from exec's output-copying goroutine and read after Wait returns.
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if remaining := maxStderrBytes - b.buf.Len(); remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		_, _ = b.buf.Write(p)
	}
	return n, nil
}

func (b *limitedBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}
