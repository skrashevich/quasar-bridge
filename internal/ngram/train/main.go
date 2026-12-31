// Command train regenerates weights.i8 and effort.i8 from curated samples without network access.
package main

import (
	"math"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/skrashevich/quasar-bridge/internal/ngram"
)

func main() {
	train("samples", "weights", ngram.Labels[:])
	train("effort", "effort", []string{"default", "simple"})
}
func train(samples, out string, labels []string) {
	data, err := os.ReadFile("train/" + samples + ".tsv")
	if err != nil {
		panic(err)
	}
	classes := len(labels)
	type example struct {
		keys  []int
		x     []float64
		label int
	}
	var rows []example
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		label, text, _ := strings.Cut(line, "\t")
		row := example{label: slices.Index(labels, label)}
		counts, norm := ngram.Features(text)
		if row.label < 0 || norm == 0 {
			panic(line)
		}
		for k := range counts {
			row.keys = append(row.keys, k)
		}
		sort.Ints(row.keys)
		for _, k := range row.keys {
			row.x = append(row.x, float64(counts[k])/norm)
		}
		rows = append(rows, row)
	}
	w := make([]float64, ngram.Buckets*classes)
	grad := make([]float64, len(w))
	for range 240 {
		clear(grad)
		for _, row := range rows {
			p := make([]float64, classes)
			for j, k := range row.keys {
				for i := range p {
					p[i] += row.x[j] * w[k*classes+i]
				}
			}
			var sum float64
			for i, v := range p {
				p[i] = math.Exp(v)
				sum += p[i]
			}
			for i := range p {
				p[i] /= sum
			}
			p[row.label]--
			for j, k := range row.keys {
				for i := range p {
					grad[k*classes+i] += row.x[j] * p[i]
				}
			}
		}
		for i := range w {
			w[i] -= 0.18 * (grad[i] + 0.025*w[i])
		}
	}
	quant := make([]byte, len(w))
	for i, v := range w {
		quant[i] = byte(int8(max(-127, min(127, math.Round(v*ngram.Scale)))))
	}
	if err = os.WriteFile(out+".i8", quant, 0644); err != nil {
		panic(err)
	}
}
