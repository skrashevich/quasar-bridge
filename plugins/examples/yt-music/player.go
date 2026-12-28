package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

type managedPlayer struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (m *managedPlayer) stop() {
	if m == nil {
		return
	}
	_ = m.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-m.done:
	case <-time.After(4 * time.Second):
		_ = m.cmd.Process.Kill()
		<-m.done
	}
}

func (p *panel) ready() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
	defer cancel()
	s, err := p.current(ctx)
	return err == nil && (s.Status == "stopped" || s.active())
}

func occupied(network, addr string) bool {
	c, err := net.DialTimeout(network, addr, 300*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func (p *panel) start(mode string, port int) error {
	if p.owned != nil {
		return nil
	}
	if p.ready() {
		if mode == "Встроенный" {
			return errors.New("Плеер уже запущен. Выберите внешний плеер или остановите его перед запуском встроенного.")
		}
		return nil
	}
	if mode == "Внешний" {
		return errors.New("Внешний ytm-alice недоступен. Проверьте порт и запуск плеера.")
	}
	if occupied("tcp", fmt.Sprintf("127.0.0.1:%d", port)) || occupied("unix", "/tmp/ytm-alice-run/control.sock") || occupied("tcp", "127.0.0.1:18883") {
		return errors.New("Порт занят или найден другой плеер. Проверьте порт внешнего ytm-alice.")
	}
	root, data := os.Getenv("QUASAR_PLUGIN_ROOT"), os.Getenv("QUASAR_PLUGIN_DATA")
	if !filepath.IsAbs(root) || !filepath.IsAbs(data) {
		return errors.New("Для запуска плеера нужен пакет YouTube Music.")
	}
	cmd := exec.Command(filepath.Join(root, "bin", "ytm-alice"), "serve")
	cmd.Env = append(os.Environ(), "YAM_ROOT="+root, "YTM_ALICE_DATA="+filepath.Join(data, "player"),
		"YTM_ALICE_WEB_ADDR="+p.origin[len("http://"):], "YTM_ALICE_CAST=0", "YTM_ALICE_VOICE=0", "GOMAXPROCS=1")
	if _, err := os.Stat("/system/vendor/quasar/ca-certificates.crt"); err == nil {
		cmd.Env = append(cmd.Env, "SSL_CERT_FILE=/system/vendor/quasar/ca-certificates.crt")
	}
	if err := cmd.Start(); err != nil {
		return errors.New("Не удалось запустить встроенный плеер. Проверьте совместимость сборки.")
	}
	m := &managedPlayer{cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(m.done) }()
	deadline := time.NewTimer(8 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case <-m.done:
			return errors.New("Встроенный плеер завершился при запуске. Проверьте свободное место и порты.")
		case <-deadline.C:
			m.stop()
			return errors.New("Встроенный плеер не ответил за 8 секунд.")
		case <-time.After(120 * time.Millisecond):
			if p.ready() {
				p.owned = m
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if p.last.Announce {
					_, _ = p.send(ctx, command{Action: "announce-off"})
				}
				return nil
			}
		}
	}
}
