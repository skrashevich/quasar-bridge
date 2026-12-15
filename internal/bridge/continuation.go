package bridge

import (
	"context"

	eventsource "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/data/event_source"
)

// localContinuationKey marks a request that answers the local assistant's
// previous reply: the speaker kept listening on its own right after it spoke.
type localContinuationKey struct{}

// continuesLocalConversation reports whether a request started by event
// continues a conversation whose latest turn went to the local LLM.
// A wake word, a button or a remote starts a new turn that follows the
// usual routing; only the speaker's own follow-up listening continues.
func continuesLocalConversation(event eventsource.TEventSource_EEvent, lastRoute string) bool {
	if lastRoute != "llm" {
		return false
	}
	switch event {
	case eventsource.TEventSource_AutoListen, eventsource.TEventSource_Directive, eventsource.TEventSource_AutoDirective:
		return true
	}
	return false
}

func withLocalContinuation(ctx context.Context) context.Context {
	return context.WithValue(ctx, localContinuationKey{}, true)
}

func isLocalContinuation(ctx context.Context) bool {
	continues, _ := ctx.Value(localContinuationKey{}).(bool)
	return continues
}
