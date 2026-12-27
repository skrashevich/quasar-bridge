// Adapted from Artem-Babich/quasar-bridge, internal/ytmusic/player.go
// (Apache-2.0, see NOTICE). The plugin handles explicit actions instead of
// owning the Bridge playback channel or calling the language model.
package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func main() {
	if len(os.Args) != 2 {
		os.Exit(1)
	}
	answer, err := run(os.Args[1], os.Stdin, os.Getenv("QUASAR_PLUGIN_CONFIG"))
	if err != nil {
		os.Exit(1)
	}
	fmt.Println(answer)
}

func run(action string, input io.Reader, config string) (string, error) {
	var request struct {
		Version int    `json:"version"`
		Text    string `json:"text"`
	}
	if json.UnmarshalRead(input, &request) != nil || request.Version != 1 {
		return "", errors.New("invalid input")
	}
	settings := struct {
		Port int `json:"port"`
	}{Port: 24721}
	if config != "" {
		data, err := os.ReadFile(config)
		if err != nil || json.Unmarshal(data, &settings) != nil {
			return "", errors.New("invalid settings")
		}
	}
	if settings.Port < 1 || settings.Port > 65535 {
		return "Укажите порт плеера от 1 до 65535.", nil
	}
	p := localPanel(settings.Port)
	timeout := 8 * time.Second
	cmd := command{Action: action}
	switch action {
	case "play":
		cmd.Query = searchText(request.Text)
		if cmd.Query == "" {
			return "Скажите «Ютуб включи» и название.", nil
		}
		if utf8.RuneCountInString(cmd.Query) > 500 {
			return "Сократите запрос до 500 символов.", nil
		}
		timeout = 40 * time.Second
	case "likes":
		cmd = command{Action: "play", Query: "мои лайки"}
		timeout = 40 * time.Second
	case "recommendations":
		timeout = 40 * time.Second
	case "restart":
		// The panel uses seek with no position to return to the beginning.
		cmd.Action = "seek"
	case "what", "pause", "stop", "next", "previous", "resume":
	default:
		return "", errors.New("unknown action")
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	switch action {
	case "what", "next", "previous", "resume", "restart":
		s, err := p.current(ctx)
		if err != nil {
			return failureText(err), nil
		}
		if action == "resume" {
			if len(s.Queue) == 0 {
				return "Нечего продолжать.", nil
			}
		} else if !s.active() {
			return "Сейчас ничего не играет.", nil
		}
		if action == "what" {
			name := s.trackName()
			if name == "" {
				return "Название неизвестно.", nil
			}
			if s.Status == "paused" {
				return "На паузе — " + name + ".", nil
			}
			return "Сейчас играет " + name + ".", nil
		}
	}
	s, err := p.send(ctx, cmd)
	if err != nil {
		return failureText(err), nil
	}
	if cmd.Action == "play" || cmd.Action == "recommendations" {
		if name := s.trackName(); name != "" {
			return "Включаю " + name + ".", nil
		}
		return "Включаю.", nil
	}
	return "Хорошо.", nil
}

// Protocol v1 passes the entire utterance, including the user's prefix.
// Keep punctuation inside the query and avoid guessing an unfamiliar prefix.
func searchText(text string) string {
	words := strings.Fields(text)
	if len(words) < 3 {
		return ""
	}
	name := strings.ToLower(strings.TrimSuffix(words[0], ","))
	verb := strings.ToLower(words[1])
	if (name != "ютуб" && name != "youtube") || (verb != "включи" && verb != "поставь") {
		return ""
	}
	return strings.Trim(strings.Join(words[2:], " "), " «»?!")
}

func (s state) trackName() string {
	t, ok := s.current()
	if !ok || strings.TrimSpace(t.Title) == "" {
		return ""
	}
	name := t.Title
	if t.Artists != "" {
		name = t.Artists + " — " + name
	}
	if utf8.RuneCountInString(name) > 300 || strings.ContainsFunc(name, unicode.IsControl) {
		return ""
	}
	return strings.TrimSpace(name)
}

func failureText(err error) string {
	const unavailable = "Плеер YouTube на устройстве с Bridge не отвечает."
	refused, ok := errors.AsType[*panelError](err)
	if !ok {
		return unavailable
	}
	message := strings.ToLower(refused.message)
	switch {
	case refused.status == 429 || strings.Contains(message, "(429)") || strings.Contains(message, "ограничил"):
		return "YouTube временно ограничил запросы. Попробуйте позже."
	case strings.Contains(message, "не найден"):
		return "Такую музыку на YouTube найти не удалось."
	case strings.Contains(message, "край очереди"):
		return "Достигнут край очереди."
	case strings.Contains(message, "подключи youtube") || strings.Contains(message, "вход в youtube"):
		return "Войдите в YouTube через панель плеера."
	case refused.status >= 500:
		return unavailable
	}
	return "Плеер YouTube отклонил команду."
}
