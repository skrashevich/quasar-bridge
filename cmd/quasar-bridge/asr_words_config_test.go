package main

import (
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

func TestASRLLMUseWordsConfig(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{{`{}`, false}, {`{"asr_llm_use_words":true}`, true}, {`{"asr_llm_use_words":false}`, false}} {
		cfg, err := readConfig(configFile(t, tc.raw))
		if err != nil || cfg.ASRLLMUseWords != tc.want {
			t.Fatalf("ASR words option = %v, error = %v", cfg.ASRLLMUseWords, err)
		}
	}
	if _, err := readConfig(configFile(t, `{"asr_llm_use_words":"true"}`)); err == nil {
		t.Fatal("string accepted as an ASR boolean")
	}
}

func TestASRLLMUseWordsEnvironmentAndRestart(t *testing.T) {
	t.Setenv("QUASAR_ASR_LLM_USE_WORDS", "true")
	initial, err := readConfig(configFile(t, `{"asr_llm_use_words":false}`))
	if err != nil || !initial.ASRLLMUseWords {
		t.Fatalf("environment did not enable original ASR words: %v", err)
	}
	t.Setenv("QUASAR_ASR_LLM_USE_WORDS", "false")
	next, err := readConfig(configFile(t, `{"asr_llm_use_words":true}`))
	if err != nil || next.ASRLLMUseWords {
		t.Fatalf("environment did not override JSON: %v", err)
	}
	if err := applyReload(next, initial, new(bridge.Engine)); err == nil || !strings.Contains(err.Error(), "restart required") {
		t.Fatalf("ASR words setting silently hot-reloaded: %v", err)
	}
	t.Setenv("QUASAR_ASR_LLM_USE_WORDS", "invalid")
	if _, err := readConfig(configFile(t, `{}`)); err == nil {
		t.Fatal("invalid ASR words environment boolean accepted")
	}
}
