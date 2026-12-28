package main

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestAccountPanel(t *testing.T) {
	var checks int
	p := fakePanel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/state" {
			fmt.Fprintf(w, `{"state":{"status":"stopped","logged_in":%t}}`, checks >= 2)
			return
		}
		var cmd command
		if err := json.UnmarshalRead(r.Body, &cmd); err != nil {
			t.Error(err)
			return
		}
		switch cmd.Action {
		case "auth-tv-start":
			fmt.Fprintf(w, `{"tv_login":{"status":"waiting","user_code":"ABCD-EFGH","verification_url":"https://www.youtube.com/activate","expires_at":%d}}`, time.Now().Unix()+300)
		case "auth-tv-status":
			checks++
			fmt.Fprint(w, `{"tv_login":{"status":"done"}}`)
		case "auth-logout":
			checks = 0
			fmt.Fprint(w, `{"auth":{}}`)
		case "auth-tv-cancel":
			fmt.Fprint(w, `{"tv_login":{"status":"idle"}}`)
		default:
			t.Error(cmd.Action)
		}
	})
	if err := p.start("Автоматически", 1234); err != nil || p.owned != nil {
		t.Fatal("must reuse external player", err)
	}
	if p.start("Встроенный", 1234) == nil {
		t.Fatal("started duplicate")
	}
	call := func(method string) map[string]any {
		res := p.handle(request{Method: method})
		if res.Error != "" {
			t.Fatal(res.Error)
		}
		return res.Status
	}
	if s := call("login"); s["code"] != "ABCD-EFGH" || s["waiting"] != true || s["can_login"] != false {
		t.Fatal(s)
	}
	if s := call("cancel-login"); s["code"] != nil || s["can_login"] != true {
		t.Fatal(s)
	}
	call("login")
	if s := call("status"); s["code"] != nil || s["activation"] != nil {
		t.Fatal(s)
	}
	checks = 2
	if s := call("status"); s["logged_in"] != true || s["can_login"] != false {
		t.Fatal(s)
	}
	if s := call("logout"); s["logged_in"] != false {
		t.Fatal(s)
	}
}
