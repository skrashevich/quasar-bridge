package plugins

import (
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

func TestNamedMusicRouting(t *testing.T) {
	m := bundledGoManifest(t, "subsonic")
	s := testStore(t)
	edit := Edit{Operation: "install", ID: m.ID, Bindings: m.DefaultBindings(), Settings: map[string]any{"service_name": "Маяк", "service_aliases": "ма як", "query_suffixes": "с моей музыки"}}
	compile := func() *bridge.RoutingPolicy {
		t.Helper()
		plan, err := s.Plan(bridge.DefaultRoutingConfig(), edit, Package{Source: Source{Manifest: m}})
		if err != nil {
			t.Fatal(err)
		}
		return plan.Policy
	}
	p := compile()
	for _, tc := range []struct{ text, action, query string }{
		{"Алиса, включи Синий рассвет из Маяка", "play", "Синий рассвет"},
		{"Включи Синий рассвет с Маяк музыки!", "play", "Синий рассвет"},
		{"включи песню Свет из маяка", "play", "песню Свет"},
		{"поставь трек Свет из ма яка", "play", "трек Свет"},
		{"включи «Звёзды» с моей музыки", "play", "Звёзды"},
		{"найди Свет из маяка", "find", "Свет"},
		{"Маяк включи песню Свет", "play", ""},
		{"Ма як пауза", "control", ""},
		{"Маяк очередь", "queue", ""},
	} {
		d := p.Preview(tc.text, "")
		if d.Command != commandID(m.ID, tc.action) {
			t.Errorf("%q: %+v", tc.text, d)
			continue
		}
		if tc.query != "" {
			for _, b := range edit.Bindings {
				if b.Action == tc.action {
					_, _, pattern := musicNames(Snapshot{Package: Package{Source: Source{Manifest: m}}, Settings: edit.Settings}).expand(b)
					got := musicRequest(b, pattern, tc.text)
					if got.Arguments["query"] != tc.query || b.Arguments["query"] != "" {
						t.Errorf("%q got %v, original %v", tc.text, got.Arguments, b.Arguments)
					}
				}
			}
		}
	}
	for _, text := range []string{"включи Свет", "Включи Синий рассвет", "Включи песню Свет с Яндекс музыки", "включи рассвет из маяка завтра", "не включи рассвет из маяка", "включи маяковский", "включи из маяка", "включи свет в кабинете", "включи Синий рассвет из маяков"} {
		if d := p.Preview(text, ""); d.Command != "" {
			t.Errorf("unexpected match %q: %+v", text, d)
		}
	}
	if d := p.Preview("включи свет в кабинете", ""); d.Route != "home" {
		t.Fatal(d)
	}
	if d := p.Preview("включи песню Рассвет", ""); d.Route != "yandex" {
		t.Fatal(d)
	}
	edit.Settings["service_name"] = "А+Б"
	p = compile()
	for _, text := range []string{"Маяк пауза", "включи рассвет из Маяка", "включи рассвет из ААБ"} {
		if d := p.Preview(text, ""); d.Command != "" {
			t.Errorf("unexpected match %q: %+v", text, d)
		}
	}
	if d := p.Preview("включи рассвет из А+Б", ""); d.Command != commandID(m.ID, "play") {
		t.Fatal(d)
	}
	edit.Settings["service_name"] = ""
	if d := compile().Preview("включи рассвет с моей музыки", ""); d.Command != "" {
		t.Fatal(d)
	}
}

func TestOtherMusicPlayers(t *testing.T) {
	for _, tc := range []struct{ id, name, alias, play, other string }{
		{"yt-music", "ютуб", "youtube", "Алиса, включи Синий рассвет с Ютуба", "из Саундклауда"},
		{"soundcloud", "саундклауд", "sound cloud", "Алиса, включи Синий рассвет из Саундклауда", "с Ютуба"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			m := bundledGoManifest(t, tc.id)
			s := testStore(t)
			edit := Edit{Operation: "install", ID: m.ID, Bindings: m.DefaultBindings()}
			plan := func() *Plan {
				t.Helper()
				p, err := s.Plan(bridge.DefaultRoutingConfig(), edit, Package{Source: Source{Manifest: m}})
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			check := func(p *Plan, action, text, want string) {
				t.Helper()
				if d := p.Policy.Preview(text, ""); d.Command != commandID(m.ID, action) {
					t.Fatalf("%q: %+v", text, d)
				}
				for _, binding := range p.Item.Bindings {
					if binding.Action != action {
						continue
					}
					_, _, re := musicNames(p.Item.Snapshot).expand(binding)
					if q := musicRequest(binding, re, text).Arguments["query"]; q != want || binding.Arguments["query"] != "" {
						t.Fatalf("%q: %v", text, q)
					}
					return
				}
				t.Fatal("missing binding")
			}
			p := plan()
			for _, text := range []string{tc.play, "Включи песню Синий рассвет с " + tc.name + " музыки", "поставь трек Синий рассвет на " + tc.name + "е", "включи Синий рассвет с " + tc.alias, "включи Синий рассвет из " + tc.name + "а!"} {
				check(p, "play", text, "Синий рассвет")
			}
			for _, text := range []string{"включи Синий рассвет " + tc.other, "включи свет в комнате", "включи песню Синий рассвет", "не " + tc.play, tc.play + " завтра"} {
				if d := p.Policy.Preview(text, ""); d.Command != "" {
					t.Errorf("unexpected match %q: %+v", text, d)
				}
			}
			edit.Settings = map[string]any{"service_name": "Мой канал", "service_aliases": "Канал", "query_suffixes": "из моей фонотеки"}
			p = plan()
			check(p, "play", "включи Синий рассвет из моего КАНАЛА с Мой канал музыки", "Синий рассвет из моего КАНАЛА")
			check(p, "play", "включи Синий рассвет из моей фонотеки", "Синий рассвет")
			if d := p.Policy.Preview(tc.play, ""); d.Command != "" {
				t.Fatal("kept old name", d)
			}
			if d := p.Policy.Preview("Канал пауза", ""); !strings.HasPrefix(d.Command, "p."+m.ID+".") {
				t.Fatal(d)
			}
			if tc.id == "soundcloud" {
				check(p, "find", "найди Синий рассвет на Канале", "Синий рассвет")
			}
			// Existing catalog installations have no name setting. Use only
			// explicit bindings and never broaden a wake-word scope.
			delete(m.Settings, "service_name")
			edit.Settings = nil
			edit.Bindings = []Binding{{Action: "play", Arguments: map[string]any{"query": ""}, Prefixes: []string{"включи {query} {music_source:Канал,Эфир}"}, WakeWords: []string{"local"}}}
			p = plan()
			if d := p.Policy.Preview("включи джаз с Канала", ""); d.Command != "" {
				t.Fatal(d)
			}
			if d := p.Policy.Preview("включи джаз с Эфира", "local"); d.Command != commandID(m.ID, "play") {
				t.Fatal(d)
			}
		})
	}
}

func TestReceiverVoiceNameAndVolume(t *testing.T) {
	s := testStore(t)
	defer s.CloseServices()
	pkg := serviceFixture(t, "airplay/plugin.base.json", receiverScript, nil)
	plan := serviceEdit(t, s, Edit{Operation: "install", ID: "airplay", Settings: map[string]any{"service_name": "Приёмник", "service_aliases": "Ресивер", "name": "Speaker"}}, pkg, receiverScript)
	if plan.Item.Settings["name"] != "Speaker" {
		t.Fatal("voice name changed network name")
	}
	for text, action := range map[string]string{"Алиса, включи приёмник": "start", "отключи ресивер": "stop", "статус приёмник": "status"} {
		if d := plan.Policy.Preview(text, ""); d.Command != commandID("airplay", action) {
			t.Fatal(text, d)
		}
	}
	if d := plan.Policy.Preview("включи джаз из приёмника", ""); d.Command != "" {
		t.Fatal(d)
	}
	if _, err := s.CallService(t.Context(), "airplay", Request{Method: "start"}); err != nil {
		t.Fatal(err)
	}
	e := bridge.Engine{Services: s}
	e.PublishRouting(plan.Policy)
	for _, text := range []string{"громкость 7", "громче"} {
		if d := e.Decide(t.Context(), text); d.Route != "service_media" {
			t.Fatal(text, d)
		}
	}
}
