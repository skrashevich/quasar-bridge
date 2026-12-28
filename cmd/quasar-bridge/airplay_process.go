package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	rpc "github.com/skrashevich/quasar-bridge/internal/airplayrpc"
)

// A receiver lives only between start and stop, never for a single query.
// One mutex serializes RPCs and switching versions or disabling the plugin.
type airPlayProcess struct {
	mu      sync.Mutex
	path    string
	config  rpc.Config
	child   *receiverProcess
	failure string
}

type receiverProcess struct {
	cmd         *exec.Cmd
	write, read *os.File
	replies     *bufio.Reader
	done        chan struct{}
}

func (p *airPlayProcess) available() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.path != ""
}

func (p *airPlayProcess) setPath(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.path == path {
		return
	}
	p.closeLocked()
	p.path = path
	p.failure = ""
}

func launchReceiver(path string) (*receiverProcess, error) {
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
	cmd.Stdin, cmd.Stdout = in, out
	// Do not forward Bridge credentials or plugin-controlled log messages.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LANG=C"}
	// Firmware-specific loader and output overrides used by station-pcm.
	for _, key := range []string{"LD_LIBRARY_PATH", "ALSA_CONFIG_PATH", "ALSA_CONFIG_DIR", "STATION_PCM_LIBRARY", "STATION_PCM_BACKEND"} {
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
	child := &receiverProcess{cmd: cmd, write: send, read: read, replies: bufio.NewReaderSize(read, 64<<10), done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(child.done) }()
	return child, nil
}

// EOF asks the plugin to close its receiver and PCM output. Bound the wait
// even if the executable is broken or stops reading the control channel.
func (p *airPlayProcess) closeLocked() {
	child := p.child
	if child == nil {
		return
	}
	p.child = nil
	child.write.Close()
	child.read.Close()
	select {
	case <-child.done:
	case <-time.After(7 * time.Second):
		_ = syscall.Kill(-child.cmd.Process.Pid, syscall.SIGKILL)
		<-child.done
	}
}

func (c *receiverProcess) exchange(ctx context.Context, req rpc.Request) (rpc.Response, error) {
	var res rpc.Response
	deadline := time.Now().Add(10 * time.Second)
	if req.Method == "status" {
		deadline = time.Now().Add(time.Second)
	}
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := c.write.SetWriteDeadline(deadline); err != nil {
		return res, err
	}
	if err := c.read.SetReadDeadline(deadline); err != nil {
		return res, err
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return res, err
	}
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
	switch res.Status.State {
	case rpc.StateStopped, rpc.StateStarting, rpc.StateRunning, rpc.StateStopping:
	default:
		return res, errors.New("invalid receiver state")
	}
	return res, nil
}

func (p *airPlayProcess) call(ctx context.Context, req rpc.Request) (rpc.Status, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	idle := rpc.Status{State: rpc.StateStopped, Name: p.config.Name, Error: p.failure}
	if err := ctx.Err(); err != nil {
		return idle, err
	}
	if p.child == nil {
		switch req.Method {
		case "status", "stop":
			return idle, nil
		case "start":
			if p.path == "" {
				return idle, errors.New("AirPlay plugin is not installed or disabled")
			}
			child, err := launchReceiver(p.path)
			if err != nil {
				p.failure = err.Error()
				return idle, err
			}
			p.child = child
			req.Config = &p.config
			p.failure = ""
		default:
			return idle, errors.New("AirPlay receiver is stopped")
		}
	}
	res, err := p.child.exchange(ctx, req)
	if err != nil {
		p.closeLocked()
		p.failure = fmt.Sprintf("AirPlay plugin unavailable: %v", err)
		idle.Error = p.failure
		return idle, err
	}
	if res.Error != "" {
		err = errors.New(res.Error)
	}
	if req.Method == "start" && res.Status.State != rpc.StateRunning && err == nil {
		err = errors.New("AirPlay receiver did not start")
	}
	if req.Method == "stop" || req.Method == "start" && err != nil || res.Status.State == rpc.StateStopped {
		p.closeLocked()
		p.failure = res.Status.Error
		if err != nil {
			p.failure = err.Error()
		}
	}
	return res.Status, err
}

func (p *airPlayProcess) Start(ctx context.Context) error {
	_, err := p.call(ctx, rpc.Request{Method: "start"})
	return err
}
func (p *airPlayProcess) Stop(ctx context.Context) error {
	_, err := p.call(ctx, rpc.Request{Method: "stop"})
	return err
}
func (p *airPlayProcess) Status() rpc.Status {
	s, _ := p.call(context.Background(), rpc.Request{Method: "status"})
	return s
}
func (p *airPlayProcess) Control(ctx context.Context, action string) error {
	_, err := p.call(ctx, rpc.Request{Method: "media", Action: action})
	return err
}
func (p *airPlayProcess) SetVolume(ctx context.Context, db float64) error {
	_, err := p.call(ctx, rpc.Request{Method: "volume", VolumeDB: db})
	return err
}
