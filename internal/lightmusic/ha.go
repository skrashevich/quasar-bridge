package lightmusic

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

type haState struct {
	Data struct {
		State      string `json:"state"`
		Attributes struct {
			Content string `json:"media_content_type"`
			Alice   string `json:"alice_state"`
		} `json:"attributes"`
	} `json:"data"`
}

func haMusicActive(s haState) bool {
	return s.Data.State == "playing" && s.Data.Attributes.Content == "music" && (s.Data.Attributes.Alice == "IDLE" || s.Data.Attributes.Alice == "NONE")
}
func mcpURL() (string, error) {
	if v := os.Getenv("QUASAR_HOME_MCP_URL"); v != "" {
		return v, nil
	}
	dir := os.Getenv("QUASAR_DATA_DIR")
	if dir == "" {
		dir = "/data/opt/quasar-bridge"
	}
	b, e := os.ReadFile(dir + "/runtime.env")
	if e != nil {
		return "", fmt.Errorf("HA connection settings unavailable")
	}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && strings.TrimPrefix(k, "export ") == "QUASAR_HOME_MCP_URL" {
			return strings.Trim(strings.TrimSpace(v), "\"'"), nil
		}
	}
	return "", fmt.Errorf("HA connection not configured")
}
func rpcHA(client *http.Client, url, session, method string, params any) (json.RawMessage, string, error) {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	r, e := http.NewRequest("POST", url, bytes.NewReader(body))
	if e != nil {
		return nil, "", fmt.Errorf("invalid HA endpoint")
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", "2025-03-26")
	if session != "" {
		r.Header.Set("Mcp-Session-Id", session)
	}
	resp, e := client.Do(r)
	if e != nil {
		return nil, "", fmt.Errorf("HA unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, "", fmt.Errorf("HA HTTP %d", resp.StatusCode)
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if e != nil {
		return nil, "", fmt.Errorf("HA response unavailable")
	}
	if !json.Valid(b) {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "data: ") {
				b = []byte(strings.TrimPrefix(line, "data: "))
				break
			}
		}
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if e = json.Unmarshal(b, &envelope); e != nil || len(envelope.Error) > 0 {
		return nil, "", fmt.Errorf("HA MCP response rejected")
	}
	return envelope.Result, resp.Header.Get("Mcp-Session-Id"), nil
}
func (g *musicGate) watchHA(ctx context.Context, cfg Config) {
	client := &http.Client{Timeout: 4 * time.Second}
	url := ""
	session := ""
	initialized := false
	lastError := ""
	for ctx.Err() == nil {
		active := false
		enabled := false
		var e error
		if url == "" {
			url, e = mcpURL()
		}
		if e == nil && !initialized {
			_, session, e = rpcHA(client, url, "", "initialize", map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "midi-wled", "version": "1"}})
			initialized = e == nil
		}
		if e == nil {
			var raw json.RawMessage
			raw, _, e = rpcHA(client, url, session, "tools/call", map[string]any{"name": "ha_eval_template", "arguments": map[string]any{"template": buildControlTemplate(cfg)}})
			if e == nil {
				var tool struct {
					Structured json.RawMessage `json:"structuredContent"`
					Content    []struct {
						Text string `json:"text"`
					} `json:"content"`
					IsError bool `json:"isError"`
				}
				e = json.Unmarshal(raw, &tool)
				if e == nil {
					data := tool.Structured
					if len(data) == 0 && len(tool.Content) > 0 {
						data = []byte(tool.Content[0].Text)
					}
					var control haControl
					control, e = decodeHAControl(data)
					if e == nil && !tool.IsError {
						active = control.Playing && (control.Alice == "IDLE" || control.Alice == "NONE")
						enabled = control.Enabled
						if cfg.Controls.Enabled == "" {
							enabled = control.Playing
						}
						if cfg.Controls.hasProfile() {
							p := control.Profile.normalized()
							g.profile.Store(&p)
						}
					} else {
						e = fmt.Errorf("HA controls unavailable")
					}
				}
			}
		}
		g.enabled.Store(enabled)
		g.mu.Lock()
		previous, known := g.music, g.known
		g.music = active
		g.known = true
		next := active && (g.alice == 0 || g.alice == 6)
		g.allowed.Store(next)
		g.mu.Unlock()
		if !known || previous != active {
			log.Printf("HA music: active=%t", active)
		}
		if e != nil {
			if e.Error() != lastError {
				log.Printf("HA gate: %s", e)
				lastError = e.Error()
			}
			initialized = false
			session = ""
		} else {
			lastError = ""
		}
		if !pause(ctx, 2*time.Second) {
			return
		}
	}
}
