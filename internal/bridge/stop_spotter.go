package bridge

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/reply"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	quasarAudio    = "127.0.0.1:9850"
	quasarAlice    = "127.0.0.1:9875"
	ipcAudioData   = 158
	ipcAudioListen = 159
	ipcRemoting    = 210
)

func (n *Native) cancelEarlierLocalRequests(stop *nativeRequest) {
	n.mu.Lock()
	if n.listenTurn != stop || stop.canceled {
		n.mu.Unlock()
		return
	}
	var ids []string
	for _, previous := range n.requests {
		if previous == stop || previous.canceled || (previous.cloud && !previous.local) ||
			reply.DeliveryContext(previous.ctx).Err() != nil {
			continue
		}
		previous.canceled = true
		previous.cancel()
		n.takeCloudLocked(previous, true)
		ids = append(ids, previous.id)
		if previous.ttsID != "" {
			ids = append(ids, previous.ttsID)
		}
		if previous.progressTTS != "" && previous.progressTTS != previous.ttsID {
			ids = append(ids, previous.progressTTS)
		}
	}
	n.mu.Unlock()
	for _, id := range ids {
		_ = n.sendCancel(stop.ctx, id)
	}
}

// Only consume the firmware's AEC audio channel while the reply is playing.
// Playback can outlast the upstream audio stream, so the speaker's request
// status (or cancellation), rather than stream EOF, closes the subscription.
func (n *Native) startStopSpotterLocked(p *nativeRequest) {
	if n.StopSpotter == "" || p.stopSpotterCancel != nil || n.listenTurn != p {
		return
	}
	ctx, cancel := context.WithCancel(p.ctx)
	p.stopSpotterCancel = cancel
	n.wg.Go(func() {
		defer cancel()
		hit, err := listenForStop(ctx, n.StopSpotter)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("native_stop_spotter_unavailable", "error", err)
			}
			return
		}
		if hit {
			n.interruptSpokenReply(ctx, p)
		}
	})
}

func (n *Native) interruptSpokenReply(ctx context.Context, p *nativeRequest) {
	n.serverMu.Lock()
	defer n.serverMu.Unlock()
	n.mu.Lock()
	if ctx.Err() != nil || p.canceled || n.listenTurn != p {
		n.mu.Unlock()
		return
	}
	pending := reply.DeliveryContext(p.ctx).Err() == nil
	p.canceled = true
	// Give the player an end-of-stream before stopping it. If synthesis is
	// still in flight, dropping its future packets alone leaves the player open.
	streamErr := error(nil)
	if pending && p.audioStarted {
		streamErr = n.closeInterruptedAudio(ctx, p)
	}
	err := errors.Join(streamErr, stopAliceSpeech(ctx))
	p.cancel()
	n.abortListenLocked(p)
	n.takeCloudLocked(p, true)
	ttsID := p.ttsID
	n.mu.Unlock()
	if err != nil {
		slog.Warn("native_stop_spotter_cancel_failed", "request", requestTag(p.id), "error", err)
	} else {
		slog.Info("native_stop_spotter_requested", "request", requestTag(p.id))
	}
	if pending && ttsID != "" {
		_ = n.sendCancel(n.ctx, ttsID)
	}
}

func (n *Native) closeInterruptedAudio(ctx context.Context, p *nativeRequest) error {
	p.audioWaiting = false
	tail := append(binary.BigEndian.AppendUint32(nil, p.audioStream), p.audio.finishSilence()...)
	if err := n.down(ctx, websocket.MessageBinary, tail); err != nil {
		return err
	}
	m := &server.TServerMessage{Message: &server.TServerMessage_StreamControl{StreamControl: &stream.TStreamControl{
		MessageId: p.id,
		StreamId:  int64(p.audioStream),
		Action:    &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}},
	}}}
	data, err := (wire.Frame{Server: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	return n.down(ctx, websocket.MessageBinary, data)
}

func listenForStop(ctx context.Context, program string) (bool, error) {
	if !filepath.IsAbs(program) {
		return false, errors.New("QUASAR_LOCAL_STOP_SPOTTER must be an absolute path")
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(run, program)
	cmd.Env = []string{"LD_LIBRARY_PATH=/system/vendor/quasar/libs"}
	input, err := cmd.StdinPipe()
	if err != nil {
		return false, err
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	defer output.Close()
	if err := cmd.Start(); err != nil {
		return false, err
	}
	feed := make(chan error, 1)
	go func() {
		feed <- copyQuasarMic(run, input)
		_ = input.Close()
	}()
	line := bufio.NewScanner(output)
	hit := line.Scan() && line.Text() == "stop"
	cancel()
	feedErr := <-feed
	waitErr := cmd.Wait()
	if hit {
		return true, nil
	}
	return false, errors.Join(line.Err(), feedErr, waitErr)
}

func copyQuasarMic(ctx context.Context, dst io.Writer) error {
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", quasarAudio)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := writeQuasarIPC(conn, ipcAudioListen, ipcBytes(nil, 3, nil)); err != nil {
		return err
	}
	var length [4]byte
	var packet []byte
	for {
		_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second))
		if _, err := io.ReadFull(conn, length[:]); err != nil {
			return err
		}
		size := binary.LittleEndian.Uint32(length[:])
		if size == 0 || size > 1<<20 {
			return errors.New("invalid Quasar audio frame size")
		}
		if cap(packet) < int(size) {
			packet = make([]byte, size)
		}
		packet = packet[:size]
		if _, err := io.ReadFull(conn, packet); err != nil {
			return err
		}
		if pcm := quasarOmniPCM(packet); len(pcm) != 0 {
			if _, err := dst.Write(pcm); err != nil {
				return err
			}
		}
	}
}

