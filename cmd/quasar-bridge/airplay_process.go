package main

// Compatibility adapter for the original /healthz and diagnostics HTTP API.
// The plugin registry owns the process and all voice, model and panel calls.
import (
	"context"
	"encoding/json/v2"
	"errors"
	"math"
	"time"

	rpc "github.com/skrashevich/quasar-bridge/internal/airplayrpc"
	"github.com/skrashevich/quasar-bridge/internal/plugins"
)

type airPlayProcess struct {
	store  *plugins.Store
	config rpc.Config
}

func (p *airPlayProcess) available() bool {
	return p.store != nil && p.store.ServiceAvailable("airplay")
}
func (p *airPlayProcess) call(ctx context.Context, method string, args map[string]any) error {
	if !p.available() {
		return errors.New("receiver unavailable")
	}
	_, err := p.store.CallService(ctx, "airplay", plugins.Request{Method: method, Args: args})
	return err
}
func (p *airPlayProcess) Start(ctx context.Context) error { return p.call(ctx, "start", nil) }
func (p *airPlayProcess) Stop(ctx context.Context) error  { return p.call(ctx, "stop", nil) }
func (p *airPlayProcess) Control(ctx context.Context, action string) error {
	return p.call(ctx, "media", map[string]any{"action": action})
}
func (p *airPlayProcess) SetVolume(ctx context.Context, db float64) error {
	return p.call(ctx, "volume", map[string]any{"volume": max(0.0, math.Round((db+30)/0.3))})
}
func (p *airPlayProcess) Status() rpc.Status {
	st := rpc.Status{State: rpc.StateStopped, Name: p.config.Name}
	if !p.available() {
		return st
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	res, err := p.store.CallService(ctx, "airplay", plugins.Request{Method: "status"})
	if err != nil {
		st.Error = err.Error()
		return st
	}
	data, _ := json.Marshal(res.Status)
	if json.Unmarshal(data, &st) != nil {
		st.Error = "invalid receiver status"
	}
	return st
}
