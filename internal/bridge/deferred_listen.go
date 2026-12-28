package bridge

import (
	"context"
	"log/slog"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	directive "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/directives"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	"github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/push"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	deferred "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/streaming"
	endpoint "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/endpoint"
)

// Both the initial envelope and later streaming parts may ask the SDK
// to reopen the microphone. Preserve all text, directives and unknown fields.
func suppressCloudListen(e *server.TServerMessage_TEvent) bool {
	if v := e.GetAliceResponse().GetVoiceResponse(); v.GetShouldListen() {
		v.ShouldListen = false
		return true
	}
	if b := e.GetDeferredAliceResponse().GetBaseResponse(); b.GetShouldListen() {
		b.ShouldListen = false
		return true
	}
	return false
}

func invalidateAutoListen() *directive.TDirective {
	return &directive.TDirective{Type: "client_action", Name: "invalidate_auto_listen_directive",
		DirectiveType: endpoint.TCapability_InvalidateAutoListenDirectiveType, IsParallel: true,
		PayloadType: &directive.TDirective_PayloadRaw{PayloadRaw: []byte{}}}
}

func (n *Native) disarmListenLocked() {
	if n.stopListenAbort != nil {
		n.stopListenAbort()
		n.stopListenAbort = nil
	}
}

// A media action is known before IsLast: revoke within the existing stream,
// before the silent player closes. As with other delivered actions, don't
// allow this turn to be replayed as an informational question.
func (n *Native) revokeMediaListen(p *nativeRequest) error {
	n.mu.Lock()
	if n.listenTurn != p || n.stopListenAbort == nil {
		n.mu.Unlock()
		return nil
	}
	base := &deferred.TDeferedAliceResponseProto_TBaseResponse{Directives: []*directive.TDirective{invalidateAutoListen()}}
	if err := n.writeDeferredPart(p, base, "", false); err != nil {
		n.mu.Unlock()
		return err
	}
	n.disarmListenLocked()
	n.mu.Unlock()
	n.captureDelivered(p, "", false, true, true)
	return nil
}

// On abort IsLast may already have been sent while synthesis is still pending.
// Send an independent directive correlated to this input, not another partial.
// Hold mu through the send so a new turn cannot start between the owner check
// and revocation. The deadline bounds the write, not the device's microphone.
func (n *Native) abortListenLocked(p *nativeRequest) {
	if n.listenTurn != p || n.stopListenAbort == nil {
		return
	}
	n.disarmListenLocked()
	if n.ctx.Err() != nil {
		return
	}
	id := newID()
	ev := &server.TServerMessage_TEvent{Header: &header.TEventHeader{MessageId: id, RefMessageId: p.id},
		Event: &server.TServerMessage_TEvent_Push{Push: &push.TPush{PushIds: []string{id}, Directives: []*directive.TDirective{invalidateAutoListen()}}}}
	b, err := (wire.Frame{Server: &server.TServerMessage{Message: &server.TServerMessage_Event{Event: ev}}, Prefix: []byte("AAPI")}).Marshal()
	if err == nil {
		ctx, cancel := context.WithTimeout(n.ctx, time.Second)
		defer cancel()
		err = n.down(ctx, websocket.MessageBinary, b)
	}
	if err != nil {
		slog.Warn("native_listen_revoke_failed", "request", requestTag(p.id))
	}
}
