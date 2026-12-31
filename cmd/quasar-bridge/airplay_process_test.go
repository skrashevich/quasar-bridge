package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCleanAirPlayCacheLeavesPairingsAndUnknownFiles(t *testing.T) {
	dir := t.TempDir()
	file := func(name, data string) string {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cache := fmt.Sprintf("pcm/%x/", sha256.Sum256([]byte("player")))
	helper := file(cache+"station-pcm", "player")
	keep := []string{file("pairing.key", "key"), file(cache+"user", "ok"), file("pcm/"+strings.Repeat("b", 64)+"/station-pcm", "wrong hash")}
	if err := cleanAirPlayCache(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(helper); !os.IsNotExist(err) {
		t.Fatal("retained cache")
	}
	for _, path := range keep {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}
