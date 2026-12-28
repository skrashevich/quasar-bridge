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
			if req.Args != nil {
				req.Action, _ = req.Args["action"].(string)
			}
			err = r.Control(call, req.Action)
		case "volume":
			if req.Args != nil {
				percent, ok := req.Args["volume"].(float64)
				if !ok || percent < 0 || percent > 100 {
					err = errors.New("invalid volume")
					break
				}
				req.VolumeDB = -144
				if percent > 0 {
					req.VolumeDB = percent*0.3 - 30
				}
			}
			err = r.SetVolume(call, req.VolumeDB)
		default:
			err = errors.New("invalid method")
		}
		cancel()
		st := r.Status()
		res := rpc.Response{Status: rpc.Status{State: rpc.State(st.State), Name: st.Name, Address: st.Address, Error: st.Error, Connected: st.Connected, Playing: st.Playing, VolumeDB: st.VolumeDB}}
		if err != nil {
			res.Error = err.Error()
		} else {
			switch req.Method {
			case "start":
				res.Message = "AirPlay включён. Выберите колонку в списке AirPlay на вашем устройстве."
			case "stop":
				res.Message = "AirPlay выключен."
			case "status":
				res.Message = "AirPlay включён и готов к подключению."
			case "volume":
				res.Message = "Громкость AirPlay изменена."
			case "media":
				res.Message = map[string]string{"pause": "Пауза.", "resume": "Продолжаю.", "stop": "Воспроизведение остановлено.", "next": "Следующий трек.", "previous": "Предыдущий трек.", "restart": "Сначала.", "volume_up": "Громкость AirPlay изменена.", "volume_down": "Громкость AirPlay изменена."}[req.Action]
			}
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
