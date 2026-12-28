// Package ngram routes standalone Russian utterances using quantized
// multinomial logistic regression over hashed character 3–5-grams.
package ngram

import (
	_ "embed"
	"math"
	"strings"
	"unicode"
)

//go:generate go run ./train
//go:embed weights.i8
var weights string

const Buckets = 32768
const Scale = 24

var Labels = [...]string{"llm", "home", "yandex"}

func Features(text string) (map[int]int, float64) {
	counts := map[int]int{}
	var squares int
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) }) {
		word := []rune(" " + strings.ReplaceAll(w, "ё", "е") + " ")
		for i := range word {
			h := uint32(2166136261)
			for j, c := range word[i:min(i+5, len(word))] {
				h = (h ^ uint32(c)) * 16777619
				if j >= 2 {
					k := int(h^(h>>16)) & (Buckets - 1)
					squares += 2*counts[k] + 1
					counts[k]++
				}
			}
		}
	}
	return counts, math.Sqrt(float64(squares))
}

func Predict(text string) (string, float64) {
	if len(text) > 2048 || len(weights) != Buckets*len(Labels) {
		return "unknown", 0
	}
	counts, norm := Features(text)
	if norm == 0 {
		return "unknown", 0
	}
	var sums [len(Labels)]int
	for key, count := range counts {
		for i := range sums {
			sums[i] += count * int(int8(weights[len(Labels)*key+i]))
		}
	}
	best := 0
	for i, v := range sums {
		if v > sums[best] {
			best = i
		}
	}
	var denom float64
	for _, v := range sums {
		denom += math.Exp(float64(v-sums[best]) / (Scale * norm))
	}
	return Labels[best], 1 / denom
}
