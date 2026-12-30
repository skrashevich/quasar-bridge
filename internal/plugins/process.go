package plugins

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"net"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/sound"
)

// Services share one private, sequential JSON stream across requests. A
// timeout invalidates that stream, so late replies cannot satisfy a new call.
type Request struct {
	Commands   map[string]string `json:"commands,omitempty"`
	callback   *sound.Track
	pcm        []byte
	SessionID  string                `json:"session_id,omitempty"`
	Language   string                `json:"language,omitempty"`
	Format     string                `json:"format,omitempty"`
	SampleRate int                   `json:"sample_rate,omitzero"`
	Channels   int                   `json:"channels,omitzero"`
	Bytes      int                   `json:"bytes,omitzero"`
	Player     *Player               `json:"player,omitempty"`
	Context    *bridge.PluginContext `json:"context,omitempty"`
	Event      string                `json:"event,omitempty"`
	Messages   []llm.Message         `json:"messages,omitempty"`
	Tools      []llm.Tool            `json:"tools,omitempty"`
	Answer     string                `json:"answer,omitempty"`
	Method     string                `json:"method"`
	Config     any                   `json:"config,omitempty"`
	Args       map[string]any        `json:"args,omitempty"`
	Text       string                `json:"text,omitempty"`
}
type Player struct {
	CanResume bool   `json:"can_resume,omitzero"`
	Available bool   `json:"available"`
	Replaced  bool   `json:"replaced,omitzero"`
	OffsetMS  *int64 `json:"offset_ms,omitzero"`
}
type Playback struct {
	Command    string `json:"command,omitempty"`
	DurationMS int64  `json:"duration_ms,omitzero"`
	OffsetMS   int64  `json:"offset_ms,omitzero"`
	Subtitle   string `json:"subtitle,omitempty"`
	ArtworkURL string `json:"artwork_url,omitempty"`
	URL        string `json:"url"`
	Title      string `json:"title,omitempty"`
	Live       bool   `json:"live,omitzero"`
	Start      string `json:"start,omitempty"`
}
type Response struct {
	Classification *bridge.Classification `json:"classification,omitempty"`
	Recognition    *Recognition           `json:"recognition,omitempty"`
	Playback       *Playback              `json:"playback,omitempty"`
	Audio          []byte                 `json:"audio,omitempty"`
	Completion     *llm.Message           `json:"completion,omitempty"`
	Status         map[string]any         `json:"status"`
	Message        string                 `json:"message,omitempty"`
	Result         any                    `json:"result,omitempty"`
	Error          string                 `json:"error,omitempty"`
}
type child struct {
	platform           net.Conn
	serving            bool
	closing            atomic.Bool
	cmd                *exec.Cmd
	read, write, audio *os.File
	replies            *bufio.Reader
	done               chan struct{}
}

func launch(path, dir, settings string, shell bool) (*child, error) {
	return launchWithRoot(path, dir, settings, shell, "", nil, false, false, nil)
}

