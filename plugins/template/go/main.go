// One invocation, one JSON request, one plain-text response.
package main

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"
)

func main() {
	var request struct {
		Version int    `json:"version"`
		Text    string `json:"text"`
	}
	if len(os.Args) != 2 || os.Args[1] != "count" || json.UnmarshalRead(os.Stdin, &request) != nil || request.Version != 1 {
		os.Exit(1)
	}
	settings := struct {
		Characters bool `json:"characters"`
	}{}
	if path := os.Getenv("QUASAR_PLUGIN_CONFIG"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, &settings) != nil {
			os.Exit(1)
		}
	}
	if settings.Characters {
		fmt.Printf("Символов в запросе с пробелами — %d.\n", utf8.RuneCountInString(request.Text))
	} else {
		fmt.Printf("Слов в запросе — %d.\n", len(strings.Fields(request.Text)))
	}
}
