package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Queue mutations run on the stdio loop. Only the relay makes concurrent
// requests, using an immutable snapshot of its track.
type player struct {
	client                   *Client
	relay                    *Relay
	queue, original, results []Track
	index                    int
	state, repeat            string
	shuffle                  bool
	offset                   int64
	since                    time.Time
	failed                   map[string]bool
}

func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return ' '
		}
		return r
	}, s)
	words := []rune(strings.Join(strings.Fields(s), " "))
	return string(words[:min(100, len(words))])
}
func trackName(t Track) string {
	if artist := clean(t.Artist); artist != "" {
		return artist + " — " + clean(t.Title)
	}
	return clean(t.Title)
}

func (p *player) position() int64 {
	n := p.offset
	if p.state == "playing" {
		n += time.Since(p.since).Milliseconds()
	}
	if len(p.queue) == 0 {
		return 0
	}
	return min(max(n, 0), p.queue[p.index].DurationMS-1)
}

func (p *player) status() map[string]any {
	account := "Публичный доступ"
	if p.client.authorizedUser() {
		account = "Личный токен задан"
	}
	st := map[string]any{"state": "running", "connected": p.state != "stopped", "playback_state": p.state, "account": account, "api": p.client.mode,
		"repeat": p.repeat, "shuffle": p.shuffle, "capabilities": []string{"pause", "resume", "stop", "previous", "next", "restart", "repeat_one", "repeat_all", "repeat_off", "shuffle_on", "shuffle_off"}}
	if len(p.queue) > 0 {
		t := p.queue[p.index]
		st["track"] = trackName(t)
		st["position"] = fmt.Sprintf("%d из %d", p.index+1, len(p.queue))
		st["time"] = fmt.Sprintf("%s / %s", timestamp(p.position()), timestamp(t.DurationMS))
		if i := p.next(1, true); i >= 0 {
			st["up_next"] = trackName(p.queue[i])
		}
	}
	if len(p.results) > 0 {
		st["results"] = strings.Join(names(p.results, 0), " · ")
	}
	return st
}

func timestamp(ms int64) string { return fmt.Sprintf("%d:%02d", ms/60000, (ms/1000)%60) }
func names(tracks []Track, start int) []string {
	var out []string
	for i := start; i < min(len(tracks), start+5); i++ {
		out = append(out, fmt.Sprintf("%d. %s", i+1, trackName(tracks[i])))
	}
	return out
}

func failure(err error) string {
	switch {
	case errors.Is(err, ErrAuthorization):
		return "Для личной библиотеки укажите действующий токен в настройках SoundCloud."
	case errors.Is(err, ErrWebChallenge):
		return "SoundCloud просит подтвердить вход. Проверьте аккаунт в браузере."
	case errors.Is(err, ErrNoPlayableLikes):
		return "В избранном нет треков, доступных для полного воспроизведения."
	case errors.Is(err, ErrUnavailable):
		return "Нет доступного полного потока AAC в HLS. Попробуйте другой трек."
	case errors.Is(err, context.DeadlineExceeded):
		return "SoundCloud не ответил вовремя."
	}
	return "Не удалось выполнить запрос к SoundCloud. Проверьте доступ к сервису и настройки подключения."
}

func (p *player) handle(ctx context.Context, req request) response {
	var res response
	if req.Player.Replaced {
		p.state = "stopped"
		p.offset = 0
	}
	if req.Player.Offset != nil && p.state != "stopped" {
		p.offset, p.since = *req.Player.Offset, time.Now()
	}
	var err error
	switch req.Method {
	case "status":
	case "playback.event":
		if !req.Player.Replaced && req.Player.Available {
			err = p.event(ctx, req, &res)
		}
	default:
		err = p.execute(ctx, req.command(), req.Player.Available, &res)
	}
	if err != nil {
		res.Message = failure(err)
	}
	res.Status = p.status()
	return res
}

