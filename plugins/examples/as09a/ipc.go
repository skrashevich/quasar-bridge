package main

import (
	"net"
	"strconv"

	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

// One writer owns the descriptor and one utterance. HTTP retries share the
// same job and the exact same audio, even when several clients poll result.
func (b *backend) run(conn net.Conn, registered func()) {
	defer conn.Close()
	frames := make(chan v1.Frame)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(frames)
		for {
			f, err := v1.Read(conn)
			if err != nil {
				return
			}
			select {
			case frames <- f:
			case <-done:
				return
			}
		}
	}()
	var request uint64
	send := func(method string, p v1.Params) bool {
		request++
		return v1.Request("a:"+strconv.FormatUint(request, 10), method, p).Write(conn) == nil
	}
	if !send("hello", v1.Params{Adapter: "as09a", Versions: []int{1}, Capabilities: []string{"input.pcm", "output.pcm", "output.pull", "output.stop"}}) {
		return
	}
	hello := <-frames
	if hello.Result == nil || hello.Result.Version != 1 {
		return
	}
	if !send("device.register", v1.Params{Model: "as09a", Endpoint: "speaker", Language: "ru", MuteUnknown: true}) {
		return
	}
	reg := <-frames
	if reg.Result == nil || reg.Result.DeviceID == "" {
		return
	}
	registered()
	device := reg.Result.DeviceID
	var active *phrase
	var fetched <-chan struct{}
	var turn, output v1.Params
	var in, out []byte
	var seq, received uint32
	var credits int
	var inputID uint64 = v1.AdapterStream
	var published bool
	reset := func() {
		if active != nil && !published {
			active.stopped.Store(true)
			close(active.ready)
		}
		active = nil
		fetched = nil
		in, out = nil, nil
		turn, output = v1.Params{}, v1.Params{}
		published = false
		seq, received, credits = 0, 0, 0
	}
	defer reset()
	for {
		// Allow a second phrase to queue while the previous delivery ACK is in
		// flight. Only the host's turn.finished releases the input channel.
		var jobs <-chan *phrase
		if active == nil {
			jobs = b.jobs
		}
		select {
		case p := <-jobs:
			active = p
			pcm, err := decode(p.raw)
			p.raw = nil
			if err != nil || len(pcm) == 0 || len(pcm) > maxInput {
				reset()
				continue
			}
			in = pcm
			inputID++
			if !send("input.begin", v1.Params{DeviceID: device, Source: "pcm", Format: v1.Mono16K(), StreamID: inputID}) {
				return
			}
		case <-fetched:
			fetched = nil
			output.Stage = "audio_served"
			if v1.Event("output.delivery", output).Write(conn) != nil {
				return
			}
			output.Status = "unconfirmed"
			if v1.Event("output.finished", output).Write(conn) != nil {
				return
			}
		case f, ok := <-frames:
			if !ok {
				return
			}
			p := f.Params
			switch {
			case f.Method == "ping":
				if v1.Response(f.ID, v1.Result{Accepted: true}).Write(conn) != nil {
					return
				}
			case f.Method == "output.stop":
				if active != nil && p.TurnID == turn.TurnID {
					active.stopped.Store(true)
				}
				if v1.Response(f.ID, v1.Result{Accepted: true}).Write(conn) != nil {
					return
				}
			case active == nil:
				continue
			case f.Kind == "response":
				if f.Result == nil || f.Result.TurnID == "" {
					reset()
					continue
				}
				turn = v1.Params{DeviceID: device, TurnID: f.Result.TurnID, StreamID: inputID}
				credits = f.Result.Credits
			case f.PCM != nil:
				if f.StreamID != output.StreamID || f.Seq != received || len(out)+len(f.PCM) > 60*32000 {
					return
				}
				received++
				out = append(out, f.PCM...)
				output.Bytes = len(f.PCM)
				if v1.Event("stream.credit", output).Write(conn) != nil {
					return
				}
			case p == nil || p.TurnID != turn.TurnID:
				continue
			case f.Method == "stream.credit":
				credits += p.Bytes
			case f.Method == "input.stop":
				in = nil
			case f.Method == "output.speak":
				if p.Mode != "pcm" || p.Format != v1.Mono16K() {
					return
				}
				output = v1.Params{DeviceID: device, TurnID: p.TurnID, OutputID: p.OutputID, StreamID: p.StreamID}
				if v1.Response(f.ID, v1.Result{Accepted: true, Credits: 6400}).Write(conn) != nil {
					return
				}
			case f.Method == "output.end":
				if p.LastSeq == nil || *p.LastSeq+1 != received || len(out) == 0 || published {
					return
				}
				active.result = append(wavHeader(len(out)), out...)
				published = true
				close(active.ready)
				fetched = active.fetched
			case f.Method == "turn.finished":
				reset()
			}
		}
		for credits > 0 && len(in) > 0 {
			n := min(credits, len(in), 3200)
			if (v1.Frame{StreamID: inputID, Seq: seq, PCM: in[:n]}).Write(conn) != nil {
				return
			}
			seq++
			in = in[n:]
			credits -= n
			if len(in) == 0 {
				turn.LastSeq = new(seq - 1)
				if v1.Event("input.end", turn).Write(conn) != nil {
					return
				}
			}
		}
	}
}
