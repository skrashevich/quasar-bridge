package main

import (
	"bytes"
	"encoding/json/v2"
	"strings"
	"testing"

	rpc "github.com/skrashevich/quasar-bridge/internal/airplayrpc"
)

func TestServiceRejectsInvalidFirstRequest(t *testing.T) {
	for _, line := range []string{`{"method":"status"}`, `{"method":"start"}`, `{"method":"start","config":{},"extra":1}`} {
		if err := serve(t.Context(), strings.NewReader(line), new(bytes.Buffer)); err == nil {
			t.Errorf("accepted %s", line)
		}
	}
}

func TestServiceReportsReceiverFailure(t *testing.T) {
	// Exercise the real station-airplay start path without using audio or opening a listener.
	req := rpc.Request{Method: "start", Config: &rpc.Config{DataDir: t.TempDir(), Aplay: "/nonexistent/airplay-test"}}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := serve(t.Context(), bytes.NewReader(raw), &out); err != nil {
		t.Fatal(err)
	}
	var res rpc.Response
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || res.Error == "" || res.Status.State != rpc.StateStopped {
		t.Fatalf("%v: %s", err, out.Bytes())
	}
}