func (p *player) execute(ctx context.Context, c providerCommand, available bool, res *response) error {
	const needPlayer = "Для воспроизведения нужна одна подключённая колонка с поддержкой управления треками."
	switch c.action {
	case "":
		res.Message = "Уточните команду. Например, «Саундклауд включи вечерний джаз»."
		return nil
	case "library":
		lists, err := p.client.Library(ctx, 10)
		if err != nil {
			return err
		}
		titles := make([]string, 0, len(lists))
		for _, l := range lists {
			titles = append(titles, clean(l.Title))
		}
		res.Result = titles
		res.Message = "В библиотеке нет плейлистов."
		if len(titles) > 0 {
			res.Message = "Ваши плейлисты SoundCloud — " + strings.Join(titles, ", ") + "."
		}
		return nil
	case "select":
		if c.number <= 0 || c.number > len(p.results) {
			res.Message = "Сначала найдите треки и укажите номер из результатов."
			return nil
		}
		if !available {
			res.Message = needPlayer
			return nil
		}
		return p.begin(ctx, p.results, c.number-1, res)
	case "search", "resolve", "likes", "personal_playlist", "uploads", "related":
		if !c.find && !available {
			res.Message = needPlayer
			return nil
		}
		if c.action == "related" && len(p.queue) == 0 {
			res.Message = "Сначала включите трек в SoundCloud."
			return nil
		}
		if c.find {
			p.results = nil
		}
		tracks, err := p.fetch(ctx, c)
		if c.action == "personal_playlist" && errors.Is(err, ErrUnavailable) {
			res.Message = "В библиотеке нет такого плейлиста."
			return nil
		}
		if err != nil {
			return err
		}
		if len(tracks) == 0 {
			res.Message = "В SoundCloud ничего не найдено."
			return nil
		}
		if c.find {
			p.results = tracks[:min(5, len(tracks))]
			list := names(p.results, 0)
			res.Message = "Нашёл в SoundCloud. " + strings.Join(list, ". ") + ". Скажите «Саундклауд номер» и номер трека."
			res.Result = list
			return nil
		}
		return p.begin(ctx, tracks, 0, res)
	}
	if len(p.queue) == 0 || p.state == "stopped" {
		res.Message = "Сейчас SoundCloud ничего не воспроизводит."
		return nil
	}
	current := p.queue[p.index]
	switch c.action {
	case "what":
		res.Message = trackName(current) + ". SoundCloud."
		return nil
	case "queue":
		list := names(p.queue, p.index)
		res.Message = "Очередь SoundCloud. " + strings.Join(list, ". ") + "."
		res.Result = list
		return nil
	case "like", "unlike":
		if err := p.client.Like(ctx, current, c.action == "like"); err != nil {
			return err
		}
		res.Message = "Трек добавлен в избранное SoundCloud."
		if c.action == "unlike" {
			res.Message = "Трек удалён из избранного SoundCloud."
		}
		return nil
	case "repeat_one", "repeat_all", "repeat_off":
		p.repeat = strings.TrimPrefix(c.action, "repeat_")
		res.Message = map[string]string{"one": "Повторяю трек.", "all": "Повторяю очередь.", "off": "Повтор выключен."}[p.repeat]
		return nil
	case "shuffle_on", "shuffle_off":
		if c.action == "shuffle_on" && !p.shuffle {
			p.mix()
		} else if c.action == "shuffle_off" && p.shuffle {
			p.queue = slices.Clone(p.original)
			p.index = slices.IndexFunc(p.queue, func(t Track) bool { return t.URN == current.URN })
		}
		p.shuffle = c.action == "shuffle_on"
		res.Message = "Исходный порядок восстановлен."
		if p.shuffle {
			res.Message = "Оставшиеся треки перемешаны."
		}
		return nil
	}
	if !available {
		res.Message = needPlayer
		return nil
	}
	i, offset := p.index, int64(0)
	switch c.action {
	case "stop", "pause":
		p.offset, p.state = p.position(), "paused"
		if c.action == "stop" {
			p.state = "stopped"
			p.offset = 0
		}
		res.Playback = &playback{Command: c.action}
		res.Message = "На паузе."
		if c.action == "stop" {
			res.Message = "Воспроизведение остановлено."
		}
		return nil
	case "resume":
		if p.state != "paused" {
			res.Message = "Воспроизведение уже идёт."
			return nil
		}
		offset = p.offset
	case "seek":
		offset = c.offset
		if c.relative {
			offset += p.position()
		}
		offset = max(0, min(offset, current.DurationMS-1))
	case "next", "previous":
		step := 1
		if c.action == "previous" {
			step = -1
		}
		i = p.next(step, false)
		if i < 0 {
			res.Message = "Это крайний трек очереди SoundCloud."
			return nil
		}
		return p.play(ctx, i, 0, step, res)
	case "restart":
	default:
		return ErrUnavailable
	}
	return p.play(ctx, i, offset, 1, res)
}

