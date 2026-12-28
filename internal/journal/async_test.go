package journal

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func asyncWriter(t *testing.T) (*Writer, Config) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.Path = filepath.Join(t.TempDir(), "turns.jsonl")
	cfg.MaxTextChars = 4
	w := new(Writer)
	if err := w.Configure(cfg); err != nil {
		t.Fatal(err)
	}
	w.EnableAsync()
	t.Cleanup(func() {
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	})
	return w, cfg
}

func readJournal(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestAsyncReconfigureDrainsOldEvents(t *testing.T) {
	for _, change := range []string{"move", "disable", "limit", "failed"} {
		t.Run(change, func(t *testing.T) {
			w, cfg := asyncWriter(t)
			next := cfg
			switch change {
			case "move":
				next.Path += ".new"
			case "disable":
				next.Enabled = false
			case "limit":
				next.MaxTextChars = 100
			case "failed":
				next.Path = filepath.Dir(cfg.Path)
			}
			for i := range 48 {
				w.Record(Event{Event: fmt.Sprintf("before-%d", i), Text: "test-private", Speech: "test-voice"})
			}
			if err := w.Configure(next); (err != nil) != (change == "failed") {
				t.Fatalf("Configure: %v", err)
			}
			data := readJournal(t, cfg.Path)
			if bytes.Count(data, []byte("\n")) != 48 || bytes.Contains(data, []byte("test-")) || bytes.Count(data, []byte(`"truncated":true`)) != 48 {
				t.Fatal("old events were lost, moved or written with new text limits")
			}
			w.Record(Event{Event: "after", Text: "more-than-four"})
			w.Flush()
			if change == "failed" {
				next = cfg
			}
			current := readJournal(t, next.Path)
			if bytes.Contains(current, []byte(`"event":"after"`)) != next.Enabled {
				t.Fatal("incorrect enabled state after reload")
			}
			if bytes.Contains(current, []byte("more-than-four")) != (change == "limit") {
				t.Fatal("incorrect text limit after reload")
			}
			if change == "move" && bytes.Contains(current, []byte("before-")) {
				t.Fatal("old events leaked to new path")
			}
			if w.Dropped() != 0 || w.Failures() != 0 {
				t.Fatalf("dropped=%d failures=%d", w.Dropped(), w.Failures())
			}
		})
	}
}

func TestAsyncOverflowAndClose(t *testing.T) {
	w, cfg := asyncWriter(t)
	w.EnableAsync()
	// Simulate a slow file system. The worker can take at most one event
	// out of the channel while the file lock is held.
	w.mu.Lock()
	for i := range 100 {
		w.Record(Event{Event: fmt.Sprintf("event-%d", i)})
	}
	dropped := int(w.Dropped())
	w.mu.Unlock()
	if dropped < 35 || dropped > 36 || w.Failures() != 0 {
		t.Fatalf("dropped=%d failures=%d", dropped, w.Failures())
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	w.Record(Event{Event: "after-close"})
	w.Flush()
	lines := strings.Split(strings.TrimSpace(string(readJournal(t, cfg.Path))), "\n")
	if len(lines) != 100-dropped {
		t.Fatalf("wrote %d, dropped %d", len(lines), dropped)
	}
	if !strings.Contains(lines[0], `"event":"event-0"`) || strings.Contains(lines[len(lines)-1], "after-close") {
		t.Fatal("close or overflow did not preserve accepted events")
	}
}

func TestAsyncConcurrentFlushReloadClose(t *testing.T) {
	w, cfg := asyncWriter(t)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for range 200 {
				w.Record(Event{Event: "request"})
			}
		})
	}
	wg.Go(func() {
		for range 10 {
			w.Flush()
		}
	})
	wg.Go(func() {
		for i := range 10 {
			cfg.MaxTextChars = 10 + i
			if err := w.Configure(cfg); err != nil {
				t.Error(err)
			}
		}
	})
	wg.Go(func() {
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	})
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if w.Enabled() || w.Failures() != 0 {
		t.Fatalf("enabled=%v failures=%d", w.Enabled(), w.Failures())
	}
}

func BenchmarkJournalRecord(b *testing.B) {
	for _, async := range []bool{false, true} {
		b.Run(fmt.Sprintf("async=%t", async), func(b *testing.B) {
			cfg := DefaultConfig()
			cfg.Enabled = true
			cfg.Path = filepath.Join(b.TempDir(), "log")
			w := new(Writer)
			if err := w.Configure(cfg); err != nil {
				b.Fatal(err)
			}
			defer w.Close()
			if async {
				w.EnableAsync()
			}
			event := Event{Event: "request", Text: "какая погода"}
			b.ReportAllocs()
			// Measure complete batches, including writes. Never time discarded events.
			for b.Loop() {
				for range 32 {
					w.Record(event)
				}
				w.Flush()
			}
			if w.Dropped() != 0 || w.Failures() != 0 {
				b.Fatal("incomplete benchmark writes")
			}
			b.ReportMetric(32, "events/op")
		})
	}
}
