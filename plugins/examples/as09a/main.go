// AS09A is an experimental on-device backend plugin. The only Bridge API it
// imports is public. The test listener never contacts VK or reads vendor keys.
package main

import (
	"bufio"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

func main() {
	scanner := bufio.NewScanner(os.Stdin)
	var server *http.Server
	for scanner.Scan() {
		var request struct {
			Method string `json:"method"`
			Config struct {
				Token string `json:"token"`
				Port  int    `json:"port"`
			} `json:"config"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			return
		}
		switch request.Method {
		case "start":
			if server == nil {
				cfg := request.Config
				if len(cfg.Token) < 24 || cfg.Port < 1024 || cfg.Port > 65535 {
					fmt.Println(`{"status":{"state":"stopped"},"error":"Проверьте тестовый токен и порт."}`)
					return
				}
				conn, err := v1.Open()
				if err != nil {
					return
				}
				listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", cfg.Port))
				if err != nil {
					return
				}
				backend := newBackend(cfg.Token)
				server = &http.Server{Handler: backend, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 6 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
				// Acknowledge the ordinary service startup before negotiating the FD.
				fmt.Println(`{"status":{"state":"running"}}`)
				go func() {
					backend.run(conn, func() { go func() { _ = server.Serve(listener); os.Exit(1) }() })
					os.Exit(1)
				}()
				continue
			}
		case "status":
		case "stop":
			fmt.Println(`{"status":{"state":"stopped"}}`)
			return
		default:
			return
		}
		fmt.Println(`{"status":{"state":"running"}}`)
	}
}
