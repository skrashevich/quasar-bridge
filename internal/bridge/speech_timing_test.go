package bridge

import (
	"testing"
	"time"
)

func TestSpeechEnds(t *testing.T) {
	pcm := make([]float32, 16000)
	if x, y := speechEnds(pcm); x != 0 || y != 0 {
		t.Fatal(x, y)
	}
	for i := range pcm {
		pcm[i] = 0.00001
	}
	if x, y := speechEnds(pcm); x != 0 || y != 0 {
		t.Fatal("constant noise", x, y)
	}
	for i := 1600; i < 8000; i++ {
		pcm[i] = .01
	}
	for i := 8000; i < 8800; i++ {
		pcm[i] = .0007
	}
	pcm[15000] = .4
	if x, y := speechEnds(pcm); x != 8800 || y != 8000 {
		t.Fatal("soft ending and isolated click", x, y)
	}
}

func TestSpeechTimingSplitPages(t *testing.T) {
	now := time.Now()
	s := speechTiming{chunks: []speechChunk{
		{end: 80, at: now.Add(-time.Second)},
		{end: 180, at: now.Add(-500 * time.Millisecond)},
		{end: 200, at: now.Add(-100 * time.Millisecond)},
		{end: 240, at: now},
	}}
	s.pageDone(50, 0)
	s.pageDone(100, 6400)
	s.pageDone(180, 8000)
	s.pageDone(210, 16000)
	s.pageDone(240, 16000)
	end, last := s.arrivals(7200, 16000)
	if now.Sub(end) != 550*time.Millisecond || !last.Equal(now) {
		t.Fatal(end, last)
	}
}
