package bridge

import (
	"context"
	"crypto/sha256"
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

const SelfPollVoter = "self"

// PollTally counts one current selection per voter. It ignores unknown hashes
// and counts each option only once per voter even if it is repeated on the wire.
type PollTally struct {
	Counts     []int
	Selected   []bool
	VoterCount int
	indexes    map[string]int
}

func NewPollTally(options []string) PollTally {
	tally := PollTally{
		Counts: make([]int, len(options)), Selected: make([]bool, len(options)),
		indexes: make(map[string]int, len(options)),
	}
	for index, option := range options {
		hash := sha256.Sum256([]byte(option))
		tally.indexes[string(hash[:])] = index
	}
	return tally
}

func (tally *PollTally) AddVote(hashes [][]byte, isSelf bool) {
	seen := make(map[int]bool, len(hashes))
	for _, hash := range hashes {
		index, ok := tally.indexes[string(hash)]
		if !ok || seen[index] {
			continue
		}
		seen[index] = true
		tally.Counts[index]++
		if isSelf {
			tally.Selected[index] = true
		}
	}
	if len(seen) > 0 {
		tally.VoterCount++
	}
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
