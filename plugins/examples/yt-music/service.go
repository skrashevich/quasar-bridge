package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

type request struct {
	Method string `json:"method"`
	Text   string `json:"text"`
	Config struct {
		Port int    `json:"port"`
		Mode string `json:"player_mode"`
	} `json:"config"`
	Args struct {
		Query  string `json:"query"`
		Action string `json:"action"`
	} `json:"args"`
	Context struct {
		Prefix string `json:"prefix"`
	} `json:"context"`
}

type response struct {
	Status  map[string]any `json:"status"`
	Message string         `json:"message,omitempty"`
	Error   string         `json:"error,omitempty"`
	Result  any            `json:"result,omitempty"`
}

func serve(in io.Reader, out io.Writer) error {
	var p *panel
	defer func() {
		if p != nil {
			p.owned.stop()
		}
	}()
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		var req request
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			return err
		}
		res := response{Status: map[string]any{"state": "stopped"}}
		switch req.Method {
		case "stop":
			res.Message = "Управление YouTube Music отключено."
		case "start":
			if req.Config.Port < 1 || req.Config.Port > 65535 {
				res.Error = "Укажите порт плеера от 1 до 65535."
				break
			}
			if p == nil {
				p = localPanel(req.Config.Port)
			}
			if err := p.start(req.Config.Mode, req.Config.Port); err != nil {
				res.Error = err.Error()
				break
			}
			res.Status["state"] = "running"
			res.Message = "Управление YouTube Music включено."
		default:
			if p == nil {
				return errors.New("start required")
			}
			res = p.handle(req)
		}
		data, err := json.Marshal(res)
		if err != nil {
			return err
		}
		if _, err := out.Write(append(data, '\n')); err != nil {
			return err
		}
		if res.Status["state"] == "stopped" {
			return nil
		}
	}
	return sc.Err()
}

func (p *panel) handle(req request) response {
	res := response{Status: map[string]any{"state": "running", "connected": false}}
	if p.owned != nil {
		select {
		case <-p.owned.done:
			return response{Status: map[string]any{"state": "stopped"}, Error: "Встроенный плеер завершился. Запустите службу повторно."}
		default:
		}
	}
	method := req.Method
	switch method {
	case "status":
		ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
		defer cancel()
		p.last = state{}
		if _, err := p.current(ctx); err != nil {
			res.Status["player"] = "Нет связи"
			res.Message = failureText(err)
			return res
		}
		if p.login.Status == "waiting" {
			if _, err := p.send(ctx, command{Action: "auth-tv-status"}); err != nil {
				res.Error = "Не удалось проверить вход."
				return res
			}
		}
	case "login", "cancel-login", "logout":
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		action := map[string]string{"login": "auth-tv-start", "cancel-login": "auth-tv-cancel", "logout": "auth-logout"}[method]
		if _, err := p.send(ctx, command{Action: action}); err != nil {
			res.Error = "Плеер не смог выполнить запрос аккаунта. Проверьте интернет и повторите попытку."
			return res
		}
		if method != "login" {
			p.login = login{}
		}
		_, _ = p.current(ctx)
		method = "status"
	case "halt":
		method = "stop"
	case "media":
		switch req.Args.Action {
		case "pause", "resume", "stop", "previous", "next", "restart":
			method = req.Args.Action
		default:
			res.Error = "Неизвестная команда плеера."
			return res
		}
	}
	if method != "status" {
		query := req.Args.Query
		if method == "play" && query == "" && req.Context.Prefix != "" {
			words := strings.Fields(req.Text)
			n := len(strings.Fields(req.Context.Prefix))
			if len(words) > n {
				query = strings.Trim(strings.Join(words[n:], " "), " «»?!")
			}
		}
		msg, err := p.execute(method, req.Text, query)
		if err != nil {
			res.Error = "Неизвестное действие."
			return res
		}
		res.Message = msg
	}
	s := p.last
	res.Status["engine"] = "Внешний ytm-alice"
	if p.owned != nil {
		res.Status["engine"] = "Встроенный ytm-alice"
	}
	res.Status["account"] = "Без входа"
	if s.LoggedIn {
		res.Status["account"] = "Вход выполнен"
	}
	waiting := p.login.Status == "waiting" && p.login.Expires > time.Now().Unix()
	res.Status["logged_in"] = s.LoggedIn
	res.Status["waiting"] = waiting
	res.Status["can_login"] = !s.LoggedIn && !waiting
	if waiting {
		res.Status["code"] = p.login.Code
		res.Status["activation"] = p.login.URL
		res.Status["expires"] = p.login.Expires
		res.Status["account"] = "Подтвердите вход по коду"
	} else if p.login.Status == "failed" || p.login.Status == "waiting" {
		res.Status["account"] = "Не удалось войти. Запросите новый код."
	}
	res.Status["connected"] = s.active()
	res.Status["playback_state"] = s.Status
	res.Status["capabilities"] = []string{"pause", "resume", "stop", "previous", "next", "restart"}
	res.Status["player"] = map[string]string{"playing": "Воспроизведение", "buffering": "Загрузка", "paused": "Пауза", "stopped": "Остановлен"}[s.Status]
	if res.Status["player"] == "" {
		res.Status["player"] = "Нет активного трека"
	}
	if _, ok := s.current(); ok {
		res.Status["track"] = s.trackName()
		res.Status["position"] = fmt.Sprintf("%d из %d", s.Index+1, len(s.Queue))
		res.Status["up_next"] = s.upNext()
	}
	if method == "queue" {
		res.Result = map[string]any{"total": len(s.Queue), "up_next": s.upNext()}
	}
	return res
}

func (s state) upNext() string {
	if _, ok := s.current(); !ok {
		return ""
	}
	var tracks []string
	for end := min(len(s.Queue), s.Index+4); s.Index+1 < end; {
		s.Index++
		if name := s.trackName(); name != "" {
			tracks = append(tracks, name)
		}
	}
	return strings.Join(tracks, ", ")
}

func queueText(s state) string {
	if len(s.Queue) == 0 {
		return "Очередь пуста."
	}
	if next := s.upNext(); next != "" {
		return "Дальше в очереди — " + next + "."
	}
	return "В очереди больше нет треков."
}
