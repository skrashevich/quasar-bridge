package llm

import (
	"fmt"
	"strings"
	"testing"
)

func TestReadResponseStreamFastPathEdgeCases(t *testing.T) {
	var got strings.Builder
	var doneCalls int
	stream := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"r1","status":"in_progress"}}`,
		``,
		`data: {"type":"response.in_progress","response":{"id":"r1","status":"in_progress"}}`,
		``,
		`data: {"type":"response.output_text.delta","delta":"\u041f\u0440\u0438\u0432\u0435\u0442, \"мир\"!\n"}`,
		``,
		`data: {"type":"response.output_text.delta","delta":"Всё быстро."}`,
		``,
		`data: {"type":"response.output_text.done","text":"Привет, \"мир\"!\nВсё быстро."}`,
		``,
		`data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Привет, \"мир\"!\nВсё быстро."}]}]}}`,
		``,
	}, "\n")
	raw, err := readResponseStreamWithCallbacks(strings.NewReader(stream), func(d string) {
		got.WriteString(d)
	}, func() {
		doneCalls++
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.String() != "Привет, \"мир\"!\nВсё быстро." {
		t.Fatalf("deltas = %q", got.String())
	}
	if doneCalls != 1 {
		t.Fatalf("doneCalls = %d, want 1", doneCalls)
	}
	if !strings.Contains(string(raw), `"status":"completed"`) {
		t.Fatalf("unexpected completed payload: %s", raw)
	}

	// Malformed JSON inside a delta event must still be rejected.
	bad := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\" trailing}\n\n"
	if _, err := readResponseStreamWithCallbacks(strings.NewReader(bad), nil, nil); err == nil {
		t.Fatal("expected error on malformed delta JSON")
	}
}

func BenchmarkReadResponseStream(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("data: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\"}}\n\n")
	sb.WriteString("data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\"}}\n\n")
	for i := range 60 {
		fmt.Fprintf(&sb, "data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"слово%d \"}\n\n", i)
	}
	sb.WriteString("data: {\"type\":\"response.output_text.done\",\"text\":\"готово\"}\n\n")
	sb.WriteString("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"готово\"}]}]}}\n\n")
	payload := sb.String()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := readResponseStreamWithCallbacks(strings.NewReader(payload), func(string) {}, func() {}); err != nil {
			b.Fatal(err)
		}
	}
}
