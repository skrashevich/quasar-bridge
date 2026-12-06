//go:build linux && (arm64 || amd64)

package lightmusic

import (
	"context"
	"encoding/binary"
	"fmt"
	"golang.org/x/sys/unix"
	"os"
	"strconv"
	"strings"
	"time"
)

// Read-only view of ALSA dmix's signed 32-bit sum ring. No mixer controls,
// semaphore operations, or writes to the audio engine are performed.
type mixerReader struct {
	ctx     context.Context
	id      int
	data    []byte
	tick    *time.Ticker
	checked time.Time
	changed time.Time
	hash    uint64
}

func (r *mixerReader) attach() error {
	b, e := os.ReadFile("/proc/sysvipc/shm")
	if e != nil {
		return e
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[0] != "1025" {
			continue
		}
		id, e := strconv.Atoi(f[1])
		if e != nil {
			return e
		}
		size, e := strconv.Atoi(f[3])
		if e != nil || size != 15360*4*4 {
			return fmt.Errorf("unsupported dmix ring size %s", f[3])
		}
		if len(r.data) != 0 && r.id == id {
			return nil
		}
		data, err := unix.SysvShmAttach(id, 0, unix.SHM_RDONLY)
		if err != nil {
			return err
		}
		if len(data) != size {
			_ = unix.SysvShmDetach(data)
			return fmt.Errorf("dmix mapping size changed")
		}
		if len(r.data) != 0 {
			_ = unix.SysvShmDetach(r.data)
		}
		r.data = data
		r.id = id
		r.changed = time.Now()
		return nil
	}
	return fmt.Errorf("dmix playback ring not available")
}
func newMixerReader(ctx context.Context) (*mixerReader, error) {
	r := &mixerReader{ctx: ctx}
	if e := r.attach(); e != nil {
		return nil, e
	}
	r.tick = time.NewTicker(20 * time.Millisecond)
	return r, nil
}
func (r *mixerReader) Close() error {
	r.tick.Stop()
	if len(r.data) != 0 {
		err := unix.SysvShmDetach(r.data)
		r.data = nil
		return err
	}
	return nil
}
func (r *mixerReader) Read(p []byte) (int, error) {
	if len(p) != 1920*8 {
		return 0, fmt.Errorf("unexpected analysis frame size")
	}
	select {
	case <-r.tick.C:
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	}
	if time.Since(r.checked) > time.Second {
		if e := r.attach(); e != nil {
			return 0, e
		}
		r.checked = time.Now()
	}
	b, e := os.ReadFile("/proc/asound/card0/pcm0p/sub0/status")
	if e != nil {
		return 0, e
	}
	ptr := uint64(0)
	running := false
	found := false
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) > 1 && f[0] == "state:" {
			running = f[1] == "RUNNING"
		}
		if len(f) > 1 && f[0] == "hw_ptr" {
			ptr, e = strconv.ParseUint(f[len(f)-1], 10, 64)
			if e != nil {
				return 0, e
			}
			found = true
		}
	}
	// The kernel can retain RUNNING after playback stops. Detect stale sum data
	// too, so stale music never continues to drive the LEDs indefinitely.
	hash := uint64(1469598103934665603)
	for i := 0; i < len(r.data); i += 64 {
		hash ^= uint64(binary.LittleEndian.Uint32(r.data[i:]))
		hash *= 1099511628211
	}
	if hash != r.hash {
		r.hash = hash
		r.changed = time.Now()
	}
	clear(p)
	if !running || !found || time.Since(r.changed) > 200*time.Millisecond {
		return len(p), nil
	}
	for i := 0; i < 1920; i++ {
		frame := int((ptr + uint64(i)) % 15360)
		for ch := 0; ch < 4; ch++ {
			v := int32(binary.LittleEndian.Uint32(r.data[(frame*4+ch)*4:]))
			if v > 32767 {
				v = 32767
			}
			if v < -32768 {
				v = -32768
			}
			binary.LittleEndian.PutUint16(p[(i*4+ch)*2:], uint16(int16(v)))
		}
	}
	return len(p), nil
}
