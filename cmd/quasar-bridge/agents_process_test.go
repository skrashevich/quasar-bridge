package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

type probe struct {
	mu            sync.Mutex
	authorization []string
	models        []string
}

// server answers a chat completion and records who asked and with which key.
func (p *probe) server(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		model := "unknown"
		for _, candidate := range []string{"main-model", "agent-model"} {
			if strings.Contains(string(body), `"`+candidate+`"`) {
				model = candidate
			}
		}
		p.mu.Lock()
		p.authorization = append(p.authorization, r.Header.Get("Authorization"))
		p.models = append(p.models, model)
		p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"связь"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(s.Close)
	return s
}

func TestCheckBackendsProbesEveryAgentWithItsOwnKey(t *testing.T) {
	if path := os.Getenv("QUASAR_CHECK_AGENTS_CONFIG"); path != "" {
		flag.CommandLine = flag.NewFlagSet("quasar-bridge", flag.ExitOnError)
		os.Args = []string{"quasar-bridge", "-config", path, "-check-backends"}
		main()
		return
	}
	var mainLLM, agent probe
	mainServer, agentServer := mainLLM.server(t), agent.server(t)
	path := configFile(t, fmt.Sprintf(`{"mode":"hybrid","llm_base_url":%q,"llm_model":"main-model","llm_agents":{"jarvis":{"base_url":%q,"model":"agent-model","api_key_env":"QUASAR_TEST_AGENT_KEY"}}}`, mainServer.URL+"/v1", agentServer.URL+"/v1"))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCheckBackendsProbesEveryAgentWithItsOwnKey$")
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "QUASAR_") {
			child.Env = append(child.Env, entry)
		}
	}
	child.Env = append(child.Env, "QUASAR_HOME_MCP_URL=", "QUASAR_LLM_API_KEY=main-key", "QUASAR_TEST_AGENT_KEY=agent-key", "QUASAR_CHECK_AGENTS_CONFIG="+path)
	output, err := child.CombinedOutput()
	if err != nil {
		t.Fatalf("check-backends failed: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "LLM agent jarvis: ok") {
		t.Fatalf("agent probe not reported:\n%s", output)
	}
	if len(mainLLM.models) != 1 || mainLLM.models[0] != "main-model" || mainLLM.authorization[0] != "Bearer main-key" {
		t.Fatalf("main LLM probe: %v %v", mainLLM.models, mainLLM.authorization)
	}
	if len(agent.models) != 1 || agent.models[0] != "agent-model" || agent.authorization[0] != "Bearer agent-key" {
		t.Fatalf("agent probe: %v %v", agent.models, agent.authorization)
	}
}
