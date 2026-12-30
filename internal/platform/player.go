package platform

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/sound"
	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

// Players includes registrations without a player. The panel and autonomous
// receivers must never guess the user’s speaker in a multi-device deployment.
type Players struct {
	mu      sync.Mutex
	devices map[*device]*Player
}

func (r *Players) Single() *Player {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.devices) == 1 {
		for _, p := range r.devices {
			return p
		}
	}
	return nil
}

type Player struct {
	ctx       context.Context
	cancel    context.CancelFunc
	output    sound.Output
	commands  chan<- *playerCommand
	deviceID  string
	state     atomic.Pointer[sound.PlaybackState]
	callbacks chan feedback
	// Owned by the session loop.
	current, pending *playerCommand
	started          bool
}

type feedback struct {
	track *sound.Track
	state sound.PlaybackState
	event string
}

type Event struct {
	Event      string `json:"event"`
	PositionMS int64  `json:"position_ms"`
}

type playerCommand struct {
	player   *Player
	mode, id string
	media    *v1.Media
	track    *sound.Track
	events   chan<- Event
	reply    chan error
}

var errPlayer = errors.New("platform player unavailable or command rejected")

func (s *session) addPlayer(d *device) {
	if d.has("player") {
		ctx, cancel := context.WithCancel(s.ctx)
		p := &Player{ctx: ctx, cancel: cancel, deviceID: d.id, commands: s.commands, callbacks: make(chan feedback, 16)}
		p.output.Done = ctx.Done()
		p.output.CanResume = true
		d.player = p
		if h, ok := s.Engine.Extensions.(interface {
			PlaybackEvent(context.Context, *sound.Track, string)
		}); ok {
			go func() {
				for {
					select {
					case <-ctx.Done():
						return
					case cb := <-p.callbacks:
						if cb.track != p.output.Current.Load() {
							continue
						}
						call, stop := context.WithTimeout(p.WithContext(ctx), 45*time.Second)
						h.PlaybackEvent(sound.WithPlaybackState(call, cb.state), cb.track, cb.event)
						stop()
					}
				}
			}()
		}
	}
	if r := s.Players; r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.devices == nil {
			r.devices = map[*device]*Player{}
		}
		r.devices[d] = d.player
	}
}

func (s *session) removePlayer(d *device) {
	if r := s.Players; r != nil {
		r.mu.Lock()
		delete(r.devices, d)
		r.mu.Unlock()
	}
	if d.player != nil {
		d.player.cancel()
	}
}

func (p *Player) Done() <-chan struct{} { return p.ctx.Done() }
func (p *Player) WithContext(ctx context.Context) context.Context {
	if state := p.state.Load(); state != nil {
		ctx = sound.WithPlaybackState(ctx, *state)
	}
	return sound.WithPlayer(sound.WithOutput(ctx, &p.output), p.play)
}
func (p *Player) play(ctx context.Context, r sound.Request) error {
	cmd := &playerCommand{track: r.Track, mode: r.Command, id: r.StreamID}
	if r.Command == "" {
		if r.AfterSpeech || !sound.ValidURL(r.URL) {
			return errPlayer
		}
		if cmd.id == "" {
			cmd.id = sound.NewStreamID()
		}
		cmd.mode = "play"
		cmd.media = &v1.Media{URL: r.URL, Title: r.Title, Subtitle: r.Subtitle, Provider: r.Provider, ArtworkURL: r.ArtworkURL, Live: r.Live, DurationMS: r.DurationMS, OffsetMS: r.OffsetMS}
	} else {
		if r.Track == nil {
			return errPlayer
		}
		cmd.id = r.Track.ID
	}
	return p.submit(ctx, cmd)
}

// Command is used by service-owned players with their own queue and controls.
// The host generates an ID per connection, never taken from service input.
func (p *Player) Command(ctx context.Context, id, mode string, media *v1.Media, events chan<- Event) error {
	return p.submit(ctx, &playerCommand{mode: mode, id: id, media: media, events: events})
}

func (p *Player) submit(ctx context.Context, c *playerCommand) error {
	c.player = p
	c.reply = make(chan error, 1)
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.ctx.Done():
		return errPlayer
	case p.commands <- c:
	}
	// Once sent, the adapter may have taken ownership. Wait for its bounded
	// acknowledgement even if the originating voice turn is already over.
	select {
	case err := <-c.reply:
		return err
	case <-p.ctx.Done():
		return errPlayer
	}
}

func (s *session) startCommand(c *playerCommand) {
	p := c.player
	d := s.devices[p.deviceID]
	if d == nil || d.player != p || p.pending != nil || c.id == "" || c.track != nil && p.output.Current.Load() != c.track {
		c.reply <- errPlayer
		return
	}
	switch c.mode {
	case "play":
		if c.media == nil || !sound.ValidURL(c.media.URL) {
			c.reply <- errPlayer
			return
		}
	case "pause", "resume", "stop", "seek":
		if p.current == nil || c.id != p.current.id || c.mode == "seek" && (c.media == nil || c.media.OffsetMS < 0) {
			c.reply <- errPlayer
			return
		}
	default:
		c.reply <- errPlayer
		return
	}
	p.pending = c
	s.sendRPC(nil, "player.command", v1.Params{DeviceID: p.deviceID, Mode: c.mode, OutputID: c.id, Media: c.media}, c)
}

func (s *session) completeCommand(c *playerCommand, ok bool) {
	p := c.player
	p.pending = nil
	if !ok || p.ctx.Err() != nil {
		c.reply <- errPlayer
		return
	}
	if c.mode == "play" {
		if old := p.current; old != nil {
			p.notify(Event{Event: "stopped"})
			if old.track != nil {
				p.output.Current.CompareAndSwap(old.track, nil)
			}
		}
		p.current = c
		p.started = false
		p.state.Store(&sound.PlaybackState{Present: true, StreamID: c.id, PlayerState: "Buffering", OffsetKnown: true, OffsetMS: c.media.OffsetMS})
	}
	c.reply <- nil
}

func (p *Player) notify(e Event) {
	ch := p.current.events
	if ch == nil {
		return
	}
	select {
	case ch <- e:
	default:
	}
}

func (s *session) playerEvent(d *device, m *v1.Params) {
	p := d.player
	if p == nil || p.current == nil || p.current.id != m.OutputID || m.TurnID != "" {
		return
	}
	c := p.current
	state := *p.state.Load()
	if m.Media != nil {
		if m.Media.OffsetMS < 0 || m.Media.OffsetMS > 86400000 {
			return
		}
		state.OffsetKnown = true
		state.OffsetMS = m.Media.OffsetMS
	}
	var terminal, callback bool
	switch m.Status {
	case "started":
		if p.started {
			return
		}
		p.started = true
		state.PlayerState = "Playing"
		callback = true
	case "paused":
		state.PlayerState = "Paused"
	case "resumed":
		state.PlayerState = "Playing"
	case "position":
		if !p.started || m.Media == nil {
			return
		}
	case "finished", "failed", "stopped":
		terminal = true
		callback = true
		state.PlayerState = "Stopped"
	default:
		return
	}
	p.state.Store(&state)
	p.notify(Event{Event: m.Status, PositionMS: state.OffsetMS})
	if terminal {
		p.current = nil
	}
	if callback && c.track != nil && c.track == p.output.Current.Load() {
		select {
		case p.callbacks <- feedback{c.track, state, m.Status}:
		default:
			s.cancel()
		}
	}
}
