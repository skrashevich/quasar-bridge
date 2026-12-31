package ngram

import (
	"strings"
	"testing"
)

func TestPredict(t *testing.T) {
	for _, tc := range []struct{ text, route string }{
		{"Привет!", "yandex"}, {"Сочини короткую сказку о роботе", "llm"}, {"Сочни короткую сказку о роботи", "llm"}, {"включи свет в кабинете", "home"}, {"поставь таймер на десять минут", "yandex"}, {"напиши программу на Python", "llm"}, {"объясни почему небо голубое", "yandex"}, {"", "unknown"}, {"......", "unknown"}, {strings.Repeat("я", 2049), "unknown"},
	} {
		got, v := Predict(tc.text)
		t.Logf("%.3f %s %s", v, got, tc.text[:min(len(tc.text), 96)])
		if got != tc.route || v < 0 || v > 1 {
			t.Errorf("want %s, got %s", tc.route, got)
		}
	}
}

func BenchmarkPredict(b *testing.B) {
	for b.Loop() {
		Predict("сочини короткую сказку о роботе")
	}
}
