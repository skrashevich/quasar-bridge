package home

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"testing"
)

func TestLocalLightDispatch(t *testing.T) {
	const matched = `{"service_response":{"handled":true,"speech":"Готово."}}`
	cases := []struct {
		name, payload, answer string
		transportErr          error
		wantFallback, failed  bool
	}{
		{name: "matched", payload: matched, answer: "Готово."},
		{name: "matched without speech", payload: `{"service_response":{"handled":true,"speech":""}}`},
		{name: "unmatched", payload: `{"service_response":{"handled":false}}`, wantFallback: true},
		{name: "unknown outcome", payload: `{"service_response":null}`, failed: true},
		{name: "transport error", transportErr: context.DeadlineExceeded, failed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const phrase = "Включи свет в кабинете"
			fallback := errors.New("reached existing handler")
			calls := 0
			controller := Controller{LocalCommandService: "voice_normalizer.bridge_light", Tools: toolFunc(func(_ context.Context, name string, args map[string]any) (jsontext.Value, error) {
				calls++
				if tc.wantFallback && calls == 2 && name == "ha_get_skill_guide" {
					return nil, fallback
				}
				if calls != 1 || name != "ha_call_service" || args["domain"] != "voice_normalizer" ||
					args["service"] != "bridge_light" || args["return_response"] != true || args["wait"] != false {
					t.Fatalf("unexpected call %s %v", name, args)
				}
				if args["data"].(map[string]any)["text"] != phrase {
					t.Fatal("original phrase did not reach the normalizer")
				}
				return jsontext.Value(tc.payload), tc.transportErr
			})}
			answer, err := controller.Handle(t.Context(), phrase)
			switch {
			case tc.wantFallback:
				if !errors.Is(err, fallback) || calls != 2 {
					t.Fatalf("fallback: calls=%d, err=%v", calls, err)
				}
			case tc.failed:
				if err == nil || calls != 1 {
					t.Fatalf("unknown result: calls=%d, err=%v", calls, err)
				}
			default:
				if err != nil || answer != tc.answer || calls != 1 {
					t.Fatalf("answer=%q, calls=%d, err=%v", answer, calls, err)
				}
			}
		})
	}
}
