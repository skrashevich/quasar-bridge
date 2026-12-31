package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/localfile"
	"github.com/skrashevich/quasar-bridge/internal/plugins"
	"github.com/skrashevich/quasar-bridge/internal/update"
)

// The old receiver was enabled by default but only created its identity on
// first start. Configuration, an empty directory or a PCM cache alone are not
// evidence that the user ever started the receiver.
func legacyAirPlay(cfg airPlayConfig, reg plugins.Registry) (bool, error) {
	if cfg.Disabled || cfg.DataDir == "" || reg.AirPlayManaged {
		return false, nil
	}
	for _, item := range reg.Installed {
		if item.Package.Manifest.ID == "airplay" {
			return false, nil // Includes disabled, revoked and damaged copies.
		}
	}
	raw, _, err := localfile.Read(filepath.Join(cfg.DataDir, "identity.json"), localfile.NoFollow, 4096)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var identity struct {
		UUID     string `json:"uuid"`
		DeviceID string `json:"device_id"`
	}
	if json.Unmarshal(raw, &identity) != nil || identity.UUID == "" || identity.DeviceID == "" {
		return false, errors.New("не удалось прочитать данные приёмника из identity.json")
	}
	return true, nil
}

func (p *pluginPanel) restoreAirPlay(ctx context.Context, source string) error {
	p.c.mu.Lock()
	cfg, reg := p.c.active, p.store.State()
	p.c.mu.Unlock()
	if needed, err := legacyAirPlay(cfg.AirPlay, reg); err != nil || !needed {
		return err
	}
	if p.store.Problem != "" {
		return errors.New(p.store.Problem)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	pkg, file, err := p.store.AirPlayPackage(ctx, update.Version, source)
	if err != nil {
		return fmt.Errorf("пакет AirPlay недоступен: %w", err)
	}
	if file != nil {
		defer file.Close()
	}
	return p.installAirPlay(ctx, reg.Generation, pkg, file)
}

func (p *pluginPanel) installAirPlay(ctx context.Context, generation uint64, pkg plugins.Package, file io.Reader) error {
	edit := plugins.Edit{Operation: "install", ID: "airplay", Generation: generation}
	p.c.mu.Lock()
	plan, err := p.store.Plan(p.c.active.Routing, edit, pkg)
	p.c.mu.Unlock()
	if err != nil {
		return err
	}
	stage, err := p.store.StageWithReader(ctx, pkg, file)
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Commit rechecks the registry generation, disk contents and revocations.
	// Recompose against current rules to preserve concurrent edits.
	if err := p.store.ImportReceiverSettings(ctx, plan, stage, p.c.active.AirPlay, p.c.active.Routing); err != nil {
		return fmt.Errorf("перенос настроек AirPlay: %w", err)
	}
	if err := p.store.Commit(plan, stage); err != nil {
		return err
	}
	p.syncServices()
	if p.c.engine != nil {
		if err := p.c.engine.SetRouting(p.c.composite(p.c.active).Routing); err != nil {
			return err
		}
	}
	slog.Info("airplay_migrated", "version", pkg.Manifest.Version, "target", pkg.Target)
	return nil
}

// Also cover an approved manual installation or an update from a pre-1.2
// receiver. A new installation without legacy state uses normal defaults.
func (p *pluginPanel) importLegacySettings(ctx context.Context, plan *plugins.Plan, stage string) error {
	if !plan.Downloads() || plan.Item.Package.Manifest.ID != "airplay" {
		return nil
	}
	cfg := p.c.active.AirPlay
	var defaults airPlayConfig
	defaults.defaults()
	if cfg == defaults {
		if _, err := os.Stat(filepath.Join(cfg.DataDir, "identity.json")); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
	}
	return p.store.ImportReceiverSettings(ctx, plan, stage, cfg, p.c.active.Routing)
}

// Only the original service and 1.1 used host settings at runtime.
func (p *pluginPanel) legacyReceiver() bool {
	for _, i := range p.store.State().Installed {
		m := i.Package.Manifest
		if m.ID == "airplay" && m.Service != "" {
			return m.Service == "airplay" || m.Version == "1.1.0" && len(m.Settings) == 0
		}
	}
	return false
}
