// A small, offline plugin with one list per installation. All paths are
// relative to the data directory assigned by Bridge.
package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const filename = "shopping.json"

func main() {
	if len(os.Args) != 2 {
		os.Exit(1)
	}
	reply, err := run(os.Args[1], os.Stdin, os.Getenv("QUASAR_PLUGIN_CONFIG"))
	if err != nil {
		os.Exit(1)
	}
	fmt.Println(reply)
}

func run(action string, input io.Reader, configPath string) (string, error) {
	var request struct {
		Version int    `json:"version"`
		Text    string `json:"text"`
	}
	if json.UnmarshalRead(input, &request) != nil || request.Version != 1 {
		return "", errors.New("invalid request")
	}

	var items []string
	data, err := os.ReadFile(filename)
	if err == nil {
		if json.Unmarshal(data, &items) != nil || items == nil || len(items) > 50 || !validItems(items) {
			return "", errors.New("invalid list, keeping original file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	if action == "list" {
		if len(items) == 0 {
			return "Список покупок пуст.", nil
		}
		var settings struct {
			Order string `json:"order"`
		}
		if configPath != "" {
			data, err := os.ReadFile(configPath)
			if err != nil {
				return "", err
			}
			if err := json.Unmarshal(data, &settings); err != nil {
				return "", err
			}
		}
		if settings.Order == "По алфавиту" {
			slices.SortFunc(items, func(a, b string) int { return strings.Compare(key(a), key(b)) })
		}
		return "Нужно купить " + strings.Join(items, ", ") + ".", nil
	}

	var prefixes []string
	switch action {
	case "add":
		prefixes = []string{"добавь в покупки", "в список покупок"}
	case "remove":
		prefixes = []string{"вычеркни из покупок", "убери из покупок"}
	default:
		return "", errors.New("unknown action")
	}
	name := itemName(request.Text, prefixes)
	if name == "" {
		return "Назовите одну покупку после команды.", nil
	}
	if !validItem(name) {
		return "Сократите название покупки до 60 символов.", nil
	}

	i := slices.IndexFunc(items, func(item string) bool { return key(item) == key(name) })
	if action == "add" {
		if i >= 0 {
			return "Уже в списке — " + items[i] + ".", nil
		}
		if len(items) >= 50 {
			return "В списке уже 50 покупок. Сначала вычеркните купленное.", nil
		}
		items = append(items, name)
		return "В списке — " + name + ".", save(items)
	}
	if i < 0 {
		return "Такой покупки в списке нет.", nil
	}
	removed := items[i]
	return "Вычёркиваю " + removed + ".", save(slices.Delete(items, i, i+1))
}

func itemName(text string, prefixes []string) string {
	fields := strings.Fields(text)
	for _, p := range prefixes {
		// Strip only a whole, known command. Keep the item's original spelling.
		n := len(strings.Fields(p))
		if len(fields) > n && strings.EqualFold(strings.Join(fields[:n], " "), p) {
			return strings.Trim(strings.Join(fields[n:], " "), " .,!?«»")
		}
	}
	return ""
}

func key(s string) string {
	return strings.ReplaceAll(strings.ToLower(s), "ё", "е")
}

func validItem(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= 60 && !strings.ContainsFunc(s, unicode.IsControl)
}

func validItems(items []string) bool {
	return !slices.ContainsFunc(items, func(s string) bool { return !validItem(s) })
}

func save(items []string) error {
	data, err := json.Marshal(items)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(".", ".shopping-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filename)
}
