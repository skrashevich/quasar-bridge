package lightmusic

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"
)

// Build a synthetic RFC1918 fixture, never a deployment address.
func testDestination(port string) string {
	return net.JoinHostPort(netip.AddrFrom4([4]byte{10, 0, 0, 1}).String(), port)
}
func testConfig() Config {
	return Config{Enabled: true, Destination: testDestination("11988"), MusicEntity: "media_player.speaker", CaptureBackend: "midi_dmix", Preset: 37}
}

func TestConfigRejectsUnsafeEndpoints(t *testing.T) {
	for _, dest := range []string{"example.org:11988", "8.8.8.8:11988", testDestination("0"), testDestination("65536")} {
		c := testConfig()
		c.Destination = dest
		if c.Validate() == nil {
			t.Fatalf("accepted %s", dest)
		}
	}
	if testConfig().Validate() != nil {
		t.Fatal("valid configuration rejected")
	}
	c := testConfig()
	c.MusicEntity = "media_player.x');bad("
	if c.Validate() == nil {
		t.Fatal("template injection allowed")
	}
}
func TestDisabledAndCancelledRunReturn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fixture := testConfig()
	fixture.StateFile = t.TempDir() + "/manual.json"
	done := make(chan struct{})
	go func() {
		Run(ctx, Config{})
		Run(ctx, fixture)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancelled module blocked bridge shutdown")
	}
}

func TestExplicitMidiBackendAndHelperValidation(t *testing.T) {
	c := testConfig()
	c.CaptureBackend = ""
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
