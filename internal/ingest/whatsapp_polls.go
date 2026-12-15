package ingest

import (
	"context"
	"crypto/sha256"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waWeb "go.mau.fi/whatsmeow/proto/waWeb"
)

func whatsAppPollVote(conversationID, pollID, voteID string, voter bridge.IdentityRef, vote *waE2E.PollVoteMessage, timestampMS int64) (bridge.Event, bool) {
	pollID = strings.TrimSpace(pollID)
	voteID = strings.TrimSpace(voteID)
	if pollID == "" || voteID == "" || pollID == voteID || timestampMS <= 0 || vote == nil || (!voter.IsSelf && identityRaw(voter) == "") {
		return bridge.Event{}, false
	}
	for _, hash := range vote.GetSelectedOptions() {
		if len(hash) != sha256.Size {
			return bridge.Event{}, false
		}
	}
	return bridge.Event{Kind: bridge.EventPollVote, PollVote: &bridge.PollVoteEvent{
		RemoteConversationID: conversationID,
		PollRemoteMessageID:  pollID,
		VoteRemoteMessageID:  voteID,
		Voter:                voter,
		OptionHashes:         vote.GetSelectedOptions(),
		OccurredAt:           time.UnixMilli(timestampMS),
	}}, true
}

func whatsAppHistoryPollVotes(envelope whatsAppFrameEnvelope, updates []*waWeb.PollUpdate, aliases map[string]string) []bridge.Event {
	var events []bridge.Event
	for _, update := range updates {
		key := update.GetPollUpdateMessageKey()
		voter := canonicalHistoryJID(key.GetParticipant(), "", aliases)
		if voter == "" && !envelope.IsGroup && !key.GetFromMe() {
			voter = envelope.ChatJID
		}
		timestamp := update.GetSenderTimestampMS()
		if timestamp <= 0 {
			timestamp = update.GetServerTimestampMS()
		}
		event, ok := whatsAppPollVote(whatsAppRemoteConversationID(envelope.ChatJID), envelope.MessageID, key.GetID(), whatsAppIdentity(voter, "", key.GetFromMe()), update.GetVote(), timestamp)
		if ok {
			events = append(events, event)
		}
	}
	return events
}

func (w *Worker) projectPollVote(ctx context.Context, accountID string, vote bridge.PollVoteEvent) (bool, error) {
	conversation, _, err := w.ensureMessageConversation(accountID, bridge.PlatformWhatsApp, vote.RemoteConversationID, vote.OccurredAt.UnixMilli())
	if err != nil {
		return false, err
	}
	voterKey := sqlite.SelfPollVoter
	if !vote.Voter.IsSelf {
		identity, err := v2keys.IdentityKey(accountID, string(bridge.PlatformWhatsApp), identityRaw(vote.Voter))
		if err != nil {
			return false, err
		}
		voterKey = identity.Kind + ":" + identity.Canonical
	}
	return w.store.ApplyPollVote(ctx, accountID, conversation.ConversationID, voterKey, vote)
}