func launchWithRoot(path, dir, settings string, shell bool, root string, cleanup func(), stt, adapter bool, media *service) (*child, error) {
	in, send, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer in.Close()
	read, out, err := os.Pipe()
	if err != nil {
		send.Close()
		return nil, err
	}
	defer out.Close()
	cmd := exec.Command(path)
	if shell {
		cmd = exec.Command("/bin/sh", path)
	}
	cmd.Dir = dir
	cmd.Stdin, cmd.Stdout = in, out
	cmd.Env = []string{"QUASAR_PLUGIN_CONFIG=" + settings}
	if root != "" {
		cmd.Env = append(cmd.Env, "QUASAR_PLUGIN_ROOT="+root, "QUASAR_PLUGIN_DATA="+dir)
	}
	for _, key := range []string{"PATH", "LANG", "LC_ALL", "TMPDIR", "TZ", "LD_LIBRARY_PATH", "ALSA_CONFIG_PATH", "ALSA_CONFIG_DIR", "STATION_PCM_LIBRARY", "STATION_PCM_BACKEND"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var audio *os.File
	if stt {
		stream, writer, err := os.Pipe()
		if err != nil {
			read.Close()
			send.Close()
			return nil, err
		}
		defer stream.Close()
		audio = writer
		cmd.ExtraFiles = []*os.File{stream}
		cmd.Env = append(cmd.Env, "QUASAR_PLUGIN_STT_FD=3")
	}
	var conn net.Conn
	if adapter {
		var peer *os.File
		conn, peer, err = platformSocket(cmd)
		if err != nil {
			read.Close()
			send.Close()
			return nil, err
		}
		defer peer.Close()
	}
	if media != nil {
		closePlayer, err := media.startOutput(cmd)
		if err != nil {
			read.Close()
			send.Close()
			return nil, err
		}
		defer func() {
			if cmd.Process == nil {
				closePlayer()
			}
		}()
		release := cleanup
		cleanup = func() {
			closePlayer()
			if release != nil {
				release()
			}
		}
	}
	if err := cmd.Start(); err != nil {
		if conn != nil {
			conn.Close()
		}
		if audio != nil {
			audio.Close()
		}
		read.Close()
		send.Close()
		return nil, err
	}
	c := &child{cmd: cmd, platform: conn, audio: audio, write: send, read: read, replies: bufio.NewReaderSize(read, 64<<10), done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		if conn != nil {
			conn.Close()
		}
		if c.audio != nil {
			c.audio.Close()
		}
		// A wrapper can exit or crash before its helpers. Reap the remaining
		// members of its private process group before releasing the runtime.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if cleanup != nil {
			cleanup()
		}
		close(c.done)
	}()
	return c, nil
}
func (c *child) closePipes() {
	c.closing.Store(true)
	if c.platform != nil {
		c.platform.Close()
	}
	c.write.Close()
	c.read.Close()
	if c.audio != nil {
		c.audio.Close()
	}
}
func (c *child) close(force bool) {
	c.closePipes()
	if !force {
		select {
		case <-c.done:
			return
		case <-time.After(7 * time.Second):
		}
	}
	_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
	<-c.done
}

func (c *child) exchange(ctx context.Context, request any) (Response, error) {
	var res Response
	raw, err := json.Marshal(request)
	limit := 64 << 10
	if req, ok := request.(Request); ok && req.Method == "llm.chat" {
		limit = 512 << 10
	}
	if err != nil || len(raw) >= limit {
		return res, errors.New("service request too large")
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	// After cancellation the caller discards this process, including the pipes.
	stop := context.AfterFunc(ctx, c.closePipes)
	defer stop()
	if _, err = c.write.Write(append(raw, '\n')); err != nil {
		return res, err
	}
	if req, ok := request.(Request); ok && len(req.pcm) > 0 {
		if c.audio == nil || req.Method != "stt.push" || req.Bytes != len(req.pcm) {
			return res, errAction
		}
		if _, err := c.audio.Write(req.pcm); err != nil {
			return res, err
		}
	}
	data, err := c.replies.ReadSlice('\n')
	// Only the dedicated synthesis method accepts a larger, bounded Opus reply.
	if req, ok := request.(Request); ok && req.Method == "tts.synthesize" && errors.Is(err, bufio.ErrBufferFull) {
		buf := append([]byte(nil), data...)
		for errors.Is(err, bufio.ErrBufferFull) && len(buf) < (3<<20) {
			data, err = c.replies.ReadSlice('\n')
			buf = append(buf, data...)
		}
		data = buf
	}
	if err != nil {
		return res, err
	}
	if err = json.Unmarshal(data, &res, json.RejectUnknownMembers(true)); err != nil {
		return res, err
	}
	switch res.Status["state"] {
	case "stopped", "running", "starting", "stopping":
	default:
		return res, errors.New("invalid service state")
	}
	return res, ctx.Err()
}
