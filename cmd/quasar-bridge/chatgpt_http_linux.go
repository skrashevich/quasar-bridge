package main

import (
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"syscall"
	"time"
)

// Some tunnel paths lose full-sized TCP segments during the TLS handshake.
// Limit only new ChatGPT sockets, before connect, without changing TLS or routes.
func chatGPTHTTPClient() *http.Client {
	raw := os.Getenv("QUASAR_CHATGPT_TCP_MSS")
	if raw == "" {
		return nil
	}
	mss, err := strconv.Atoi(raw)
	if err != nil || mss < 536 || mss > 1460 {
		slog.Warn("Ignoring QUASAR_CHATGPT_TCP_MSS outside 536..1460")
		return nil
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil
	}
	transport := base.Clone()
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	dialer.Control = func(_, _ string, conn syscall.RawConn) error {
		var setErr error
		if err := conn.Control(func(fd uintptr) {
			setErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_MAXSEG, mss)
		}); err != nil {
			return err
		}
		return setErr
	}
	transport.DialContext = dialer.DialContext
	return &http.Client{Transport: transport}
}
