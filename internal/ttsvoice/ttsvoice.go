// Package ttsvoice lists the voices that the speaker's synthesizer accepts.
package ttsvoice

import "strings"

type Voice struct {
	ID   string
	Name string
}

// Each voice returned distinct, decodable Opus on repeated UniProxy
// TtsGenerate requests using <speaker voice="..."> with ru-RU.
// UniProxy answers any other voice with EventException.
var Catalog = []Voice{
	{ID: "alyss", Name: "Алисс"},
	{ID: "jane", Name: "Джейн"},
	{ID: "ermil", Name: "Ермил"},
	{ID: "zahar", Name: "Захар"},
	{ID: "kostya", Name: "Костя"},
	{ID: "oksana", Name: "Оксана"},
	{ID: "omazh", Name: "Омаж"},
}

// IDs returns the voice IDs from Catalog in order.
func IDs() []string {
	ids := make([]string, 0, len(Catalog))
	for _, v := range Catalog {
		ids = append(ids, v.ID)
	}
	return ids
}

// Known reports whether id names a voice from Catalog.
func Known(id string) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	for _, v := range Catalog {
		if v.ID == id {
			return true
		}
	}
	return false
}
