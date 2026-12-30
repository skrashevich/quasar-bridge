package plugins

import (
	"errors"
	"regexp"
	"slices"
)

// A binding is an administrator-chosen alias, never a device credential.
type PlatformGrant struct {
	Endpoints  []string `json:"endpoints"`
	Microphone bool     `json:"microphone,omitzero"`
	Native     bool     `json:"native,omitzero"`
}

var endpointID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

func (m Manifest) validatePlatform() error {
	p := m.Platform
	if p == nil {
		return nil
	}
	if m.Service != "stdio" || m.Media || m.Playback || m.Providers != nil || m.Events != nil || m.Context || m.STT != nil {
		return errors.New("platform requires a dedicated stdio service")
	}
	if !slices.Equal(p.Versions, []int{1}) || !slices.Contains([]string{"replacement", "backend-emulator", "native-proxy"}, p.Mode) || p.MaxDevices < 1 || p.MaxDevices > 8 || len(p.Models) == 0 || len(p.Models) > 32 {
		return errors.New("invalid platform versions, mode or device limits")
	}
	for i, name := range p.Models {
		if !modelName.MatchString(name) || slices.Contains(p.Models[:i], name) {
			return errors.New("invalid platform device model")
		}
	}
	has := func(c string) bool { return slices.Contains(p.Capabilities, c) }
	if !subset(p.Capabilities, []string{"input.text", "input.pcm", "input.barge_in", "output.stop", "output.text", "output.pcm", "output.pull", "native.forward", "dialogue.listen", "device.state", "player"}) ||
		!has("input.text") && !has("input.pcm") || !has("output.text") && !has("output.pcm") ||
		(has("output.pcm") || has("input.barge_in")) && !has("output.stop") ||
		has("native.forward") && p.Mode != "native-proxy" {
		return errors.New("invalid platform capabilities")
	}
	for _, a := range m.Actions {
		if a.Tool != "" || len(a.Prefixes) > 0 || a.ClassifierHint != "" || len(a.WakeWords) > 0 {
			return errors.New("platform actions are for service management only")
		}
	}
	return nil
}

func (s Snapshot) validatePlatformGrant() error {
	g, p := s.Platform, s.Package.Manifest.Platform
	if p != nil && len(s.Bindings) != 0 {
		return errors.New("Действия адаптера доступны только в панели.")
	}
	if g == nil {
		return nil
	}
	if p == nil || len(g.Endpoints) == 0 || len(g.Endpoints) > p.MaxDevices {
		return errors.New("Проверьте количество привязанных устройств адаптера.")
	}
	for i, id := range g.Endpoints {
		if !endpointID.MatchString(id) || slices.Contains(g.Endpoints[:i], id) {
			return errors.New("Укажите уникальные имена устройств длиной до 64 символов из латинских букв, цифр, точки, дефиса и подчёркивания.")
		}
	}
	if g.Microphone && !slices.Contains(p.Capabilities, "input.pcm") || !g.Microphone && !slices.Contains(p.Capabilities, "input.text") || g.Native && !slices.Contains(p.Capabilities, "native.forward") {
		return errors.New("Проверьте разрешения микрофона и штатного помощника.")
	}
	return nil
}
