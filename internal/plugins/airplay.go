package plugins

import (
	"context"
	"errors"
	"io"
	"path/filepath"

	"github.com/skrashevich/quasar-bridge/internal/localfile"
)

// Automatic migration can only use the project's own release, never a
// configurable catalog or an arbitrary repository claiming the airplay ID.
const (
	bridgeRepository   = "skrashevich/quasar-bridge"
	bridgeRepositoryID = 1433549623
	bridgeOwnerID      = 15078499
)

func (s *Store) AirPlayPackage(ctx context.Context, version, source string) (Package, io.ReadCloser, error) {
	invalid := errors.New("неверный источник или версия службы AirPlay")
	if source == "release" {
		tag := "v" + version
		if version == "dev" {
			tag = ""
		}
		src, err := s.GitHub.ResolveRelease(ctx, bridgeRepository, tag, "")
		if err != nil {
			return Package{}, nil, err
		}
		if src.Pin.RepositoryID != bridgeRepositoryID || src.Pin.OwnerID != bridgeOwnerID || src.Manifest.Service != "airplay" || src.Pin.Tag != "v"+src.Manifest.Version {
			return Package{}, nil, invalid
		}
		return Package{Source: src}, nil, nil
	}
	// Offline packages supply a manifest and native binary from the same
	// verified installer archive. Never search user-writable data directories.
	raw, _, err := localfile.Read(filepath.Join(source, "plugin.json"), localfile.NoFollow, maxManifestBytes)
	if err != nil {
		return Package{}, nil, err
	}
	pkg, err := FilePackage(raw)
	if err != nil {
		return Package{}, nil, err
	}
	if pkg.Manifest.Service != "airplay" || version != "dev" && pkg.Manifest.Version != version {
		return Package{}, nil, invalid
	}
	f, _, err := localfile.Open(filepath.Join(source, pkg.Artifact.File), localfile.NoFollow)
	if err != nil {
		return Package{}, nil, err
	}
	return pkg, f, nil
}
