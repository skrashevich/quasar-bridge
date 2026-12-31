package bridge

import (
	"time"

	device "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/common/device_state"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	"google.golang.org/protobuf/proto"

	"github.com/skrashevich/quasar-bridge/internal/sound"
)

func decodeDeviceState(req *request.TAliceRequestProto) *device.TDeviceState {
	r := req.GetRequest()
	state := r.GetDeviceState()
	if state == nil {
		raw := r.GetDeviceStateRaw()
		if len(raw) == 0 || len(raw) > 1<<20 {
			return nil
		}
		state = new(device.TDeviceState)
		if proto.Unmarshal(raw, state) != nil {
			return nil
		}
	}
	return state
}

func nativePlaybackState(req *request.TAliceRequestProto) sound.PlaybackState {
	return nativePlaybackStateFrom(decodeDeviceState(req))
}

func nativePlaybackStateFrom(state *device.TDeviceState) sound.PlaybackState {
	if state == nil {
		return sound.PlaybackState{}
	}
	p := state.GetAudioPlayer()
	return sound.PlaybackState{Present: true, OffsetKnown: p != nil && p.OffsetMs != nil, StreamID: p.GetCurrentlyPlaying().GetStreamId(), OffsetMS: max(0, int64(p.GetOffsetMs())), PlayerState: p.GetPlayerState().String()}
}

// nativeMusicPlaying detects active or just-ducked/paused music across AudioPlayer,
// legacy DeviceState.Music, and Bluetooth playback.
func nativeMusicPlaying(req *request.TAliceRequestProto) bool {
	return nativeMusicPlayingAt(req, time.Now())
}

func nativeMusicPlayingAt(req *request.TAliceRequestProto, now time.Time) bool {
	return nativeMusicPlayingFrom(decodeDeviceState(req), now)
}

func nativeMusicPlayingFrom(state *device.TDeviceState, now time.Time) bool {
	if state == nil {
		return false
	}
	if p := state.GetAudioPlayer(); p != nil {
		switch p.GetPlayerState() {
		case device.TDeviceState_TAudioPlayer_Playing, device.TDeviceState_TAudioPlayer_Buffering:
			return true
		case device.TDeviceState_TAudioPlayer_Paused:
			lastPlay := p.GetLastPlayTimestamp()
			lastStop := p.GetLastStopTimestamp()
			if lastPlay > 0 && lastPlay > lastStop {
				playTime := deviceTimestampToTime(lastPlay)
				if delta := now.Sub(playTime); delta >= -2*time.Second && delta <= 5*time.Second {
					return true
				}
			}
		}
	}
	if m := state.GetMusic(); m != nil && m.GetCurrentlyPlaying() != nil && !m.GetPlayer().GetPause() {
		return true
	}
	if bt := state.GetBluetooth(); bt != nil && bt.GetCurrentlyPlaying() != nil {
		return true
	}
	return false
}

func deviceTimestampToTime(ts float64) time.Time {
	if ts > 1e12 {
		return time.UnixMilli(int64(ts))
	}
	sec := int64(ts)
	nsec := int64((ts - float64(sec)) * 1e9)
	return time.Unix(sec, nsec)
}
