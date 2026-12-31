package plugins

import (
	"errors"
	"regexp"
	"slices"
)

const Yandex = "yandex"

// Ecosystems identify the speaker's assistant protocol, independently of
// the manufacturer, hardware model, CPU and available output drivers.
var ecosystemName = regexp.MustCompile("^[a-z][a-z0-9_-]{0,31}$")

func ValidEcosystem(id string) bool { return ecosystemName.MatchString(id) }

func validEcosystems(names []string) bool {
	if names == nil {
		return true
	}
	if len(names) == 0 || len(names) > 16 {
		return false
	}
	for i, id := range names {
		if !ValidEcosystem(id) || slices.Contains(names[:i], id) {
			return false
		}
	}
	return true
}

func (c *Catalog) supports(names []string) bool {
	return names == nil || slices.Contains(names, c.ecosystem)
}

// CheckCompatibility is also used for direct installs where there is no
// catalog card to filter. It never hides an existing install from management.
func (s *Store) CheckCompatibility(m Manifest) error {
	if !s.Catalog.supports(m.Ecosystems) {
		return errors.New("Плагин не поддерживает экосистему этой колонки. Проверьте platforms.ecosystem.")
	}
	return nil
}
