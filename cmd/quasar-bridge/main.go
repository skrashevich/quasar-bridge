package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/skrashevich/quasar-bridge/internal/assistant"
	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/chatgpt"
	"github.com/skrashevich/quasar-bridge/internal/commandprompt"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/home"
	"github.com/skrashevich/quasar-bridge/internal/journal"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/plugins"
	"github.com/skrashevich/quasar-bridge/internal/update"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	"github.com/skrashevich/quasar-bridge/internal/yandex"
)

func main() {
	version := flag.Bool("v", false, "print version and exit")
	path := flag.String("config", "config.json", "configuration file")
	query := flag.String("query", "", "execute the selected handler for one text query with simulated speaker audio playback")
	check := flag.Bool("check-backends", false, "check LLM and configured Home Assistant connectivity")
	checkMCP := flag.Bool("check-mcp", false, "connect to configured MCP servers and list tools without executing them")
	route := flag.String("route", "", "explain a route without executing its handler")
	editPlugin := flag.String("plugin-edit", "", "apply a local plugin edit JSON with the server stopped and exit")
	migrate := flag.String("migrate-airplay", "", "installer: preserve previously used AirPlay from the matching release or a local package directory")
	validate := flag.Bool("check-config", false, "validate configuration without contacting backends")
	listModels := flag.Bool("list-models", false, "list available LLM models as ID and quoted label (tab-separated); no model selection required")
	probeEffort := flag.Bool("probe-reasoning", false, "compare reasoning modes with synthetic requests, save per-model timing profiles and exit")
	probeCompat := flag.Bool("probe-llm-compat", false, "probe Chat Completions parameter compatibility and print a JSON override object without changing configuration")
	chatGPTAuth := flag.String("chatgpt-auth", "", "manage ChatGPT subscription: login, status, logout or models")
	chatGPTListen := flag.String("chatgpt-login-listen", "127.0.0.1:1455", "loopback address for ChatGPT browser sign-in (use SSH forwarding on a speaker)")
	speakerAction := flag.String("speaker-endpoint", "", "apply or rollback the on-device loopback endpoint (requires writable firmware)")
	speakerConfig := flag.String("speaker-config", "/system/vendor/quasar/quasar.cfg", "firmware configuration path")
	speakerBackup := flag.String("speaker-backup", "/data/opt/quasar-bridge/endpoint-backup.json", "persistent endpoint backup")
	speakerURL := flag.String("speaker-url", "ws://127.0.0.1:8443/uni.ws", "on-device bridge URL")
	flag.Parse()
	if *version {
		fmt.Println(update.Version)
		return
	}
	if *speakerAction != "" {
		if err := setSpeakerEndpoint(*speakerConfig, *speakerBackup, *speakerURL, *speakerAction); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("Speaker endpoint updated; restart the voice service to apply")
		return
	}
	diagnosticLogs := newDiagnosticLog(1 << 20)
	logger := slog.New(slog.NewJSONHandler(io.MultiWriter(os.Stderr, diagnosticLogs), nil))
	slog.SetDefault(logger)
	slog.Info("quasar-bridge starting", "version", update.Version)
	cfg, err := readConfigForCommand(*path, *listModels || *chatGPTAuth != "")
	if err != nil {
		slog.Error("configuration rejected", "error", err)
		os.Exit(1)
	}

	diagnostics := 0
	if *query != "" {
		diagnostics++
	}
	if *route != "" {
		diagnostics++
	}
	if *check {
		diagnostics++
	}
	if *checkMCP {
		diagnostics++
	}
	if *migrate != "" {
		diagnostics++
	}
	if *validate {
		diagnostics++
	}
	if *chatGPTAuth != "" {
		diagnostics++
	}
	if *listModels {
		diagnostics++
	}
	if *probeEffort {
		diagnostics++
	}
	if *probeCompat {
		diagnostics++
	}
	if *editPlugin != "" {
		diagnostics++
	}
	if diagnostics > 1 {
		slog.Error("diagnostic flags are mutually exclusive")
		os.Exit(2)
	}
	if *editPlugin != "" {
		if err := applyPluginFile(context.Background(), *path, cfg, *editPlugin); err != nil {
			slog.Error("plugin_edit_failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if *migrate != "" {
		c := &configurationControl{path: *path, active: cfg}
		if err := newPluginPanel(c).restoreAirPlay(context.Background(), *migrate); err != nil {
			slog.Error("airplay_migration_failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if *validate {
		fmt.Println("configuration is valid")
		return
	}
	if *checkMCP {
		ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
		defer cancel()
		status, err := assistant.CheckMCP(ctx, cfg.AssistantTools.MCPServers)
		data, _ := json.Marshal(status)
		fmt.Println(string(data))
		if err != nil {
			slog.Error("MCP check failed", "error", err)
			os.Exit(1)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *probeEffort {
		if err := compareReasoning(ctx, cfg, effortPath(*path)); err != nil {
			slog.Error("reasoning_comparison_failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if *probeCompat {
		ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
		defer cancel()
		parameters, err := newLLMClient(cfg, os.Getenv("QUASAR_LLM_API_KEY")).ProbeCompatibility(ctx, func(err error) {
			writeLLMProviderError(os.Stderr, err)
		})
		if err != nil {
			slog.Error("LLM compatibility check failed", "error", err)
			os.Exit(1)
		}
		if parameters == nil {
			parameters = map[string]any{}
		}
		data, err := json.Marshal(parameters, json.Deterministic(true))
		if err != nil {
			slog.Error("cannot encode LLM compatibility parameters")
			os.Exit(1)
		}
		fmt.Println(string(data))
		return
	}
	if *listModels {
		if err := writeLLMModels(ctx, newLLMClient(cfg, os.Getenv("QUASAR_LLM_API_KEY")), os.Stdout); err != nil {
			slog.Error("LLM model discovery failed", "error", err)
			writeLLMProviderError(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *chatGPTAuth != "" {
		if err := runChatGPTAuth(ctx, *chatGPTAuth, cfg.LLMChatGPTAuthFile, *chatGPTListen, os.Stdout); err != nil {
			slog.Error("ChatGPT authentication command failed", "error", err)
			os.Exit(1)
		}
		return
	}
	var clientCount, serverCount atomic.Int64
	subscriptions := new(bridge.SubscriptionMonitor)
	proxy := &bridge.Proxy{Subscriptions: subscriptions, Upstream: cfg.Upstream, Observer: func(direction string, kind websocket.MessageType, data []byte) {
		d := wire.ClientToServer
		var count int64
		if direction == "server" {
			d = wire.ServerToClient
			count = serverCount.Add(1)
		} else {
			count = clientCount.Add(1)
		}
		frame := wire.Decode(data, d)
		name := frame.Kind()
		if (name != "opaque" && name != "AsrResult") || count <= 8 || count%100 == 0 {
			attrs := []any{"direction", direction, "transport_type", int(kind), "event", name, "bytes", len(data), "count", count}
			if len(frame.Prefix) == 4 {
				attrs = append(attrs, "prefix_tag", string(frame.Prefix))
			}
			if frame.Client != nil {
				e := frame.Client.GetEvent()
				if req := e.GetTextInput(); req != nil {
					attrs = append(attrs, "wait_client_approval", req.GetRequest().GetUniproxyOptions().GetWaitClientApproval())
				}
				if req := e.GetVoiceInput(); req != nil {
					attrs = append(attrs, "wait_client_approval", req.GetRequest().GetUniproxyOptions().GetWaitClientApproval())
				}
			}
			if name == "opaque" && count <= 8 {
				attrs = append(attrs, "framing", wire.Probe(data, d))
			}
			if name == "opaque" && kind == websocket.MessageText {
				// Keys only: never emit request values, audio or authentication.
				var obj map[string]jsontext.Value
				if json.Unmarshal(data, &obj) == nil {
					var keys []string
					for key := range obj {
						if len(key) < 40 && !strings.ContainsAny(key, "\n\r") {
							keys = append(keys, key)
						}
					}
					attrs = append(attrs, "json_keys", keys)
				}
			}
			if name != "opaque" {
				// Zero denotes a frame larger than the entire detail buffer.
				attrs = append(attrs, "packet_id", diagnosticLogs.packets.add(data, d))
			}
			slog.Info("frame", attrs...)
		}
	}}
	logs := new(journal.Writer)
	lc := newLLMClient(cfg, os.Getenv("QUASAR_LLM_API_KEY"))
	lc.Efforts = llm.LoadEffortCache(effortPath(*path))
	engine := &bridge.Engine{PlatformOnly: !cfg.aliceEnabled(), AutoReasoning: cfg.LLMReasoningEffort == "auto", LLM: lc, Classifier: classifierClient(lc), SystemPrompt: cfg.LLMSystemPrompt, Dialogue: dialogue.New(cfg.DialogueContext), StripPrefixes: cfg.LLMStripPrefixes, TTSMarkup: cfg.LLMTTSMarkup}
	// Recovery is a direct command path, independent of assistant tool settings
	// and of the availability of either the classifier or the dialogue model.
	engine.Recovery = func(ctx context.Context, action string) (string, error) {
		if _, err := update.New(*path).Recover(ctx, action); err != nil {
			return "", err
		}
		if action == "observe" {
			return "Режим наблюдения сохранён. Перезапуск Bridge запланирован после этого ответа. После перезапуска запросы будут идти в Яндекс.", nil
		}
		return "Аварийный откат запланирован после этого ответа. После успешного восстановления подключения к Яндексу колонка перезагрузится.", nil
	}
	configuration := &configurationControl{path: *path, active: cfg, engine: engine, logs: logs}
	if cfg.aliceEnabled() {
		configuration.approvals.speak = func(ctx context.Context, n int) error { return commandprompt.Play(ctx, *speakerConfig, n) }
	}
	if cfg.LLMAPI == "chatgpt" {
		lc.SubscriptionModel = configuration.activeModel
	}
	yandexQuery := func(ctx context.Context, text string, dialog *queryDialog) (string, error) {
		if !cfg.aliceEnabled() {
			return "", errors.New("Alice platform disabled")
		}
		configuration.mu.Lock()
		timezone := configuration.active.AssistantTools.Timezone
		configuration.mu.Unlock()
		var client *yandex.Client
		if dialog != nil {
			client = dialog.yandex
		}
		if client == nil {
			var err error
			client, err = yandex.NewSpeaker(*speakerConfig, timezone)
			if err != nil {
				return "", err
			}
			if dialog != nil {
				dialog.yandex = client
			}
		}
		return client.Query(ctx, text)
	}
	configuration.restart = func(ctx context.Context) (any, error) { return update.New(*path).Restart(ctx) }
	engine.Configuration = cfg.AssistantTools.Enabled && cfg.AssistantTools.Configuration
	if cfg.Mode == "hybrid" {
		engine.Diagnostics = configuration.SetDiagnosticsNetworkAccess
	}
	configuration.plugins = newPluginPanel(configuration)
	if cfg.aliceEnabled() {
		configuration.plugins.speakers = subscriptions
	}
	if cfg.Mode == "hybrid" && diagnostics == 0 {
		configuration.plugins.store.SetPlatformEngine(engine, cfg.ListenAfterReply)
	}
	configuration.plugins.syncServices()
	engine.Services = configuration.plugins.store
	engine.Extensions = configuration.plugins.store
	cleanupServices := sync.OnceFunc(func() { stop(); configuration.plugins.store.CloseServices() })
	defer cleanupServices()
	airPlay, err := newAirPlayControl(ctx, cfg.AirPlay)
	if err != nil {
		slog.Error("AirPlay configuration rejected", "error", err)
		os.Exit(1)
	}
	if airPlay != nil {
		airPlay.receiver.(*airPlayProcess).store = configuration.plugins.store
	}
	var musicQueue *assistant.MusicQueue
	var hc *home.Controller
	if endpoint := os.Getenv("QUASAR_HOME_MCP_URL"); endpoint != "" {
		hc = &home.Controller{Tools: &home.MCP{URL: endpoint}, Planner: lc}
		engine.Home = hc
	}
	if cfg.AssistantTools.Enabled {
		source := func() journal.Config {
			c := logs.Config()
			if c.Path == "" {
				return cfg.ConversationLog
			}
			return c
		}
		reader := assistant.NewWebReader(cfg.AssistantTools)
		if cfg.aliceEnabled() && cfg.AssistantTools.PlaySound && cfg.AssistantTools.Web {
			base := musicBaseURL(cfg)
			if base == "" && *query != "" {
				// Query captures playback without opening a queue server.
				base = "https://query.invalid"
			}
			if base != "" {
				var err error
				musicQueue, err = assistant.NewMusicQueue(base, reader)
				if err != nil {
					slog.Error("music queue configuration rejected", "error", err)
					os.Exit(1)
				}
			} else {
				slog.Warn("music playback needs assistant_tools.music_base_url reachable by the speaker")
			}
		}
		var musicPlayback *assistant.MusicPlayback
		if musicQueue != nil {
			musicPlayback = assistant.NewMusicPlayback(musicQueue)
			engine.Playback = musicPlayback
		}
		tools := &assistant.Tools{Updater: update.New(*path), Configuration: configuration, Config: cfg.AssistantTools, JournalConfig: source, WebReader: reader, Playback: musicPlayback, TTSMarkup: cfg.LLMTTSMarkup}
		tools.Plugins = configuration.plugins.store
		engine.Music = tools
		agent := func(t *assistant.Tools) *assistant.Agent {
			return &assistant.Agent{Client: lc, Tools: t, SystemPrompt: cfg.AssistantTools.SystemPrompt, MaxRounds: cfg.AssistantTools.MaxRounds, MaxCalls: cfg.AssistantTools.MaxCalls}
		}
		engine.Assistant = agent(tools)
		external := &assistant.Tools{Config: cfg.AssistantTools, WebReader: reader, Plugins: plugins.PlatformTools{Store: configuration.plugins.store}}
		external.Config.Configuration, external.Config.History, external.Config.Updates, external.Config.PlaySound = false, false, false, false
		engine.PlatformAssistant = agent(external)
	}
	if err := engine.SetRouting(configuration.composite(cfg).Routing); err != nil {
		slog.Error("routing rejected", "error", err)
		os.Exit(1)
	}
	if *query != "" || *check || *route != "" {
		ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
		defer cancel()
		if *route != "" {
			data, _ := json.Marshal(engine.Decide(ctx, *route))
			fmt.Println(string(data))
			return
		}
		if *check {
			_, err := lc.Complete(ctx, []llm.Message{{Role: "user", Content: "Ответь одним словом: связь"}}, false)
			if err != nil {
				slog.Error("LLM check failed", "error", err)
				writeLLMProviderError(os.Stderr, err)
				os.Exit(1)
			}
			if hc == nil {
				fmt.Println("LLM: ok; Home Assistant: disabled")
				return
			}
			entities, err := hc.Entities(ctx)
			if err != nil {
				slog.Error("Home Assistant check failed", "error", err)
				os.Exit(1)
			}
			fmt.Printf("LLM: ok; Home Assistant: %d entities\n", len(entities))
			return
		}
		r, err := resolveQuery(ctx, engine, musicQueue, *query, func(ctx context.Context, text string) (string, error) { return yandexQuery(ctx, text, nil) })
		if err != nil {
			slog.Error("query failed", "route", r.Route, "error", err)
			os.Exit(1)
		}
		data, _ := json.Marshal(r)
		fmt.Println(string(data))
		return
	}
	if cfg.Mode == "hybrid" {
		configuration.plugins.store.EnableBackground()
	}
	// Also cover manual binary replacements. Packaged upgrades have already
	// migrated before stopping the old service. Never block readiness on GitHub.
	if airPlay != nil {
		go func() {
			if err := configuration.plugins.restoreAirPlay(ctx, "release"); err != nil && ctx.Err() == nil {
				slog.Warn("airplay_migration_failed", "error", err)
			}
		}()
	}
	if err := logs.Configure(cfg.ConversationLog); err != nil {
		slog.Error("conversation log rejected", "error", err)
		os.Exit(1)
	}
	defer logs.Close()
	proxy.Journal = logs
	if cfg.Mode == "hybrid" {
		if hc != nil && cfg.HomeWarmArea != "" {
			warmCtx, warmCancel := context.WithCancel(context.Background())
			defer warmCancel()
			go func() {
				for {
					ctx, cancel := context.WithTimeout(warmCtx, 90*time.Second)
					err := hc.Warm(ctx, cfg.HomeWarmArea)
					cancel()
					slog.Info("home_warm", "ready", err == nil)
					select {
					case <-warmCtx.Done():
						return
					case <-time.After(time.Minute):
					}
				}
			}()
		}

		proxy.Voice = configuration.plugins.store.VoicePolicy
		if voice, _ := proxy.Voice(); !voice.Offline() && cfg.LLMAPI == "chatgpt" && (cfg.LLMReasoningEffort == "auto" || cfg.Routing.Classifier.ReasoningEffort == "auto") {
			go func() {
				if _, err := lc.Models(ctx); err != nil && ctx.Err() == nil {
					slog.Warn("reasoning_catalog_unavailable")
				}
			}()
		}
		var warmConnection func(context.Context)
		if cfg.LLMConnectionWarmup && cfg.LLMAPI == "chatgpt" {
			warmConnection = chatGPTWarmup(lc.HTTP)
		}
		proxy.NewSession = func(ctx context.Context, up, down bridge.Sender) bridge.Session {
			n := bridge.NewNative(ctx, up, down, engine)
			n.GateText = false
			n.ShouldListen = cfg.ListenAfterReply
			n.StreamingTTS = cfg.StreamingTTS && (cfg.LLMAPI == "chatgpt" || cfg.LLMAPI == "responses")
			n.WarmToken = lc.WarmToken
			n.WarmConnection = warmConnection
			if cfg.LocalProgress.Enabled {
				n.ProgressAfter = time.Duration(cfg.LocalProgress.AfterMS) * time.Millisecond
				n.ProgressInterval = time.Duration(cfg.LocalProgress.IntervalMS) * time.Millisecond
			}

			return n
		}
	}
	mux := http.NewServeMux()
	if musicQueue != nil {
		mux.Handle("/music-stream/", musicQueue)
	}
	mcpConfigured := 0
	if cfg.Mode == "hybrid" && cfg.AssistantTools.Enabled {
		for _, server := range cfg.AssistantTools.MCPServers {
			if !server.Disabled {
				mcpConfigured++
			}
		}
	}
	startedAt := time.Now()
	var panel *diagnosticsListener
	status := func() map[string]any {
		state := engine.RoutingStatus()
		return map[string]any{"status": "ok", "ecosystem": cfg.ecosystem(), "alice_enabled": cfg.aliceEnabled(), "mode": cfg.Mode, "airplay": airPlayHealth(airPlay), "client_frames": clientCount.Load(), "server_frames": serverCount.Load(), "routing_revision": state.Revision, "routing_rules": state.ActiveRules, "routing_classifier_enabled": state.ClassifierEnabled, "routing_default_route": state.DefaultRoute, "conversation_log_enabled": logs.Enabled(), "conversation_log_failures": logs.Failures(), "assistant_tools_enabled": cfg.AssistantTools.Enabled, "dialogue_context_enabled": cfg.DialogueContext.Enabled && cfg.Mode == "hybrid", "home_assistant_enabled": hc != nil && cfg.Mode == "hybrid", "mcp_servers_configured": mcpConfigured, "music_playback_enabled": musicQueue != nil, "speaker_subscriptions": subscriptions.Snapshot()}
	}
	var localSpeaker bridge.SpeakerInfo
	if cfg.aliceEnabled() {
		localSpeaker = readSpeakerInfo(*speakerConfig, "/proc/cmdline")
	}
	panelStatus := func() map[string]any {
		result := status()
		speaker := localSpeaker
		if speaker == (bridge.SpeakerInfo{}) {
			speaker = subscriptions.Speaker()
		}
		result["speaker"] = speaker
		result["run"] = diagnosticLogs.run
		result["version"], result["llm_model"], result["llm_api"] = update.Version, configuration.activeModel(), cfg.LLMAPI
		result["uptime_seconds"] = int64(time.Since(startedAt).Seconds())
		result["diagnostics"] = map[string]any{"network_access": configuration.diagnosticsNetworkAccess(), "port": cfg.Diagnostics.Port, "address": panel.Address()}
		return result
	}
	panelControl := diagnosticControl{ChatGPT: &panelChatGPT{store: chatgpt.Store{Path: cfg.LLMChatGPTAuthFile, HTTP: chatGPTHTTPClient()}}, Configuration: configuration, Engine: engine, Logs: logs, MusicQueue: musicQueue, Status: panelStatus, AirPlay: airPlay, Network: configuration.diagnosticsNetworkAccess, QueryBusy: new(atomic.Bool), YandexQuery: yandexQuery, Dialogs: newQueryDialogs(time.Duration(cfg.DialogueContext.TTLSeconds) * time.Second)}
	registerPanel := func(m *http.ServeMux) {
		registerDiagnostics(m, diagnosticLogs, func() map[string]any { return airPlayHealth(airPlay) }, configuration.diagnosticsNetworkAccess)
		registerDiagnosticsAPI(m, panelControl)
	}
	registerPanel(mux)
	panelMux := http.NewServeMux()
	registerPanel(panelMux)
	panelMux.HandleFunc("GET /{$}", diagnosticsAccess(configuration.diagnosticsNetworkAccess, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/diagnostics/", http.StatusTemporaryRedirect)
	}))
	panel = newDiagnosticsListener(cfg.Diagnostics.Port, panelMux)
	configuration.applyDiagnostics = panel.SetNetworkAccess
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeDiagnosticJSON(w, http.StatusOK, status())
	})
	if cfg.aliceEnabled() {
		mux.Handle("/uni.ws", proxy)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(cfg.AllowedIPs) > 0 {
			ip, _, _ := net.SplitHostPort(r.RemoteAddr)
			allowed := false
			for _, candidate := range cfg.AllowedIPs {
				if ip == candidate {
					allowed = true
					break
				}
			}
			if !allowed {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
	server := &http.Server{Addr: cfg.Listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	listenersReady := make(chan struct{})
	reloads := make(chan os.Signal, 1)
	signal.Notify(reloads, syscall.SIGHUP)
	defer signal.Stop(reloads)
	go func() {
		select {
		case <-listenersReady:
		case <-ctx.Done():
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-reloads:
				if _, err := configuration.Apply(ctx, "reload"); err != nil {
					slog.Warn("routing_reload_rejected", "error", err)
					continue
				}
				state := engine.RoutingStatus()
				slog.Info("routing_reloaded", "revision", state.Revision, "active_rules", state.ActiveRules)
			}
		}
	}()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
		_ = panel.Shutdown(shutdownCtx)
	}()
	slog.Info("listening", "address", cfg.Listen, "mode", cfg.Mode, "routing_revision", engine.RoutingStatus().Revision)
	err = serveBridgeHTTPWithDiagnostics(server, cfg.TLSCert, cfg.TLSKey, cleanupServices, panel, cfg.Diagnostics.NetworkAccess, func() { close(listenersReady) })
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("listener failed")
		os.Exit(1)
	}
}

// Keep resource cleanup inside the serving call: main may exit after a listener
// failure, and os.Exit does not run main's deferred functions.
func serveBridgeHTTP(server *http.Server, cert, key string, cleanup func()) error {
	return serveBridgeHTTPWithDiagnostics(server, cert, key, cleanup, nil, false)
}

func serveBridgeHTTPWithDiagnostics(server *http.Server, cert, key string, cleanup func(), panel *diagnosticsListener, network bool, ready ...func()) error {
	defer cleanup()
	// Reserve the existing service's address first: the new optional panel must
	// never steal the primary port from an existing UniProxy installation.
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	defer listener.Close()
	if panel != nil {
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = panel.Shutdown(shutdownCtx)
		}()
		if err := panel.SetNetworkAccess(network); err != nil {
			slog.Error("diagnostics listener unavailable", "error", err)
		} else {
			slog.Info("diagnostics listening", "address", panel.Address(), "network_access", network)
		}
	}
	// Queued startup reloads must run only after the initial bindings have been
	// installed, so they cannot be overwritten by the original config snapshot.
	for _, notify := range ready {
		notify()
	}
	if cert != "" && key != "" {
		return server.ServeTLS(listener, cert, key)
	}
	return server.Serve(listener)
}