func quasarOmniPCM(packet []byte) []byte {
	kind, _ := protowire.ConsumeVarint(ipcField(packet, 253, protowire.VarintType))
	if kind != ipcAudioData {
		return nil
	}
	for body := ipcField(packet, 252, protowire.BytesType); len(body) != 0; {
		num, kind, value, rest := popIPCField(body)
		body = rest
		if num != 1 || kind != protowire.BytesType || string(ipcField(value, 2, protowire.BytesType)) != "vqe_0" {
			continue
		}
		if rate := ipcField(value, 7, protowire.VarintType); rate != nil {
			if v, _ := protowire.ConsumeVarint(rate); v != 16000 {
				return nil
			}
		}
		if format := ipcField(value, 8, protowire.VarintType); format != nil {
			if v, _ := protowire.ConsumeVarint(format); v != 1 {
				return nil
			}
		}
		pcm := ipcField(value, 3, protowire.BytesType)
		if len(pcm)%2 == 0 {
			return pcm
		}
	}
	return nil
}

func stopAliceSpeech(ctx context.Context) error {
	conn, err := (&net.Dialer{Timeout: 250 * time.Millisecond}).DialContext(ctx, "tcp", quasarAlice)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetWriteDeadline(time.Now().Add(150 * time.Millisecond))
	capability := []byte("AliceCapability")
	message := ipcBytes(nil, 7, capability)
	if err := writeQuasarIPC(conn, ipcRemoting, ipcBytes(message, 20, ipcBytes(nil, 1, capability))); err != nil {
		return err
	}
	var state [2048]byte
	_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	_, _ = conn.Read(state[:])
	method := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 14) // STOP_TTS
	method = protowire.AppendVarint(protowire.AppendTag(method, 3, protowire.VarintType), 1)
	if err := writeQuasarIPC(conn, ipcRemoting, ipcBytes(message, 8, method)); err != nil {
		return err
	}
	_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	_, _ = conn.Read(state[:])
	return nil
}

func writeQuasarIPC(dst io.Writer, kind uint64, body []byte) error {
	packet := ipcBytes(make([]byte, 4), 252, body)
	packet = protowire.AppendVarint(protowire.AppendTag(packet, 253, protowire.VarintType), kind)
	binary.LittleEndian.PutUint32(packet, uint32(len(packet)-4))
	_, err := dst.Write(packet)
	return err
}

func ipcBytes(dst []byte, number protowire.Number, value []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(dst, number, protowire.BytesType), value)
}

func ipcField(b []byte, number protowire.Number, want protowire.Type) []byte {
	for len(b) != 0 {
		num, kind, value, rest := popIPCField(b)
		if num == number && kind == want {
			return value
		}
		b = rest
	}
	return nil
}

func popIPCField(b []byte) (protowire.Number, protowire.Type, []byte, []byte) {
	num, kind, size := protowire.ConsumeTag(b)
	if size < 0 {
		return 0, 0, nil, nil
	}
	b = b[size:]
	if kind == protowire.BytesType {
		value, size := protowire.ConsumeBytes(b)
		if size < 0 {
			return 0, 0, nil, nil
		}
		return num, kind, value, b[size:]
	}
	size = protowire.ConsumeFieldValue(num, kind, b)
	if size < 0 {
		return 0, 0, nil, nil
	}
	return num, kind, b[:size], b[size:]
}
