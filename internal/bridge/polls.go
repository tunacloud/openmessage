package bridge

import (
	"context"
	"time"
)

// Poll describes the initial options of a text poll. A zero selection limit
// allows voters to select any number of available options.
type Poll struct {
	Question      string
	Options       []string
	MaxSelections int
	ClosesAtMS    int64
	ReadOnly      bool
}

// PollVoteEvent replaces one voter's full selection. An empty selection
// withdraws their vote. Option hashes retain the transport's opaque values.
type PollVoteEvent struct {
	RemoteConversationID string
	PollRemoteMessageID  string
	VoteRemoteMessageID  string
	Voter                IdentityRef
	OptionHashes         [][]byte
	OccurredAt           time.Time
}

type PollCreateRequest struct {
	ConversationID string
	Poll           Poll
}

type PollVoteRequest struct {
	ConversationID string
	PollMessageID  string
	PollAuthor     string
	PollIsOutgoing bool
	OptionNames    []string
}

type PollSender interface {
	CreatePoll(context.Context, PollCreateRequest) (SendResult, error)
	VoteInPoll(context.Context, PollVoteRequest) (SendResult, error)
}

type pollSenderView struct{ target PollSender }

func (v pollSenderView) CreatePoll(ctx context.Context, req PollCreateRequest) (SendResult, error) {
	return v.target.CreatePoll(ctx, req)
}

func (v pollSenderView) VoteInPoll(ctx context.Context, req PollVoteRequest) (SendResult, error) {
	return v.target.VoteInPoll(ctx, req)
}

func narrowPollSender(target PollSender) PollSender {
	if target == nil {
		return nil
	}
	return pollSenderView{target: target}
}
