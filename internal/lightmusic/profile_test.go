package lightmusic

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProfileMusicOnly(t *testing.T) {
	calls := 0
	var got struct {
		Bri int                                 `json:"bri"`
		Seg []struct{ ID, FX, SX, IX, Pal int } `json:"seg"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		json.NewDecoder(r.Body).Decode(&got)
		w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()
	s := &wledSession{base: srv.URL, client: srv.Client()}
	p := musicProfile{50, 128, 160, "Частотная волна", "Вечеринка"}
	s.applyProfile(&p)
	if calls != 0 {
		t.Fatal("manual mode changed")
	}
	s.active = true
	s.applyProfile(&p)
	if calls != 1 || got.Bri != 128 || len(got.Seg) != 2 || got.Seg[0].FX != 137 || got.Seg[1].Pal != 6 {
		t.Fatalf("bad profile: %+v", got)
	}
	s.profileRetry = time.Time{}
	s.applyProfile(&p)
	if calls != 1 {
		t.Fatal("unchanged settings resent")
	}
}
func TestHAControlObjectAndJSONString(t *testing.T) {
	raw := `{"playing":true,"alice":"IDLE","enabled":true,"profile":{"brightness":50,"sensitivity":128,"speed":160,"effect":"Шкала","palette":"Радуга"}}`
	quoted, _ := json.Marshal(raw)
	for _, value := range []string{raw, string(quoted)} {
		c, e := decodeHAControl([]byte(`{"success":true,"result":` + value + `}`))
		if e != nil || !c.Enabled || !c.Playing || c.Profile.Sensitivity != 128 {
			t.Fatalf("decode: %+v %v", c, e)
		}
	}
}

func TestControlTemplateUsesConfiguredEntities(t *testing.T) {
	cfg := Config{MusicEntity: "media_player.demo", Controls: HAControls{Enabled: "input_boolean.music", Brightness: "input_number.level", Effect: "input_select.animation"}}
	if err := cfg.Controls.Validate(); err != nil {
		t.Fatal(err)
	}
	text := buildControlTemplate(cfg)
	for _, want := range []string{"media_player.demo", "input_boolean.music", "input_number.level", "input_select.animation"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %s", want)
		}
	}
	if strings.Contains(text, "svetomuzyka") {
		t.Fatal("installation-specific helper leaked")
	}
	if strings.Contains(buildControlTemplate(Config{MusicEntity: "media_player.demo"}), "input_") {
		t.Fatal("optional helpers required")
	}
}
func TestCustomSegmentProfile(t *testing.T) {
	var got struct {
		Seg []struct {
			ID int `json:"id"`
		} `json:"seg"`
	}
	if err := json.Unmarshal((musicProfile{50, 128, 160, "Шкала", "Радуга"}).payloadFor([]int{2, 5}), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Seg) != 2 || got.Seg[0].ID != 2 || got.Seg[1].ID != 5 {
		t.Fatalf("wrong target segments: %+v", got)
	}
}

func TestPartialHAProfilePreservesPreset(t *testing.T) {
	b := (musicProfile{50, 128, 160, "Шкала", "Радуга"}).payloadFor([]int{2}, HAControls{Brightness: "input_number.level"})
	var got map[string]json.RawMessage
	if json.Unmarshal(b, &got) != nil {
		t.Fatal("bad profile")
	}
	if _, ok := got["bri"]; !ok {
		t.Fatal("brightness missing")
	}
	for _, field := range []string{`"fx"`, `"pal"`, `"sx"`, `"ix"`} {
		if strings.Contains(string(b), field) {
			t.Fatalf("unspecified preset value overwritten: %s", b)
		}
	}
}
