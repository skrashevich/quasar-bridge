package lightmusic

import (
	"fmt"
	"regexp"
)

type HAControls struct {
	Enabled     string `json:"enabled"`
	Brightness  string `json:"brightness"`
	Sensitivity string `json:"sensitivity"`
	Speed       string `json:"speed"`
	Effect      string `json:"effect"`
	Palette     string `json:"palette"`
}

func (c HAControls) hasProfile() bool {
	return c.Brightness != "" || c.Sensitivity != "" || c.Speed != "" || c.Effect != "" || c.Palette != ""
}
func (c HAControls) Validate() error {
	for name, value := range map[string]string{"enabled": c.Enabled, "brightness": c.Brightness, "sensitivity": c.Sensitivity, "speed": c.Speed, "effect": c.Effect, "palette": c.Palette} {
		if value == "" {
			continue
		}
		domain := "(input_number|number)"
		if name == "enabled" {
			domain = "(input_boolean|switch)"
		}
		if name == "effect" || name == "palette" {
			domain = "(input_select|select)"
		}
		if !regexp.MustCompile(`^` + domain + `\.[a-z0-9_]+$`).MatchString(value) {
			return fmt.Errorf("invalid lightmusic.controls.%s entity ID", name)
		}
	}

	return nil
}
