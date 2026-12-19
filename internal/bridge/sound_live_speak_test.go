package bridge

import (
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/sound"
)

func TestMakeSoundDirectiveLiveMP3UsesFmRadio(t *testing.T) {
	dir, err := makeSoundDirective(sound.Request{
		URL:   "http://audio.example:18102/live.mp3",
		Title: "Live Radio",
		Live:  true,
		Speak: true,
	})
	if err != nil {
		t.Fatalf("makeSoundDirective error: %v", err)
	}
	payload := dir.GetPayload().AsMap()
	stream, ok := payload["stream"].(map[string]any)
	if !ok {
		t.Fatalf("expected stream object in payload, got %#v", payload["stream"])
	}
	if got := stream["format"]; got != "MP3" {
		t.Fatalf("expected MP3 format, got %#v", got)
	}
	if got := stream["type"]; got != "FmRadio" {
		t.Fatalf("expected FmRadio stream type for live MP3, got %#v", got)
	}
	p := &nativeRequest{
		soundDirective: dir,
		soundRequest:   &sound.Request{URL: "http://audio.example:18102/live.mp3", Speak: true},
	}
	if p.silentPlaybackLocked() {
		t.Fatalf("expected Speak=true not to suppress TTS output")
	}
}
