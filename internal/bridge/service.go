package bridge

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/skrashevich/quasar-bridge/internal/playback"
)

// Exact plugin commands ignore wake words and courtesy markers but reject
// negation, quoted commands and trailing requests.
func normalizePhrase(text string, aliases map[string][]string) string {
	text = strings.ToLower(strings.TrimSpace(text))
	text = strings.Trim(text, " ,.!?;:")
	text = strings.Join(strings.Fields(strings.ReplaceAll(text, ",", " ")), " ")
	text = strings.TrimPrefix(text, "алиса ")
	text = strings.TrimPrefix(text, "alice ")
	text = strings.TrimPrefix(text, "пожалуйста ")
	text = strings.TrimPrefix(text, "please ")
	text = strings.TrimSuffix(text, " пожалуйста")
	text = strings.TrimSuffix(text, " please")
	text = " " + text + " "
	for _, key := range slices.Sorted(maps.Keys(aliases)) {
		for _, alias := range aliases[key] {
			text = strings.ReplaceAll(text, " "+strings.ToLower(alias)+" ", " "+strings.ToLower(key)+" ")
		}
	}
	return strings.TrimSpace(text)
}

func mediaCommand(text string) string {
	if command := playback.Command(text); command != "" {
		return command
	}
	text = strings.ToLower(strings.Trim(text, " ,.!?"))
	text = strings.Join(strings.Fields(strings.ReplaceAll(text, ",", " ")), " ")
	text = strings.TrimPrefix(text, "алиса ")
	text = strings.TrimPrefix(text, "пожалуйста ")
	text = strings.TrimSuffix(text, " пожалуйста")
	switch text {
	case "громче", "погромче", "сделай громче", "прибавь громкость", "увеличь громкость":
		return "volume_up"
	case "тише", "потише", "сделай тише", "убавь громкость", "уменьши громкость":
		return "volume_down"
	default:
		return mediaVolumeCommand(text)
	}
}

func isVolumeAction(action string) bool {
	return action == "volume_up" || action == "volume_down" || strings.HasPrefix(action, "volume:")
}

func mediaVolumeCommand(text string) string {
	for _, prefix := range []string{"установи ", "поставь ", "сделай "} {
		text = strings.TrimPrefix(text, prefix)
	}
	value, ok := strings.CutPrefix(text, "громкость ")
	if !ok {
		return ""
	}
	value = strings.TrimPrefix(value, "на ")
	percent := false
	for _, suffix := range []string{" процентов", " процента", " процент", "%"} {
		if number, ok := strings.CutSuffix(value, suffix); ok {
			value = strings.TrimSpace(number)
			percent = true
			break
		}
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		words := map[string]int{"ноль": 0, "нуль": 0, "один": 1, "два": 2, "три": 3, "четыре": 4, "пять": 5, "шесть": 6, "семь": 7, "восемь": 8, "девять": 9, "десять": 10}
		var ok bool
		n, ok = words[value]
		if !ok {
			return ""
		}
	}
	if percent {
		if n < 0 || n > 100 {
			return ""
		}
	} else {
		if n < 0 || n > 10 {
			return ""
		}
		n *= 10
	}
	return "volume:" + strconv.Itoa(n)
}
