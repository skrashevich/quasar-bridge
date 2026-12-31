package plugins

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
)

func TestManifestDialogue(t *testing.T) {
	for _, value := range []string{`"preserve"`, `"append"`, `"reset"`, `""`, `"APPEND"`, `"other"`, `null`, `false`, `[]`} {
		raw := strings.Replace(exampleManifest(), `"effect":`, `"dialogue":`+value+`,"effect":`, 1)
		m, err := ParseManifest([]byte(raw))
		var want dialogue.ActionMode
		if json.Unmarshal([]byte(value), &want) != nil || !want.Valid() {
			if err == nil {
				t.Errorf("accepted dialogue %s", value)
			}
		} else if err != nil || m.Actions["add"].Dialogue != want {
			t.Errorf("lost dialogue %s: %v", value, err)
		}
	}
}

func TestInstalledBeforeActionDialogue(t *testing.T) {
	s := testStore(t)
	src, err := s.Catalog.Resolve(t.Context(), "bridge-hello")
	if err != nil {
		t.Fatal(err)
	}
	pkg := Package{Catalog: true, Source: src}
	plan := examplePlan(t, s, pkg)
	stage, err := s.Stage(t.Context(), pkg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(plan, stage); err != nil {
		t.Fatal(err)
	}
	// Simulate an old registry missing the default for a preserved action.
	reg := s.State()
	actions := reg.Installed[0].Package.Manifest.Actions
	a := actions["hello"]
	a.Dialogue = ""
	actions["hello"] = a
	raw, err := json.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path("installed.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	reloaded := Open(filepath.Join(filepath.Dir(s.root), "config.json"))
	if reloaded.Problem != "" || len(reloaded.broken) != 0 || !reloaded.Catalog.IsBundled(reloaded.State().Installed[0].Package) {
		t.Fatal("bundled identity changed", reloaded.Problem, reloaded.broken)
	}
}

func TestActionDialogueGrantsAndRollback(t *testing.T) {
	const script = "#!/bin/sh\necho example\n"
	s := testStore(t)
	makePackage := func(version string, mode dialogue.ActionMode) Package {
		pkg := testPackage(t, version, script)
		a := pkg.Manifest.Actions["hello"]
		a.Dialogue = mode
		pkg.Manifest.Actions["hello"] = a
		raw, err := json.Marshal(pkg.Manifest)
		if err != nil {
			t.Fatal(err)
		}
		file, err := FilePackage(raw)
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	pkg := makePackage("1.1.0", dialogue.Append)
	id := pkg.Manifest.ID
	voice := []Binding{{Action: "hello", Prefixes: []string{"тест"}, ClassifierHint: "Выполни тест"}}
	edit := Edit{Operation: "install", ID: id, Bindings: voice}
	base := bridge.DefaultRoutingConfig()
	for _, invalid := range []Grants{
		{DialogueOverrides: map[string]dialogue.ActionMode{"unknown": dialogue.Append}},
		{DialogueOverrides: map[string]dialogue.ActionMode{"hello": "wrong"}},
		{DialogueOverrides: map[string]dialogue.ActionMode{"hello": ""}},
		{AppendActions: []string{"unknown"}},
		{AppendActions: []string{"hello", "hello"}},
		{AppendActions: []string{"hello"}, DialogueOverrides: map[string]dialogue.ActionMode{"hello": dialogue.Reset}},
	} {
		bad := edit
		bad.Grants = invalid
		if _, err := s.Plan(base, bad, pkg); err == nil {
			t.Fatalf("accepted %+v", invalid)
		}
	}
	item := serviceEdit(t, s, edit, pkg, script).Item
	if item.dialogueMode("hello") != dialogue.Preserve {
		t.Fatal("manifest granted its own permission")
	}
	edit.Operation = "configure"
	edit.AppendActions = []string{"hello"}
	edit.DialogueOverrides = map[string]dialogue.ActionMode{"bye": dialogue.Preserve}
	serviceEdit(t, s, edit, Package{}, "")
	s = Open(filepath.Join(filepath.Dir(s.root), "config.json"))
	cfg := s.Compose(base)
	if cmd := cfg.Commands[commandID(id, "hello")]; cmd.Plugin == nil || cmd.Plugin.Dialogue != dialogue.Append {
		t.Fatal("lost approval on reload")
	}

	// A classifier-selected command uses the same policy as a prefix match.
	ctx := dialogue.WithSpeaker(t.Context(), "speaker")
	e := bridge.Engine{LLM: classifier{}, Dialogue: dialogue.New(dialogue.DefaultConfig())}
	cfg.Classifier.Enabled = new(true)
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	if got, err := e.Resolve(ctx, "проверь вариант"); err != nil || got.Answer != "example" {
		t.Fatal(got, err)
	}
	if got := e.Dialogue.View(ctx).Messages; len(got) != 2 || got[1].Content != "example" {
		t.Fatal(got)
	}

	update := Edit{Operation: "update", ID: id, Bindings: voice}
	item = serviceEdit(t, s, update, makePackage("1.2.0", dialogue.Reset), script).Item
	if item.dialogueMode("hello") != dialogue.Reset {
		t.Fatal("lost new default")
	}
	rollback := serviceEdit(t, s, Edit{Operation: "rollback", ID: id}, Package{}, "").Item
	if rollback.dialogueMode("hello") != dialogue.Append || rollback.DialogueOverrides["bye"] != dialogue.Preserve {
		t.Fatal("lost dialogue settings on rollback")
	}
}

func TestMediaDialogueWithoutVoiceBinding(t *testing.T) {
	s := testStore(t)
	defer s.CloseServices()
	const script = receiverScript
	pkg := serviceFixture(t, "yt-music/plugin.base.json", script, nil)
	id := pkg.Manifest.ID
	ctx := t.Context()
	e := bridge.Engine{Services: s, Dialogue: dialogue.New(dialogue.DefaultConfig())}
	_, ticket := e.Dialogue.Begin(ctx)
	e.Dialogue.Commit(ctx, ticket, "question", "answer", false)
	for i, mode := range []dialogue.ActionMode{dialogue.Preserve, dialogue.Append, dialogue.Reset} {
		edit := Edit{Operation: "configure", ID: id, Bindings: []Binding{}}
		if i == 0 {
			edit.Operation = "install"
		}
		edit.DialogueOverrides = map[string]dialogue.ActionMode{"media": mode}
		if mode == dialogue.Append {
			edit.AppendActions = []string{"media"}
		}
		plan := serviceEdit(t, s, edit, pkg, script)
		e.PublishRouting(plan.Policy)
		if _, err := s.CallService(ctx, id, Request{Method: "start"}); err != nil {
			t.Fatal(err)
		}
		res, err := e.Resolve(ctx, "пауза")
		if err != nil || res.Route != "service_media" {
			t.Fatal(res, err)
		}
		got := e.Dialogue.View(ctx).Messages
		if len(got) != []int{2, 4, 0}[i] {
			t.Fatalf("mode %s: %v", mode, got)
		}
	}
}
