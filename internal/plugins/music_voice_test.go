package plugins

import (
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
