package plugins

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
)

const exampleScript = "#!/bin/sh\necho hi\n"

func exampleManifest() string {
	return fmt.Sprintf(`{
        "schema":1,"protocol":1,"data_version":1,"id":"notes","name":"Заметки","version":"1.2.0","summary":"Save notes","license":"MIT",
        "uses":{"storage":false,"network":["api.example.org"]},
        "actions":{"add":{"title":"Добавить","effect":"write","example":"Запиши заметку","prefixes":["Запиши"]}},
        "settings":{
            "style":{"type":"choice","label":"Style","options":["a","b"],"default":"a"},
            "limit":{"type":"integer","label":"Limit","default":10},
            "memo":{"type":"string","label":"Memo","default":""},
            "sync":{"type":"boolean","label":"Sync","default":false}
        },
        "artifacts":{"linux-sh":{"file":"notes.sh","size":%d,"sha256":"%x"}}
    }`, len(exampleScript), sha256.Sum256([]byte(exampleScript)))
}

func TestParseManifestAndSettings(t *testing.T) {
	m, err := ParseManifest([]byte(exampleManifest()))
	if err != nil {
		t.Fatal(err)
	}
	if m.Actions["add"].Dialogue != "preserve" {
		t.Fatal("an existing plugin must preserve dialogue")
	}
	if m.Actions["add"].TimeoutMS != 10000 {
		t.Fatal("default timeout")
	}
	cfg := map[string]any{"style": "b", "limit": float64(-2147483648)}
	verified, err := m.ValidateSettings(cfg)
	if err != nil || len(verified) != 4 || len(cfg) != 2 || verified["style"] != "b" || verified["sync"] != false || verified["memo"] != "" {
		t.Fatalf("settings %v %v", verified, err)
	}
	for _, invalid := range []map[string]any{
		{"unknown": true}, {"limit": 2147483648.0}, {"limit": 1.2}, {"style": "c"}, {"style": nil}, {"sync": "true"},
		{"memo": "\x00"}, {"memo": "\u2069"}, {"memo": strings.Repeat("я", 257)},
	} {
		if _, err := m.ValidateSettings(invalid); err == nil {
			t.Errorf("accepted settings %v", invalid)
		}
	}
	target, file, err := m.SelectArtifact()
	if err != nil || target != "linux-sh" || file.File != "notes.sh" {
		t.Fatalf("selection %s %v %v", target, file, err)
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseManifest(data); err != nil {
		t.Fatal(err)
	}
}

func TestInstallInstructions(t *testing.T) {
	withInstructions := func(value string) []byte {
		return []byte(strings.Replace(exampleManifest(), `"license":`, `"install_instructions":`+value+`,"license":`, 1))
	}
	for _, text := range []string{"Установите плеер.\nhttps://example.org/docs\n\nЗадайте порт.", strings.Repeat("я", 2048)} {
		value, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		m, err := ParseManifest(withInstructions(string(value)))
		if err != nil || m.InstallInstructions != text {
			t.Fatalf("instructions lost during parsing: %v", err)
		}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		saved, err := ParseManifest(raw)
		if err != nil || saved.InstallInstructions != text {
			t.Fatalf("instructions lost on reload: %v", err)
		}
	}
	for _, value := range []string{`""`, `" \n "`, `"a\tb"`, `"a\u202eb"`, `"a\u0000b"`, `null`, `[]`, `123`, `"` + strings.Repeat("я", 2049) + `"`} {
		if _, err := ParseManifest(withInstructions(value)); err == nil {
			t.Errorf("accepted invalid instructions %.20s", value)
		}
	}
}

func TestManifestRejectsInvalidFields(t *testing.T) {
	for _, pair := range [][2]string{
		{`"schema":1`, `"schema":2`}, {`"schema":1`, `"schema":1,"schema":1`},
		{`"protocol":1`, `"Protocol":1`}, {`"version":"1.2.0"`, `"version":"01.2.0"`},
		{`"storage":false,`, ""}, {`"storage":false`, `"storage":null`},
		{`["api.example.org"]`, `["host.-name"]`}, {`["api.example.org"]`, "null"},
		{`"Save notes"`, `"\u202eevil"`}, {`"Заметки"`, `"name\u001f"`}, {"Заметки", "\xff"},
		{`"prefixes"`, `"regex"`}, {`["Запиши"]`, `["Запиши"," запиши "]`},
		{`["Запиши"]`, `[]`}, {`["Запиши"]`, `["a"],"timeout_ms":0`},
		{`["Запиши"]`, `["a"],"timeout_ms":60001`}, {`["Запиши"]`, `["a"],"classifier_hint":""`},
		{`"default":"a"`, `"default":"c"`}, {`"default":false`, `"default":false,"options":[]`},
		{`"notes.sh"`, `"../run"`}, {`"notes.sh"`, `"Plugin.Json"`}, {`"linux-sh"`, `"darwin-sh"`},
		{`"size":18`, `"size":16777217`}, {`"id":"notes"`, `"id":"notes.now"`},
		{`"MIT"`, `"MIT","install":"evil"`}, {"MIT", strings.Repeat("A", 65536)},
	} {
		raw := strings.Replace(exampleManifest(), pair[0], pair[1], 1)
		if raw == exampleManifest() {
			t.Fatalf("missing test field %s", pair[0])
		}
		if _, err := ParseManifest([]byte(raw)); err == nil {
			t.Errorf("accepted replacement for %q", pair[0])
		}
	}
}

func TestVerifyArtifact(t *testing.T) {
	m, err := ParseManifest([]byte(exampleManifest()))
	if err != nil {
		t.Fatal(err)
	}
	f := m.Artifacts["linux-sh"]
	if err := f.Verify("linux-sh", strings.NewReader(exampleScript)); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{exampleScript + "!", exampleScript[:3], strings.Replace(exampleScript, "hi", "no", 1)} {
		if err := f.Verify("linux-sh", strings.NewReader(body)); err == nil {
			t.Error("accepted modified file")
		}
	}
	for _, script := range []string{"", "version https://git-lfs.github.com/spec/v1\n", "sh\x00", "sh\xff"} {
		if err := ValidateArtifact("linux-sh", strings.NewReader(script)); err == nil {
			t.Error("accepted invalid shell text")
		}
	}
	header := make([]byte, 64)
	copy(header, "\x7fELF\x02\x01\x01")
	header[16] = 2
	header[18] = 183
	if ValidateArtifact("linux-arm64", bytes.NewReader(header)) != nil || ValidateArtifact("linux-amd64", bytes.NewReader(header)) == nil {
		t.Error("expected only arm64 to match")
	}
}
