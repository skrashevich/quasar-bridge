package lightmusic

import (
	"encoding/json"
	"fmt"
	"time"
)

type musicProfile struct {
	Brightness  int    `json:"brightness"`
	Sensitivity int    `json:"sensitivity"`
	Speed       int    `json:"speed"`
	Effect      string `json:"effect"`
	Palette     string `json:"palette"`
}

func (p musicProfile) normalized() musicProfile {
	p.Brightness = max(1, min(100, p.Brightness))
	p.Sensitivity = max(0, min(255, p.Sensitivity))
	p.Speed = max(0, min(255, p.Speed))
	if p.Effect != "Частотная волна" {
		p.Effect = "Шкала"
	}
	if p.Palette != "Полосатая радуга" && p.Palette != "Вечеринка" {
		p.Palette = "Радуга"
	}
	return p
}
func (p musicProfile) payloadFor(ids []int, controls ...HAControls) []byte {
	p = p.normalized()
	fx := 132
	if p.Effect == "Частотная волна" {
		fx = 137
	}
	pal := 11
	if p.Palette == "Полосатая радуга" {
		pal = 12
	}
	if p.Palette == "Вечеринка" {
		pal = 6
	}
	all := len(controls) == 0
	var c HAControls
	if !all {
		c = controls[0]
	}
	segs := []map[string]int{}
	for _, id := range ids {
		seg := map[string]int{"id": id}
		if all || c.Effect != "" {
			seg["fx"] = fx
		}
		if all || c.Speed != "" {
			seg["sx"] = p.Speed
		}
		if all || c.Sensitivity != "" {
			seg["ix"] = p.Sensitivity
		}
		if all || c.Palette != "" {
			seg["pal"] = pal
		}
		segs = append(segs, seg)
	}
	body := map[string]any{"seg": segs}
	if all || c.Brightness != "" {
		body["bri"] = (p.Brightness*255 + 50) / 100
	}
	b, _ := json.Marshal(body)
	return b
}
func (s *wledSession) applyProfile(p *musicProfile) {
	if !s.active || p == nil {
		return
	}
	value := p.normalized()
	if s.applied != nil && *s.applied == value {
		return
	}
	if time.Now().Before(s.profileRetry) {
		return
	}
	s.profileRetry = time.Now().Add(2 * time.Second)
	ids := s.segments
	if len(ids) == 0 {
		ids = []int{0, 1}
	}
	var body []byte
	if s.controls == nil {
		body = value.payloadFor(ids)
	} else {
		body = value.payloadFor(ids, *s.controls)
	}
	if e := s.post(body); e != nil {
		log.Printf("music settings: %v", e)
		return
	}
	s.applied = &value
	log.Printf("music settings: brightness=%d sensitivity=%d speed=%d effect=%s palette=%s", value.Brightness, value.Sensitivity, value.Speed, value.Effect, value.Palette)
}

// buildControlTemplate uses only entity IDs validated by Config.Validate.
// Missing helpers preserve the preset; no installation-specific IDs are used.
func buildControlTemplate(c Config) string {
	expr := func(id, fallback string) string {
		if id == "" {
			return fallback
		}
		return "states('" + id + "')"
	}
	number := func(id string, defaultValue string) string {
		return expr(id, defaultValue) + "|int(" + defaultValue + ")"
	}
	enabled := "true"
	if c.Controls.Enabled != "" {
		enabled = "is_state('" + c.Controls.Enabled + "','on')"
	}
	return "{{ dict(playing=is_state('" + c.MusicEntity + "','playing') and state_attr('" + c.MusicEntity + "','media_content_type')=='music',alice=state_attr('" + c.MusicEntity + "','alice_state') or '',enabled=" + enabled + ",profile=dict(brightness=" + number(c.Controls.Brightness, "50") + ",sensitivity=" + number(c.Controls.Sensitivity, "128") + ",speed=" + number(c.Controls.Speed, "160") + ",effect=" + expr(c.Controls.Effect, "'Шкала'") + ",palette=" + expr(c.Controls.Palette, "'Радуга'") + ")) | to_json }}"
}

type haControl struct {
	Playing bool         `json:"playing"`
	Alice   string       `json:"alice"`
	Enabled bool         `json:"enabled"`
	Profile musicProfile `json:"profile"`
}

func decodeHAControl(data []byte) (haControl, error) {
	var envelope struct {
		Success bool            `json:"success"`
		Result  json.RawMessage `json:"result"`
	}
	var out haControl
	if e := json.Unmarshal(data, &envelope); e != nil || !envelope.Success {
		return out, fmt.Errorf("HA controls unavailable")
	}
	raw := envelope.Result
	if len(raw) > 0 && raw[0] == '"' {
		var text string
		if e := json.Unmarshal(raw, &text); e != nil {
			return out, e
		}
		raw = []byte(text)
	}
	e := json.Unmarshal(raw, &out)
	return out, e
}
