package lightmusic

import (
	"context"
	"testing"
	"time"
)

func TestConfigRejectsUnsafeEndpoints(t *testing.T) {
	for _, dest := range []string{"example.org:11988", "8.8.8.8:11988", "192.168.1.1:0", "192.168.1.1:65536"} {
		if (Config{Enabled: true, Destination: dest, MusicEntity: "media_player.speaker"}).Validate() == nil {
			t.Fatalf("accepted %s", dest)
		}
	}
	if (Config{Enabled: true, Destination: "192.168.10.193:11988", MusicEntity: "media_player.speaker", CaptureBackend: "midi_dmix", Preset: 202}).Validate() != nil {
		t.Fatal("valid configuration rejected")
	}
	if (Config{Enabled: true, Destination: "192.168.1.10:11988", MusicEntity: "media_player.x');bad("}).Validate() == nil {
		t.Fatal("template injection allowed")
	}
}
func TestDisabledAndCancelledRunReturn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		Run(ctx, Config{})
		Run(ctx, Config{Enabled: true, Destination: "192.168.1.1:11988", MusicEntity: "media_player.speaker", CaptureBackend: "midi_dmix", Preset: 202, StateFile: t.TempDir() + "/manual.json"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancelled module blocked bridge shutdown")
	}
}

func TestExplicitMidiBackendAndHelperValidation(t *testing.T) {
	c := Config{Enabled: true, Destination: "192.168.1.40:11988", MusicEntity: "media_player.demo", Preset: 37}
	if c.Validate() == nil {
		t.Fatal("implicit hardware backend accepted")
	}
	c.CaptureBackend = "midi_dmix"
	if c.Validate() != nil {
		t.Fatal("valid minimal config rejected")
	}
	c.Controls.Brightness = "input_number.level"
	if c.Validate() == nil {
		t.Fatal("profile without segments accepted")
	}
	c.Segments = []int{2, 5}
	if c.Validate() != nil {
		t.Fatal("custom segments rejected")
	}
	c.Controls.Enabled = "input_boolean.bad');execute("
	if c.Validate() == nil {
		t.Fatal("entity injection accepted")
	}
}
