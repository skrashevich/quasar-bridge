package bridge

import (
	"context"
	"errors"
	"testing"

	"github.com/coder/websocket"
)

func TestNativeAirPlayFailureDoesNotBlameModel(t *testing.T) {
	n, _, down := soundSession(t, resolverFunc(func(context.Context, string) (Resolution, error) {
		return Resolution{Route: "service_media"}, errors.New("bind failed")
	}))
	defer n.Close()
	if err := n.Client(t.Context(), websocket.MessageBinary, soundInput("airplay-failure")); err != nil {
		t.Fatal(err)
	}
	for {
		f := nextSoundFrame(t, down)
		if r := f.Server.GetEvent().GetAliceResponse(); r != nil {
			if got := r.GetVoiceResponse().GetOutputSpeech().GetText(); got != "Не удалось управлять воспроизведением. Проверьте подключение устройства." {
				t.Fatalf("speech=%q", got)
			}
			break
		}
	}
}

type airPlayMediaFake struct {
	active bool
	action string
}

func (f *airPlayMediaFake) Media(_ context.Context, action string) (MediaAction, bool) {
	return MediaAction{Run: func(context.Context) (string, error) { f.action = action; return "", nil }}, f.active
}

func TestAirPlayOwnsMediaCommandsOnlyWithSender(t *testing.T) {
	for _, tc := range []struct{ text, action string }{
		{"Алиса, пауза", "pause"}, {"продолжи музыку", "resume"}, {"стоп", "stop"},
		{"следующий трек", "next"}, {"предыдущий трек", "previous"}, {"громче", "volume_up"}, {"сделай тише", "volume_down"},
		{"громкость 5", "volume:50"}, {"Алиса, установи громкость на десять", "volume:100"}, {"громкость 0", "volume:0"}, {"громкость 35 процентов", "volume:35"}, {"поставь громкость на 5%", "volume:5"},
	} {
		for _, active := range []bool{false, true} {
			t.Run(tc.text+map[bool]string{false: "/inactive", true: "/active"}[active], func(t *testing.T) {
				control := &airPlayMediaFake{active: active}
				e := &Engine{Services: control}
				cfg := DefaultRoutingConfig()
				cfg.DefaultRoute = "yandex"
				if err := e.SetRouting(cfg); err != nil {
					t.Fatal(err)
				}
				d := e.Decide(t.Context(), tc.text)
				if !active {
					if d.Route != "yandex" {
						t.Fatalf("inactive receiver claimed media: %+v", d)
					}
					return
				}
				if d.Route != "service_media" || d.Source != "service_media" {
					t.Fatalf("sender media lost: %+v", d)
				}
				if _, err := e.ResolveDecision(t.Context(), tc.text, d); err != nil {
					t.Fatal(err)
				}
				if control.action != tc.action {
					t.Fatalf("action=%q want=%q", control.action, tc.action)
				}
			})
		}
	}
}

func TestAirPlayDoesNotClaimUnrelatedVolume(t *testing.T) {
	e := &Engine{Services: &airPlayMediaFake{active: true}}
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.DefaultRoute = "yandex"
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"не делай громче", "сделай телевизор тише", "прибавь яркость", "громче на кухне", "установи громкость телевизора на пять", "пауза и выключи свет", "громкость 11", "громкость 101 процент", "громкость телевизора 5", "не ставь громкость 5", "громкость минус один"} {
		if d := e.Decide(t.Context(), text); d.Route != "yandex" {
			t.Fatalf("claimed %q: %+v", text, d)
		}
	}
}

func TestVolumeFallsBackToSpeakerBeforeClassification(t *testing.T) {
	cfg := DefaultRoutingConfig()
	cfg.DefaultRoute = "llm"
	e := &Engine{}
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"Громкость 7", "Алиса, громкость семь", "установи громкость на 4", "громче", "сделай тише", "громкость 25 процентов"} {
		if d := e.Decide(t.Context(), text); d.Route != "yandex" || d.Source != "speaker_volume" {
			t.Errorf("%s: %+v", text, d)
		}
		if d := e.policy().Preview(text, ""); d.Route != "native" || d.Source != "speaker_volume" {
			t.Errorf("preview %s: %+v", text, d)
		}
	}
	for _, text := range []string{"громкость телевизора 7", "громкость 7 в спальне", "не ставь громкость 7", "громкость 11", "громкость 7 и выключи свет"} {
		if d := e.Decide(t.Context(), text); d.Source == "speaker_volume" {
			t.Errorf("%s: %+v", text, d)
		}
	}
	cfg.Rules = append(cfg.Rules, RoutingRule{Name: "custom", Route: "llm", Match: RoutingMatch{Regex: "^громкость 7$"}})
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	if d := e.Decide(t.Context(), "громкость 7"); d.Rule != "custom" {
		t.Fatal(d)
	}
}
