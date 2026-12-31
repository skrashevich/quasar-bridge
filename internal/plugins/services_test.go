package plugins

import (
	bundled "github.com/skrashevich/quasar-bridge-plugins/plugins"

	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/reply"
)

func serviceEdit(t *testing.T, s *Store, e Edit, pkg Package, body string) *Plan {
	t.Helper()
	base := bridge.DefaultRoutingConfig()
	e.Generation = s.State().Generation
	plan, err := s.Plan(base, e, pkg)
	if err != nil {
		t.Fatal(err)
	}
	stage := ""
	if plan.Downloads() {
		stage, err = s.StageWithReader(t.Context(), pkg, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(stage)
	}
	if err := s.Commit(plan, stage); err != nil {
		t.Fatal(err)
	}
	s.SyncServices(base, nil)
	if err := s.Cleanup(plan); err != nil {
		t.Fatal(err)
	}
	return plan
}

func serviceFixture(t *testing.T, template, program string, modify func(*Manifest)) Package {
	t.Helper()
	data, err := bundled.Fixtures.ReadFile(template)
	if err != nil {
		t.Fatal(err)
	}
	var m Manifest
	if err = json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if modify != nil {
		modify(&m)
	}
	m.Artifacts = map[string]Artifact{"linux-sh": {File: "service.sh", Size: int64(len(program)), SHA256: digestOf([]byte(program))}}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := FilePackage(raw)
	if err != nil {
		t.Fatal(err)
	}
	return pkg
}

const receiverScript = `#!/bin/sh
while IFS= read -r line; do
  printf '%s\n' "$line" >>requests
  case "$line" in
    *'"method":"stop"'*) echo '{"status":{"state":"stopped"}}'; exit 0;;
    *) echo '{"status":{"state":"running","name":"Room","connected":true,"playing":false}}';;
  esac
done
echo EOF >>requests
`

func TestServicesShareProcessAcrossVoiceToolsAndPanel(t *testing.T) {
	s := testStore(t)
	defer s.CloseServices()
	script, err := bundled.Fixtures.ReadFile("examples/stopwatch/stopwatch.sh")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := bundled.Fixtures.ReadFile("examples/stopwatch/plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := FilePackage(raw)
	if err != nil {
		t.Fatal(err)
	}
	item := serviceEdit(t, s, Edit{ID: "stopwatch", Operation: "install"}, pkg, string(script)).Item
	key := item.ServiceKey()
	engine := bridge.Engine{Services: s}
	if err := engine.SetRouting(s.Compose(bridge.DefaultRoutingConfig())); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	st, err := s.PanelCall(ctx, "stopwatch", key, nil, nil)
	if err != nil || st.Status["state"] != "stopped" {
		t.Fatal(st, err)
	}
	d := engine.Decide(ctx, "запусти секундомер")
	if d.Command != "p.stopwatch.start" {
		t.Fatal(d)
	}
	res, err := engine.ResolveDecision(ctx, "запусти секундомер", d)
	if err != nil || !strings.Contains(res.Answer, "запущен") {
		t.Fatal(res, err)
	}
	cancel()
	if _, err = s.Call(t.Context(), "p_stopwatch_lap", "{}"); err != nil {
		t.Fatal(err)
	}
	// Installing a second service must not disturb the first.
	other := serviceFixture(t, "airplay/plugin.base.json", receiverScript, nil)
	serviceEdit(t, s, Edit{ID: "airplay", Operation: "install"}, other, receiverScript)
	st, err = s.PanelCall(t.Context(), "stopwatch", key, new(1), nil)
	if err != nil || st.Status["laps"] != float64(2) || len(s.Definitions()) != 10 {
		t.Fatal(st, err, len(s.Definitions()))
	}
	if _, err = s.PanelCall(t.Context(), "stopwatch", key, new(9), nil); err == nil {
		t.Fatal("arbitrary control")
	}
	if _, err = s.PanelCall(t.Context(), "stopwatch", key, new(1), map[string]any{"extra": "bad"}); err == nil {
		t.Fatal("unapproved arguments")
	}
	bindings := []Binding{{Action: "start", Prefixes: []string{"начни отсчёт"}, ClassifierHint: "Начать отсчёт"}}
	p := serviceEdit(t, s, Edit{ID: "stopwatch", Operation: "configure", Bindings: bindings, DisabledTools: []string{"lap"}}, Package{}, "")
	if _, err = s.Call(t.Context(), "p_stopwatch_lap", "{}"); err == nil || len(s.Definitions()) != 9 {
		t.Fatal("disabled tool still available")
	}
	if _, err = s.PanelCall(t.Context(), "stopwatch", key, nil, nil); err == nil {
		t.Fatal("stale panel")
	}
	if _, err = engine.ResolveDecision(t.Context(), "запусти секундомер", d); err == nil {
		t.Fatal("stale voice request")
	}
	engine.PublishRouting(p.Policy)
	if engine.Decide(t.Context(), "начни отсчёт").Command != "p.stopwatch.start" || engine.Decide(t.Context(), "запусти секундомер").Command != "" {
		t.Fatal("bindings not applied")
	}
	serviceEdit(t, s, Edit{ID: "stopwatch", Operation: "disable"}, Package{}, "")
	if s.ServiceAvailable("stopwatch") || len(s.Definitions()) != 5 {
		t.Fatal("service still available")
	}
	serviceEdit(t, s, Edit{ID: "stopwatch", Operation: "purge"}, Package{}, "")
}

func TestServiceReceiverCompatibility(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{true: "legacy", false: "new"}[legacy], func(t *testing.T) {
			s := testStore(t)
			pkg := serviceFixture(t, "airplay/plugin.base.json", receiverScript, func(m *Manifest) {
				if legacy {
					m.Service = "airplay"
					m.Settings = nil
					m.Actions = map[string]Action{}
					m.Media = false
					m.Aliases = nil
					m.Panel = nil
				}
			})
			plan := serviceEdit(t, s, Edit{Operation: "install", ID: "airplay"}, pkg, receiverScript)
			if legacy {
				// Recreate the registry written before service manifests had actions.
				old := s.State()
				i := &old.Installed[0]
				i.Package.Manifest.Actions = map[string]Action{}
				i.Package.Manifest.Panel = nil
				i.Package.Manifest.Aliases = nil
				i.Package.Manifest.Media = false
				i.Bindings = nil
				if err := s.persist(old); err != nil {
					t.Fatal(err)
				}
			}
			s.CloseServices()
			s = Open(filepath.Join(filepath.Dir(s.root), "config.json"))
			defer s.CloseServices()
			opts := map[string]ServiceOptions{"airplay": {Config: map[string]any{"name": "Room"}}}
			base := bridge.DefaultRoutingConfig()
			s.SyncServices(base, opts)
			if !s.ServiceAvailable("airplay") || len(s.Definitions()) != 5 {
				t.Fatal(s.Problem, s.broken)
			}
			e := &bridge.Engine{Services: s}
			if err := e.SetRouting(s.Compose(base)); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct{ text, action string }{
				{"Алиса, включи эйрплей", "start"}, {"Включи AirPlay, пожалуйста!", "start"},
				{"запусти эйр плей", "start"}, {"enable airplay", "start"}, {"turn on air play", "start"},
				{"Алиса, выключи эйрплей", "stop"}, {"останови airplay", "stop"}, {"disable airplay", "stop"},
				{"turn off airplay", "stop"}, {"статус эйрплей", "status"}, {"эйрплей работает?", "status"}, {"airplay status", "status"},
			} {
				if d := e.Decide(t.Context(), tc.text); d.Command != "p.airplay."+tc.action {
					t.Errorf("%q: %+v", tc.text, d)
				}
			}
			for _, text := range []string{"не включай эйрплей", "не включи airplay", "не надо включать airplay", "как включить airplay", "расскажи про airplay", "найди в истории включи airplay", "выключи свет и включи airplay", "включи airplay и выключи свет", "включи airplay в спальне", "don't enable airplay", "не выключай эйрплей", "stop music", "включи музыку"} {
				if d := e.Decide(t.Context(), text); d.Command != "" {
					t.Errorf("matched %s", text)
				}
			}
			for _, bad := range []string{"null", "[]", `{"volume":null}`, `{"volume":-1}`, `{"volume":101}`, `{"volume":3.3}`, `{"volume":1,"other":true}`, `{"volume":2,"volume":1}`} {
				if _, err := s.Call(t.Context(), "p_airplay_volume", bad); err == nil {
					t.Fatal("accepted", bad)
				}
			}
			ctx := reply.WithPolicy(t.Context())
			res, err := e.Resolve(ctx, "включи airplay")
			if err != nil || !strings.HasPrefix(res.Answer, "AirPlay включён") || reply.ListeningAllowed(ctx) {
				t.Fatal(res, err)
			}
			if _, err = s.Call(t.Context(), "p_airplay_media", `{"action":"next"}`); err != nil {
				t.Fatal(err)
			}
			if _, err = s.Call(t.Context(), "p_airplay_volume", `{"volume":60}`); err != nil {
				t.Fatal(err)
			}
			if _, err = s.Call(t.Context(), "p_airplay_media", `{"action":"bad"}`); err == nil {
				t.Fatal("bad enum")
			}
			if _, err = s.Call(t.Context(), "p_airplay_stop", "{}"); err != nil {
				t.Fatal(err)
			}
			ctx = reply.WithPolicy(t.Context())
			if _, err = s.Call(ctx, "p_airplay_start", "{}"); err != nil || reply.ListeningAllowed(ctx) {
				t.Fatal("no listening suppression", err)
			}
			serviceEdit(t, s, Edit{ID: "airplay", Operation: "disable"}, Package{}, "")
			log, err := os.ReadFile(filepath.Join(s.root, "data", plan.Item.Instance, "requests"))
			if err != nil {
				t.Fatal(err)
			}
			volume := `"volume":60`
			if legacy {
				volume = `"volume_db":-12`
			}
			for _, want := range []string{`"name":"Room"`, `"action":"next"`, volume, `"method":"stop"`, "EOF"} {
				if !strings.Contains(string(log), want) {
					t.Errorf("missing %q in %s", want, log)
				}
			}
		})
	}
}

func TestServiceFaults(t *testing.T) {
	for _, body := range []string{"echo '{}'", "sleep 5", "exit 1", "yes x | head -c 70000"} {
		t.Run(body, func(t *testing.T) {
			s := testStore(t)
			defer s.CloseServices()
			script := "#!/bin/sh\nread line\n" + body + "\n"
			pkg := serviceFixture(t, "examples/stopwatch/plugin.json", script, func(m *Manifest) { a := m.Actions["start"]; a.TimeoutMS = 200; m.Actions["start"] = a })
			serviceEdit(t, s, Edit{ID: "stopwatch", Operation: "install"}, pkg, script)
			start := time.Now()
			if _, err := s.Call(t.Context(), "p_stopwatch_start", "{}"); err == nil || time.Since(start) > 3*time.Second {
				t.Fatalf("fault handling: %v", err)
			}
			st, err := s.CallService(t.Context(), "stopwatch", Request{Method: "status"})
			if err != nil || st.Status["state"] != "stopped" || st.Status["error"] == "" {
				t.Fatal(st, err)
			}
		})
	}
}
