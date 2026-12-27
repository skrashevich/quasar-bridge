package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/assistant"
)

func TestPanelPlugins(t *testing.T) {
	t.Setenv("QUASAR_PLUGIN_CATALOG_KEY", "")
	t.Setenv("QUASAR_PLUGIN_CATALOG_URL", "")
	c := configurationFixture(t, `{"routing":{"default_route":"yandex","rules":[]}}`)
	c.plugins = newPluginPanel(c)
	var heard int
	c.approvals.speak = func(ctx context.Context, n int) error { heard = n; return nil }
	mux := http.NewServeMux()
	registerDiagnosticsAPI(mux, diagnosticControl{Configuration: c})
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
		r.RemoteAddr = "127.0.0.1:20000"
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
	plan := req("plan", edit, 200)
	id := plan["plan_id"]
	if r := req("preview", data{"plan_id": id, "text": "Привет"}, 200); r["command"] != "p.bridge-hello.hello" {
		t.Fatal(r)
	}
	if c.engine.Decide(t.Context(), "Привет").Route == "command" {
		t.Fatal("unapproved handler available")
	}
	req("challenge", data{"plan_id": id}, 400)
	ticket := req("challenge", data{"plan_id": id, "trust": true}, 200)
	if heard < 100 || ticket["code"] != nil {
		t.Fatal("bad audio challenge")
	}
	confirm := data{"challenge_id": ticket["challenge_id"], "code": strconv.Itoa(heard)}
	oldCookie, oldCSRF := cookie, csrf
	cookie = nil
	csrf = req("installed", nil, 200)["csrf_token"].(string)
	req("confirm", confirm, 410)
	cookie, csrf = oldCookie, oldCSRF
	confirm["operation"] = "purge"
	req("confirm", confirm, 400)
	delete(confirm, "operation")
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
	job := req("confirm", confirm, 202)
	wait(job, "done")
	if retry := req("confirm", confirm, 200); retry["job_id"] != job["job_id"] {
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
	id = req("plan", edit, 200)["plan_id"]
	ticket = req("challenge", data{"plan_id": id, "local": true}, 200)
	var local localPluginApproval
	raw, err := os.ReadFile(c.path + ".plugin-approval")
	if err != nil || json.Unmarshal(raw, &local) != nil || local.PlanID != id {
		t.Fatal("missing local approval")
	}
	// A separate editor changes the base rule while the plan awaits approval.
	_, err = c.MutateRouting(t.Context(), assistant.RoutingMutation{Action: "upsert", Rule: []byte(`{"name":"manual","route":"yandex","match":{"contains_any":["тест"]}}`), ExpectedRevision: list["routing_revision"].(string)})
	if err != nil {
		t.Fatal(err)
	}
	job = req("confirm", data{"challenge_id": ticket["challenge_id"], "code": strconv.Itoa(local.Code)}, 202)
	wait(job, "failed")
	if c.engine.Decide(t.Context(), "Привет").Route != "command" {
		t.Fatal("stale plan applied")
	}
	if b, err := os.ReadFile(c.path); err != nil || bytes.Contains(b, []byte("bridge-hello")) {
		t.Fatal("managed command leaked to base config")
	}
	if _, err := os.Stat(c.path + ".plugin-approval"); !os.IsNotExist(err) {
		t.Fatal("confirmation code left on disk")
	}
}