func (p *player) fetch(ctx context.Context, c providerCommand) ([]Track, error) {
	n := p.client.cfg.QueueLimit
	if c.find {
		n = min(5, n)
	}
	switch c.action {
	case "likes":
		return p.client.Likes(ctx, n)
	case "uploads":
		return p.client.Uploaded(ctx, n)
	case "personal_playlist":
		return p.client.PersonalPlaylist(ctx, c.query, n)
	case "related":
		return p.client.Related(ctx, p.queue[p.index], n)
	case "resolve":
		return p.client.Resolve(ctx, c.query, n)
	}
	if c.query == "" {
		c.query = "music"
	}
	return p.client.Search(ctx, c.query, c.kind, n)
}

func (p *player) mix() {
	first := p.index + 1
	rand.Shuffle(len(p.queue)-first, func(i, j int) { p.queue[first+i], p.queue[first+j] = p.queue[first+j], p.queue[first+i] })
}

// Commit a replacement queue only after resolving a playable full stream.
func (p *player) begin(ctx context.Context, tracks []Track, index int, res *response) error {
	next := *p
	next.queue, next.original, next.failed, next.index = slices.Clone(tracks), tracks, make(map[string]bool), index
	if next.shuffle {
		next.mix()
	}
	if err := next.play(ctx, index, 0, 1, res); err != nil {
		return err
	}
	*p = next
	return nil
}
func (p *player) next(step int, terminal bool) int {
	if terminal && p.repeat == "one" && !p.failed[p.queue[p.index].URN] {
		return p.index
	}
	i := p.index
	for range len(p.queue) {
		i += step
		if i < 0 || i >= len(p.queue) {
			if p.repeat != "all" {
				return -1
			}
			i = (i + len(p.queue)) % len(p.queue)
		}
		if !p.failed[p.queue[i].URN] {
			return i
		}
	}
	return -1
}
func (p *player) play(ctx context.Context, index int, offset int64, step int, res *response) error {
	for range len(p.queue) {
		t := p.queue[index]
		err := ErrUnavailable
		var upstream string
		if t.DurationMS > 0 && t.DurationMS <= 24*60*60*1000 {
			upstream, err = p.client.Stream(ctx, t)
		}
		if errors.Is(err, ErrUnavailable) {
			p.failed[t.URN] = true
			q := *p
			q.index = index
			index, offset = q.next(step, false), 0
			if index < 0 {
				break
			}
			continue
		}
		if err != nil {
			return err
		}
		client := p.client
		var mu sync.Mutex
		media, err := p.relay.Register(t.ArtworkURL, func(ctx context.Context) (string, error) {
			mu.Lock()
			first := upstream
			upstream = ""
			mu.Unlock()
			if first != "" {
				return first, nil
			}
			return client.Stream(ctx, t)
		})
		if err != nil {
			return err
		}
		p.index, p.state, p.offset, p.since = index, "playing", offset, time.Now()
		res.Playback = &playback{URL: media.URL, Artwork: media.ArtworkURL, Title: clean(t.Title), Subtitle: clean(t.Artist), Duration: t.DurationMS, Offset: offset}
		res.Message = "Включаю " + trackName(t) + "."
		return nil
	}
	return ErrUnavailable
}

func (p *player) event(ctx context.Context, req request, res *response) error {
	if len(p.queue) == 0 || p.state != "playing" {
		return nil
	}
	track := p.queue[p.index]
	switch req.Event {
	case "started":
		p.since = time.Now()
		return nil
	case "stopped":
		// Station 2 can report EOF as stopped. Never use a wall-clock
		// estimate to infer completion from an interruption.
		if req.Player.Offset == nil || *req.Player.Offset < track.DurationMS-min(1000, track.DurationMS/10) || *req.Player.Offset > track.DurationMS+1000 {
			p.state = "stopped"
			return nil
		}
	case "failed":
		p.failed[track.URN] = true
	case "finished":
	default:
		return nil
	}
	p.state = "stopped"
	if i := p.next(1, true); i >= 0 {
		return p.play(ctx, i, 0, 1, res)
	}
	return nil
}
