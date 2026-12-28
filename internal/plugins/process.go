package plugins

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Services share one private, sequential JSON stream across requests. A
// timeout invalidates that stream, so late replies cannot satisfy a new call.
type Request struct {
	Method string         `json:"method"`
	Config any            `json:"config,omitempty"`
	Args   map[string]any `json:"args,omitempty"`
	Text   string         `json:"text,omitempty"`
}
type Response struct {
	Status  map[string]any `json:"status"`
	Message string         `json:"message,omitempty"`
	Result  any            `json:"result,omitempty"`
	Error   string         `json:"error,omitempty"`
}
type child struct {
	cmd         *exec.Cmd
	read, write *os.File
	replies     *bufio.Reader
	done        chan struct{}
}

func launch(path, dir, settings string, shell bool) (*child, error) {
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
	for _, key := range []string{"PATH", "LANG", "LC_ALL", "TMPDIR", "TZ", "LD_LIBRARY_PATH", "ALSA_CONFIG_PATH", "ALSA_CONFIG_DIR", "STATION_PCM_LIBRARY", "STATION_PCM_BACKEND"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		read.Close()
		send.Close()
		return nil, err
	}
	c := &child{cmd: cmd, write: send, read: read, replies: bufio.NewReaderSize(read, 64<<10), done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(c.done) }()
	return c, nil
}
func (c *child) close(force bool) {
	c.write.Close()
	c.read.Close()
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
	if err != nil || len(raw) >= 64<<10 {
		return res, errors.New("service request too large")
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	// After cancellation the caller discards this process, including the pipes.
	stop := context.AfterFunc(ctx, func() { c.read.Close(); c.write.Close() })
	defer stop()
	if _, err = c.write.Write(append(raw, '\n')); err != nil {
		return res, err
	}
	data, err := c.replies.ReadSlice('\n')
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
