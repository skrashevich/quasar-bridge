package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"

	"github.com/skrashevich/quasar-bridge/internal/localfile"
	"github.com/skrashevich/quasar-bridge/internal/plugins"
)

// A local administrator can bootstrap a speaker without a Station to speak
// an approval code. This path is CLI-only and never launches a plugin.
func applyPluginFile(ctx context.Context, path string, cfg config, filename string) error {
	var edit plugins.Edit
	data, _, err := localfile.Read(filename, localfile.NoFollow, 128<<10)
	if err != nil || json.Unmarshal(data, &edit, json.RejectUnknownMembers(true)) != nil || edit.ID == "" {
		return errors.New("invalid local plugin edit")
	}
	store := plugins.OpenForEcosystem(path, cfg.ecosystem())
	edit.Generation = store.State().Generation
	var pkg plugins.Package
	if edit.Operation == "install" || edit.Operation == "update" {
		raw, _, err := localfile.Read(filepath.Join(filepath.Dir(filename), "plugin.json"), localfile.NoFollow, 64<<10)
		if err != nil {
			return err
		}
		pkg, err = plugins.FilePackage(raw)
		if err != nil {
			return err
		}
		if edit.ID != pkg.Manifest.ID {
			return errors.New("plugin ID mismatch")
		}
	}
	plan, err := store.Plan(cfg.Routing, edit, pkg)
	if err != nil {
		return err
	}
	stage := ""
	if plan.Downloads() {
		artifact, _, err := localfile.Open(filepath.Join(filepath.Dir(filename), pkg.Artifact.File), localfile.NoFollow)
		if err != nil {
			return err
		}
		defer artifact.Close()
		stage, err = store.StageWithReader(ctx, pkg, artifact)
		if err != nil {
			return err
		}
		defer os.RemoveAll(stage)
	}
	if err := store.Commit(plan, stage); err != nil {
		return err
	}
	return store.Cleanup(plan)
}
