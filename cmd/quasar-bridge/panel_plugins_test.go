package main

import (
	bundled "github.com/skrashevich/quasar-bridge-plugins/plugins"

	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/assistant"
)

func TestStationWakeWords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if stationWakeWords(path) != nil {
		t.Fatal("missing detector should be optional")
	}
	for _, tc := range []struct {
		data   string
		active bool
	}{
		{`{"tag_alice_wakeword":true,"on_hit_url":"private","words":{"one":{"enabled":true},"two":{"enabled":true,"actions":["webhook"]},"three":{"actions":["alice"]}}}`, true},
		{`{"tag_alice_wakeword":false,"words":{"one":{"enabled":true,"actions":["alice"]}}}`, false},
		{`{"tag_alice_wakeword":true,"dry_run":true,"words":{"one":{"enabled":true}}}`, false},
	} {
		if err := os.WriteFile(path, []byte(tc.data), 0600); err != nil {
			t.Fatal(err)
		}
		words := stationWakeWords(path)
		if active, ok := words["one"]; !ok || active != tc.active || words["two"] || words["three"] || (tc.active && len(words) != 3) {
			t.Fatalf("word status: %v", words)
		}
	}
}

func TestPanelPlugins(t *testing.T) {
	t.Setenv("QUASAR_PLUGIN_CATALOG_URL", "")
	c := configurationFixture(t, `{"routing":{"default_route":"yandex","rules":[]}}`)
	c.plugins = newPluginPanel(c)
	var heard int
	c.approvals.speak = func(ctx context.Context, n int) error { heard = n; return nil }
	mux := http.NewServeMux()
	registerDiagnosticsAPI(mux, diagnosticControl{Configuration: c, Network: func() bool { return true }})
	type data = map[string]any
	var cookie *http.Cookie
	var csrf string
	req := func(path string, body data, status int) data {
		t.Helper()
		method := "GET"
		if body != nil {
			method = "POST"
		}
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		const origin = "http://127.0.0.1:2704"
		r := httptest.NewRequest(method, origin+pluginPrefix+"/"+path, bytes.NewReader(b))
		// A local-looking Host and forwarded address cannot give a remote peer local access.
		r.RemoteAddr = "203.0.113.10:20000"
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		r.Header.Set("X-Quasar-CSRF", csrf)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s got HTTP %d %s", path, w.Code, w.Body.String())
		}
		if cookie == nil && path == "installed" {
			cookie = w.Result().Cookies()[0]
		}
		var value data
		if err = json.Unmarshal(w.Body.Bytes(), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	inv := req("installed", nil, 200)
	req("resolve", data{"catalog_id": "bridge-hello"}, 403)
	csrf = inv["csrf_token"].(string)
	if csrf == "" || !cookie.HttpOnly || cookie.Path != pluginPrefix {
		t.Fatal("missing session protection")
	}
	req("resolve", data{"update_id": "missing"}, 400)
	req("resolve", data{"update_id": "bridge-hello", "repository": "acme/notes"}, 400)
	req("resolve", data{"update_id": "bridge-hello", "catalog_id": "bridge-hello"}, 400)
	src := req("resolve", data{"catalog_id": "bridge-hello"}, 200)
	edit := data{"operation": "install", "source_id": src["source_id"], "id": "bridge-hello", "settings": data{}, "generation": 0, "routing_revision": inv["routing_revision"], "bindings": []data{{"action": "hello", "prefixes": []string{"привет"}}}}
	// A direct GitHub install with the same name and even the same script
	// must not inherit the approval policy of the bundled catalog.
	session := c.plugins.sessions[csrf]
	session.source.Catalog = false
	external := req("plan", edit, 200)
	if external["confirmation"] != "voice" {
		t.Fatal("direct package accepted over LAN")
	}
	req("apply", data{"plan_id": external["plan_id"], "trust": true}, 403)
	req("challenge", data{"plan_id": external["plan_id"]}, 400)
	req("apply", data{"plan_id": external["plan_id"], "trust": true, "confirmation": "web"}, 400)
	if os.Geteuid() != 0 {
		r := httptest.NewRequest("POST", "http://127.0.0.1:2704"+pluginPrefix+"/apply", nil)
		r.RemoteAddr = "127.0.0.1:20000"
		if c.plugins.confirmation(r, session.plan) != "web" {
			t.Fatal("unprivileged local desktop required a speaker")
		}
		// A plan prepared locally still cannot be applied remotely.
		session.plan.Confirmation = "web"
		req("apply", data{"plan_id": external["plan_id"], "trust": true}, 403)
	}
	session.source.Catalog = true
	action := edit["bindings"].([]data)[0]
	action["wake_words"] = []string{"джарвис"}
	scoped := req("plan", edit, 200)
	for _, word := range []string{"джарвис", "другое", ""} {
		r := req("preview", data{"plan_id": scoped["plan_id"], "text": "Привет", "wake_word": word}, 200)
		if (r["command"] == "p.bridge-hello.hello") != (word == "джарвис") {
			t.Fatalf("preview %q: %v", word, r)
		}
	}
	delete(action, "wake_words")
	plan := req("plan", edit, 200)
	id := plan["plan_id"]
	if r := req("preview", data{"plan_id": id, "text": "Привет"}, 200); r["command"] != "p.bridge-hello.hello" {
		t.Fatal(r)
	}
	if c.engine.Decide(t.Context(), "Привет").Route == "command" {
		t.Fatal("unapproved handler available")
	}
	if plan["confirmation"] != "web" {
		t.Fatal("bundled plugin should not require a code")
	}
	web := data{"plan_id": id, "trust": true}
	req("apply", data{"plan_id": id}, 400)
	req("apply", data{"plan_id": id, "trust": true, "operation": "purge"}, 400)
	req("challenge", web, 400)
	oldCookie, oldCSRF := cookie, csrf
	cookie = nil
	csrf = req("installed", nil, 200)["csrf_token"].(string)
	req("apply", web, 410)
	cookie, csrf = oldCookie, oldCSRF
	req("cancel", data{"plan_id": id}, 200)
	req("apply", web, 410)
	web["plan_id"] = req("plan", edit, 200)["plan_id"]
	wait := func(job data, want string) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for {
			state := req("jobs/"+job["job_id"].(string), nil, 200)
			if state["status"] == want {
				return
			}
			if state["status"] != "running" || time.Now().After(deadline) {
				t.Fatal(state)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	job := req("apply", web, 202)
	wait(job, "done")
	if retry := req("apply", web, 200); retry["job_id"] != job["job_id"] {
		t.Fatal("duplicate job")
	}
	req("plan", edit, 409)
	if _, err := c.Apply(t.Context(), "reload"); err != nil {
		t.Fatal(err)
	}
	if c.engine.Decide(t.Context(), "Привет").Command != "p.bridge-hello.hello" {
		t.Fatal("reload dropped plugin")
	}
	list := req("installed", nil, 200)
	if list["generation"] != float64(1) || list["routing_revision"] == inv["routing_revision"] {
		t.Fatal("generation did not advance")
	}
	edit = data{"operation": "disable", "id": "bridge-hello", "generation": 1, "routing_revision": list["routing_revision"]}
	plan = req("plan", edit, 200)
	if plan["confirmation"] != "web" || heard != 0 {
		t.Fatal("bundled plugin used a voice challenge")
	}
	// A separate editor changes the base rule while the plan awaits approval.
	_, err := c.MutateRouting(t.Context(), assistant.RoutingMutation{Action: "upsert", Rule: []byte(`{"name":"manual","route":"yandex","match":{"contains_any":["тест"]}}`), ExpectedRevision: list["routing_revision"].(string)})
	if err != nil {
		t.Fatal(err)
	}
	job = req("apply", data{"plan_id": plan["plan_id"]}, 202)
	wait(job, "failed")
	if c.engine.Decide(t.Context(), "Привет").Route != "command" {
		t.Fatal("stale plan applied")
	}
	if b, err := os.ReadFile(c.path); err != nil || bytes.Contains(b, []byte("bridge-hello")) {
		t.Fatal("managed command leaked to base config")
	}

	// Simulate an installation from GitHub with a lookalike owner and name.
	pkg := &c.plugins.store.State().Installed[0].Package
	pkg.Catalog = false
	pkg.Pin.RepositoryID = 123
	edit["routing_revision"] = req("installed", nil, 200)["routing_revision"]
	plan = req("plan", edit, 200)
	if plan["confirmation"] != "voice" {
		t.Fatal("untrusted installation accepted over the network")
	}
	id = plan["plan_id"]
	req("apply", data{"plan_id": id, "trust": true}, 403)
	req("challenge", data{"plan_id": id, "local": true}, 400)
	ticket := req("challenge", data{"plan_id": id}, 200)
	if heard < 100 || ticket["code"] != nil {
		t.Fatal("bad audio challenge")
	}
	confirm := data{"challenge_id": ticket["challenge_id"], "code": strconv.Itoa(heard)}
	cookie = nil
	csrf = req("installed", nil, 200)["csrf_token"].(string)
	req("confirm", confirm, 410)
	cookie, csrf = oldCookie, oldCSRF
	confirm["operation"] = "purge"
	req("confirm", confirm, 400)
	delete(confirm, "operation")
	req("confirm", data{"challenge_id": ticket["challenge_id"], "code": "000"}, 422)
	job = req("confirm", confirm, 202)
	wait(job, "done")
	if retry := req("confirm", confirm, 200); retry["job_id"] != job["job_id"] {
		t.Fatal("duplicate job")
	}
	if c.engine.Decide(t.Context(), "Привет").Route == "command" {
		t.Fatal("confirmed disable did not take effect")
	}

	// Even a byte-for-byte copy of a bundled script requires approval when
	// selected from files. It can be uploaded only once, by this session.
	raw, err := bundled.Scripts.ReadFile("examples/counter/plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	upload := func(id string, body []byte, want int) {
		t.Helper()
		const origin = "http://127.0.0.1:2704"
		r := httptest.NewRequest("POST", origin+pluginPrefix+"/upload", bytes.NewReader(body))
		r.RemoteAddr = "203.0.113.10:20000"
		r.AddCookie(cookie)
		r.Header.Set("Origin", origin)
		r.Header.Set("X-Quasar-CSRF", csrf)
		r.Header.Set("X-Quasar-Job", id)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("upload: %d %s", w.Code, w.Body.String())
		}
	}
	req("resolve", data{"manifest": string(raw), "catalog_id": "counter"}, 400)
	resolved := req("resolve", data{"manifest": string(raw)}, 200)
	artifact := resolved["source"].(data)["artifact"].(data)
	program, err := bundled.Scripts.ReadFile("examples/counter/" + artifact["file"].(string))
	if err != nil {
		t.Fatal(err)
	}
	startUpload := func() string {
		current := req("installed", nil, 200)
		filePlan := req("plan", data{"operation": "install", "source_id": resolved["source_id"], "id": "counter", "generation": current["generation"], "routing_revision": current["routing_revision"]}, 200)
		if filePlan["confirmation"] != "voice" {
			t.Fatal("unapproved file")
		}
		upload(filePlan["plan_id"].(string), program, 410)
		ch := req("challenge", data{"plan_id": filePlan["plan_id"], "trust": true}, 200)
		res := req("confirm", data{"challenge_id": ch["challenge_id"], "code": strconv.Itoa(heard)}, 202)
		if res["status"] != "upload" {
			t.Fatal(res)
		}
		return res["job_id"].(string)
	}
	bad := startUpload()
	upload(bad, program[1:], 200)
	wait(data{"job_id": bad}, "failed")
	good := startUpload()
	upload(bad, program, 410)
	upload(good, program, 200)
	wait(data{"job_id": good}, "done")
	upload(good, program, 410)
}
