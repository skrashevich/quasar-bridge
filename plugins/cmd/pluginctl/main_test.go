package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckOffline(t *testing.T) {
	path := filepath.Join("..", "..", "template", "sh")
	if err := run([]string{"check", path}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	data, err := os.ReadFile(filepath.Join(path, "plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hello.sh"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if check(dir) == nil {
		t.Fatal("accepted changed file")
	}
}

func TestCatalogInput(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"entries", "revocations"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := run([]string{"verify", dir}); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	path := filepath.Join(dir, "revocations", digest+".json")
	data := []byte(`{"sha256":"` + digest + `","reason":"withdrawn"}`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	idx, err := index(dir)
	if err != nil || len(idx.Revocations) != 1 {
		t.Fatalf("catalog = %+v, %v", idx, err)
	}
	if err := os.Rename(path, filepath.Join(dir, "revocations", "other.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := index(dir); err == nil {
		t.Fatal("accepted mismatched filename")
	}
}

func TestPrivateSigningKey(t *testing.T) {
	file := filepath.Join(t.TempDir(), "test.key")
	if err := run([]string{"keygen", file}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"keygen", file}); err == nil {
		t.Fatal("overwrote existing signing key")
	}
	seed, err := os.ReadFile(file)
	if err != nil || len(seed) != 32 {
		t.Fatalf("unexpected seed size %d: %v", len(seed), err)
	}
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"sign", "../../catalog", "5", "2099-01-01T00:00:00Z", file}); err == nil {
		t.Fatal("signed with a world-readable seed")
	}
}
