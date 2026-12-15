package bridge

import "testing"

func TestDropUnknownVoices(t *testing.T) {
	cases := []struct{ in, want string }{
		{`<speaker voice="kostya" speed="0.9">Привет`, `<speaker voice="kostya" speed="0.9">Привет`},
		{`<speaker voice="filipp" speed="0.9">Привет`, `<speaker speed="0.9">Привет`},
		{`<speaker voice="filipp">Привет`, `Привет`},
		{`<speaker voice='Zahar'>Привет`, `<speaker voice='Zahar'>Привет`},
		{`<speaker speed="1.1" voice="anton" effect="megaphone">Привет`, `<speaker speed="1.1" effect="megaphone">Привет`},
		{`Начало <speaker is_whisper="true">шёпот <speaker voice="madirus">конец`, `Начало <speaker is_whisper="true">шёпот конец`},
		{`Без разметки`, `Без разметки`},
	}
	for _, c := range cases {
		if got := dropUnknownVoices(c.in); got != c.want {
			t.Errorf("dropUnknownVoices(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestVoicePrefix(t *testing.T) {
	cases := []struct {
		voice string
		speed float64
		want  string
	}{
		{"", 0, ""},
		{"kostya", 0, `<speaker voice="kostya">`},
		{"kostya", 0.9, `<speaker voice="kostya" speed="0.9">`},
		{"", 1.2, `<speaker speed="1.2">`},
	}
	for _, c := range cases {
		if got := voicePrefix(c.voice, c.speed); got != c.want {
			t.Errorf("voicePrefix(%q, %v) = %q, want %q", c.voice, c.speed, got, c.want)
		}
	}
}
