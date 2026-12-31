package ngram

import "testing"

func TestSimple(t *testing.T) {
	for _, tc := range []struct {
		simple bool
		text   string
	}{
		{true, "Сочини стих про космос"}, {true, "Сочини 2 строчки про кота"}, {true, "Расскажи анекдот про программиста"}, {true, "Напиши поздравление с днём рождения другу"}, {true, "Придумай сказку про ежа"}, {true, "объясни простыми словами что такое туча"},
		{false, "Сочини стих и объясни смысл каждой строки"}, {false, "Напиши код на Python для анализа текста"}, {false, "Сравни эффективность двух алгоритмов"}, {false, "Реши уравнение 5x + 17 = 22"}, {false, "Что такое инфаркт и как помочь человеку"}, {false, ""}, {false, "xyztmp"}, {false, "расскажи подробно о налогах"}, {false, "переведи документ на английский с пояснениями"}, {false, "а теперь усложни задачу"}, {false, "почему не работает устройство"}, {false, "Подробно объясни, что такое квантовое запутывание"},
	} {
		label, score := predict(tc.text, effortWeights, []string{"default", "simple"})
		t.Logf("%s %.3f %s", label, score, tc.text)
		if got := Simple(tc.text); got != tc.simple {
			t.Errorf("%q simple=%t", tc.text, got)
		}
	}
}
