package whatsapp

import (
	"context"

	"github.com/maxghenis/openmessage/internal/bridge"
	"go.mau.fi/whatsmeow"
)

func (a *Adapter) CreatePoll(ctx context.Context, req bridge.PollCreateRequest) (bridge.SendResult, error) {
	if a == nil || a.host == nil {
		return bridge.SendResult{}, pollOffline()
	}
	return a.host.CreatePoll(ctx, req)
}

func (a *Adapter) VoteInPoll(ctx context.Context, req bridge.PollVoteRequest) (bridge.SendResult, error) {
	if a == nil || a.host == nil {
		return bridge.SendResult{}, pollOffline()
	}
	return a.host.VoteInPoll(ctx, req)
}

func pollOffline() error {
	return bridge.OpError{Class: bridge.FailureTransient, Operation: "WhatsApp poll", Dispatch: bridge.DispatchNotCalled, Cause: whatsmeow.ErrNotConnected}
}

var _ bridge.PollSender = (*Adapter)(nil)
