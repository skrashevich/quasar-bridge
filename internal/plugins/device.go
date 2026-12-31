package plugins

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime"
	"strings"
	"syscall"
)

// The firmware ABI need not match either the kernel or the Bridge executable.
type Device struct {
	Target    string `json:"target"`
	Model     string `json:"model"`
	GStreamer string `json:"gstreamer"`
	Audio     bool   `json:"audio"`
	Shell     bool   `json:"shell"`
	Memory    int64  `json:"memory"`
	Temporary int64  `json:"temporary"`
}

var modelName = regexp.MustCompile("^[a-z0-9][a-z0-9_-]{0,47}$")

func validTarget(target string) bool {
	arch, model, qualified := strings.Cut(target, "@")
	switch arch {
	case "linux-sh", "linux-arm64", "linux-armv7", "linux-amd64":
		return !qualified || modelName.MatchString(model)
	}
	return false
}

func CurrentDevice() Device {
	d := Device{Memory: -1, Temporary: -1}
	if runtime.GOOS == "linux" {
		d.Target = "linux-" + runtime.GOARCH
		if runtime.GOARCH == "arm" {
			d.Target = "linux-armv7"
		}
	}
	if fi, err := os.Stat("/bin/sh"); err == nil {
		d.Shell = fi.Mode().IsRegular() && fi.Mode().Perm()&0111 != 0
	}
	// Stock Station 2 firmware can report "Midi" in the device tree.
	host, _ := os.Hostname()
	if b, err := os.ReadFile("/etc/hostname"); err == nil {
		host = strings.TrimSpace(string(b))
	}
	d.Model = strings.ToLower(host)
	if d.Model == "yandex-station-gen2" {
		d.Model = "yandexstation_2"
	}
	if label, err := os.ReadFile("/data/fwlabel"); err == nil && strings.HasPrefix(strings.TrimSpace(string(label)), "AS09A_") {
		d.Model = "as09a"
	}
	if model := os.Getenv("QUASAR_DEVICE_MODEL"); model != "" {
		d.Model = model
	}
	if !modelName.MatchString(d.Model) {
		d.Model = ""
	}
	for _, name := range []string{"/system/vendor/quasar/libquasar_gstreamer.so", "/system/vendor/quasar/libs/libquasar_gstreamer.so"} {
		f, err := os.Open(name)
		if err != nil {
			continue
		}
		var hdr [5]byte
		_, err = io.ReadFull(f, hdr[:])
		f.Close()
		if err == nil && string(hdr[:4]) == "\x7fELF" {
			d.GStreamer = map[byte]string{1: "elf32", 2: "elf64"}[hdr[4]]
		}
		break
	}
	if _, err := os.Stat("/dev/snd"); err == nil {
		d.Audio = true
	}
	var fs syscall.Statfs_t
	if syscall.Statfs(os.TempDir(), &fs) == nil {
		d.Temporary = int64(fs.Bavail) * int64(fs.Bsize)
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		for line := range strings.SplitSeq(string(b), "\n") {
			var kb int64
			if _, err := fmt.Sscanf(line, "MemAvailable: %d kB", &kb); err == nil {
				d.Memory = kb * 1024
				break
			}
		}
	}
	return d
}

func (m Manifest) selectFor(d Device) (string, Artifact, error) {
	for _, arch := range []string{d.Target, "linux-sh"} {
		if arch == "" || arch == "linux-sh" && !d.Shell {
			continue
		}
		for _, target := range []string{arch + "@" + d.Model, arch} {
			a, ok := m.Artifacts[target]
			if !ok {
				continue
			}
			if a.Audio == "alsa" && !d.Audio || a.Audio == "station" && d.GStreamer == "" {
				continue
			}
			if a.GStreamer != "" && (d.GStreamer == "" || a.GStreamer != "any" && d.GStreamer != a.GStreamer) {
				continue
			}
			return target, a, nil
		}
	}
	return "", Artifact{}, errors.New("Нет совместимой сборки. Проверьте модель колонки, архитектуру и аудиосистему.")
}

func (a Artifact) checkResources(free int64) error {
	if a.Format == "" {
		if free >= 0 && free < a.Size+(2<<20) {
			return errors.New("Недостаточно свободного места.")
		}
		return nil
	}
	return a.checkDeviceResources(CurrentDevice(), free)
}

func (a Artifact) checkDeviceResources(d Device, free int64) error {
	disk := a.Size + (2 << 20)
	if a.Storage == "unpacked" {
		disk = a.UnpackedSize + (2 << 20)
	}
	if free < disk {
		return fmt.Errorf("Для установки нужно %.1f МиБ свободного места с учётом резерва.", float64(disk)/(1<<20))
	}
	return a.checkRuntime(d)
}

func (a Artifact) checkRuntime(d Device) error {
	memory := a.MinMemory
	if a.Storage == "compressed" {
		tmp := a.UnpackedSize + (2 << 20)
		if d.Temporary < tmp {
			return fmt.Errorf("Для распаковки нужно %.1f МиБ во временном каталоге.", float64(tmp)/(1<<20))
		}
		memory += tmp
	}
	if memory > 0 && d.Memory < memory && (d.Memory >= 0 || d.Target != "") {
		return fmt.Errorf("Для запуска нужно %.1f МиБ свободной оперативной памяти.", float64(memory)/(1<<20))
	}
	return nil
}
