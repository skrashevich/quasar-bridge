// The receiver is an optional service plugin. Its only control channel is
// the private stdin/stdout pipe owned by the Bridge process.
package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	rpc "github.com/skrashevich/quasar-bridge/internal/airplayrpc"
	airplay "github.com/skrashevich/station-airplay"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	go func() { <-ctx.Done(); os.Stdin.Close() }()
	if err := serve(ctx, os.Stdin, os.Stdout); err != nil && ctx.Err() == nil {
		log.Print(err)
		os.Exit(1)
	}
}

func serve(ctx context.Context, in io.Reader, out io.Writer) error {
	var r *airplay.Receiver
	defer func() {
		if r != nil {
			stop, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			_ = r.Stop(stop)
		}
	}()
	scanner := bufio.NewScanner(in)
	for scanner.Scan() {
		var req rpc.Request
		if err := json.Unmarshal(scanner.Bytes(), &req, json.RejectUnknownMembers(true)); err != nil {
			return err
		}
		var err error
		if r == nil {
			if req.Method != "start" || req.Config == nil {
				return errors.New("expected start with configuration")
			}
			c := req.Config
			cfg := airplay.Config{Name: c.Name, Interface: c.Interface, ListenAddress: c.ListenAddress, DataDir: c.DataDir, Aplay: c.Aplay, Device: c.Device, InitialVolumeDB: c.InitialVolumeDB}
			if c.OutputDelayMS != nil {
				cfg.OutputDelay = new(time.Duration(*c.OutputDelayMS) * time.Millisecond)
			}
			r, err = airplay.New(cfg)
			if err != nil {
				return err
			}
		}
		call, cancel := context.WithTimeout(ctx, 8*time.Second)
		switch req.Method {
		case "start":
			err = r.Start(ctx)
		case "stop":
			err = r.Stop(call)
		case "status":
		case "media":
			err = r.Control(call, req.Action)
		case "volume":
			err = r.SetVolume(call, req.VolumeDB)
		default:
			err = errors.New("invalid method")
		}
		cancel()
		st := r.Status()
		res := rpc.Response{Status: rpc.Status{State: rpc.State(st.State), Name: st.Name, Address: st.Address, Error: st.Error, Connected: st.Connected, Playing: st.Playing, VolumeDB: st.VolumeDB}}
		if err != nil {
			res.Error = err.Error()
		}
		data, err := json.Marshal(res)
		if err != nil {
			return err
		}
		if _, err = out.Write(append(data, '\n')); err != nil {
			return err
		}
		if req.Method == "stop" || req.Method == "start" && res.Error != "" {
			return nil
		}
	}
	return scanner.Err()
}
