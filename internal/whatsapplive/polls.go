package whatsapplive

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waWeb "go.mau.fi/whatsmeow/proto/waWeb"
	watypes "go.mau.fi/whatsmeow/types"
	waevents "go.mau.fi/whatsmeow/types/events"
)

// ExtractPoll reads the initial ordered choices of a WhatsApp poll. Rich
// polls with readable choices can be displayed but require WhatsApp to vote.
func ExtractPoll(message *waE2E.Message) *bridge.Poll {
	poll := pollCreationMessage(unwrapWhatsAppMessage(message))
	if poll == nil || strings.TrimSpace(poll.GetName()) == "" || len(poll.GetOptions()) < 2 || len(poll.GetOptions()) > 12 {
		return nil
	}
	result := &bridge.Poll{
		Question:      strings.TrimSpace(poll.GetName()),
		MaxSelections: int(poll.GetSelectableOptionsCount()),
		ReadOnly:      poll.GetPollType() == waE2E.PollType_QUIZ || poll.GetPollContentType() == waE2E.PollContentType_IMAGE || poll.GetAllowAddOption(),
	}
	if closes := poll.GetEndTime(); closes > 0 {
		if closes < 100_000_000_000 {
			closes *= 1000
		}
		result.ClosesAtMS = closes
	}
	seen := make(map[string]bool, len(poll.GetOptions()))
	for _, option := range poll.GetOptions() {
		name := option.GetOptionName()
		if strings.TrimSpace(name) == "" || seen[name] {
			return nil
		}
		seen[name] = true
		result.Options = append(result.Options, name)
	}
	return result
}

func ExtractPollUpdate(message *waE2E.Message) *waE2E.PollUpdateMessage {
	return unwrapWhatsAppMessage(message).GetPollUpdateMessage()
}

// NormalizePollVote validates a decoded wire vote. A present vote with an
// empty selection represents a withdrawal.
func NormalizePollVote(conversationID, pollID, voteID string, voter bridge.IdentityRef, vote *waE2E.PollVoteMessage, timestampMS int64) *bridge.PollVoteEvent {
	pollID = strings.TrimSpace(pollID)
	voteID = strings.TrimSpace(voteID)
	if pollID == "" || voteID == "" || pollID == voteID || timestampMS <= 0 || vote == nil ||
		(!voter.IsSelf && strings.TrimSpace(voter.Raw) == "" && strings.TrimSpace(voter.Canonical) == "") {
		return nil
	}
	for _, hash := range vote.GetSelectedOptions() {
		if len(hash) != sha256.Size {
			return nil
		}
	}
	return &bridge.PollVoteEvent{
		RemoteConversationID: conversationID, PollRemoteMessageID: pollID, VoteRemoteMessageID: voteID,
		Voter: voter, OptionHashes: vote.GetSelectedOptions(), OccurredAt: time.UnixMilli(timestampMS),
	}
}

func (b *Bridge) decryptIncomingPollVote(evt *waevents.Message) *waE2E.PollVoteMessage {
	message := unwrapWhatsAppMessage(evt.Message)
	update := message.GetPollUpdateMessage()
	if update == nil || update.GetPollCreationMessageKey().GetID() == "" || len(update.GetVote().GetEncIV()) != 12 {
		return nil
	}
	b.mu.RLock()
	cli := b.client
	b.mu.RUnlock()
	if cli == nil || cli.Store == nil || cli.Store.MsgSecrets == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	withUnwrappedMessage := *evt
	withUnwrappedMessage.Message = message
	vote, err := cli.DecryptPollVote(ctx, &withUnwrappedMessage)
	if err != nil {
		b.logger.Debug().Str("msg_id", evt.Info.ID).Msg("WhatsApp poll vote could not be decoded")
		return nil
	}
	return vote
}

func (b *Bridge) applyLegacyPollVote(evt *waevents.Message, chatJID watypes.JID, selection *waE2E.PollVoteMessage) error {
	if selection == nil {
		return nil
	}
	update := ExtractPollUpdate(evt.Message)
	timestamp := update.GetSenderTimestampMS()
	if timestamp <= 0 {
		timestamp = evt.Info.Timestamp.UnixMilli()
	}
	vote := NormalizePollVote(waConversationID(chatJID), update.GetPollCreationMessageKey().GetID(), evt.Info.ID,
		bridge.IdentityRef{Raw: b.canonicalJID(evt.Info.Sender).String(), IsSelf: evt.Info.IsFromMe}, selection, timestamp)
	return b.storeLegacyPollVote(vote)
}

func (b *Bridge) applyLegacyHistoryPollVotes(chatJID watypes.JID, pollID string, updates []*waWeb.PollUpdate) {
	conversationID := waConversationID(chatJID)
	if chatJID.Server == watypes.GroupServer && b.shouldSuppressLeftGroup(conversationID) {
		return
	}
	var votes []db.WhatsAppPollVote
	for _, update := range updates {
		key := update.GetPollUpdateMessageKey()
		voter, _ := watypes.ParseJID(key.GetParticipant())
		if voter.IsEmpty() && (chatJID.Server == watypes.DefaultUserServer || chatJID.Server == watypes.HiddenUserServer) {
			voter = chatJID
		}
		timestamp := update.GetSenderTimestampMS()
		if timestamp <= 0 {
			timestamp = update.GetServerTimestampMS()
		}
		vote := NormalizePollVote(conversationID, pollID, key.GetID(),
			bridge.IdentityRef{Raw: b.canonicalJID(voter).String(), IsSelf: key.GetFromMe()}, update.GetVote(), timestamp)
		if normalized, ok := legacyPollVote(vote); ok {
			votes = append(votes, normalized)
		}
	}
	if err := b.storeLegacyPollVotes(conversationID, pollID, votes); err != nil {
		b.logger.Warn().Err(err).Str("poll_id", pollID).Msg("Failed to store WhatsApp poll history")
	}
}

func legacyPollVote(vote *bridge.PollVoteEvent) (db.WhatsAppPollVote, bool) {
	if vote == nil {
		return db.WhatsAppPollVote{}, false
	}
	voterKey := bridge.SelfPollVoter
	if !vote.Voter.IsSelf {
		identity, err := v2keys.IdentityKey("whatsapp", string(bridge.PlatformWhatsApp), vote.Voter.Raw)
		if err != nil {
			return db.WhatsAppPollVote{}, false
		}
		voterKey = identity.Kind + ":" + identity.Canonical
	}
	return db.WhatsAppPollVote{VoterKey: voterKey, VoteRemoteID: vote.VoteRemoteMessageID, OptionHashes: vote.OptionHashes, OccurredAtMS: vote.OccurredAt.UnixMilli()}, true
}

func (b *Bridge) storeLegacyPollVote(vote *bridge.PollVoteEvent) error {
	normalized, ok := legacyPollVote(vote)
	if !ok {
		return nil
	}
	return b.storeLegacyPollVotes(vote.RemoteConversationID, vote.PollRemoteMessageID, []db.WhatsAppPollVote{normalized})
}

func (b *Bridge) storeLegacyPollVotes(conversationID, pollID string, votes []db.WhatsAppPollVote) error {
	if len(votes) == 0 {
		return nil
	}
	changed, err := b.store.ApplyWhatsAppPollVotes(context.Background(), conversationID, pollID, votes)
	if err == nil && changed && b.callbacks.OnMessagesChange != nil {
		b.callbacks.OnMessagesChange(conversationID)
	}
	return err
}

// LegacyPollSender wires poll sends to the legacy message store, even when no
// v2 ingress observer is installed.
func (b *Bridge) LegacyPollSender() bridge.PollSender {
	if b == nil || b.store == nil {
		return nil
	}
	return legacyPollSender{bridge: b}
}

type legacyPollSender struct{ bridge *Bridge }

func (sender legacyPollSender) CreatePoll(ctx context.Context, req bridge.PollCreateRequest) (bridge.SendResult, error) {
	return sender.bridge.createPoll(ctx, req, true)
}

func (sender legacyPollSender) VoteInPoll(ctx context.Context, req bridge.PollVoteRequest) (bridge.SendResult, error) {
	return sender.bridge.voteInPoll(ctx, req, true)
}

func (b *Bridge) CreatePoll(ctx context.Context, req bridge.PollCreateRequest) (bridge.SendResult, error) {
	return b.createPoll(ctx, req, false)
}

func (b *Bridge) createPoll(ctx context.Context, req bridge.PollCreateRequest, legacy bool) (bridge.SendResult, error) {
	chat, err := pollChat(req.ConversationID)
	if err != nil {
		return bridge.SendResult{}, markSendNotDispatched(err, true)
	}
	cli, err := b.ensureSendClient()
	if err != nil {
		return bridge.SendResult{}, markSendNotDispatched(err, true)
	}
	message := cli.BuildPollCreation(req.Poll.Question, req.Poll.Options, req.Poll.MaxSelections)
	return b.sendPollMessage(ctx, cli, chat, message, nil, legacy)
}

func (b *Bridge) VoteInPoll(ctx context.Context, req bridge.PollVoteRequest) (bridge.SendResult, error) {
	return b.voteInPoll(ctx, req, false)
}

func (b *Bridge) voteInPoll(ctx context.Context, req bridge.PollVoteRequest, legacy bool) (bridge.SendResult, error) {
	chat, err := pollChat(req.ConversationID)
	if err != nil {
		return bridge.SendResult{}, markSendNotDispatched(err, true)
	}
	cli, err := b.ensureSendClient()
	if err != nil {
		return bridge.SendResult{}, markSendNotDispatched(err, true)
	}
	sender, named := b.reactionRequestTargetSender(chat, req.PollAuthor, req.PollIsOutgoing)
	if !named {
		return bridge.SendResult{}, markSendNotDispatched(ErrReactionTargetAuthorUnknown, true)
	}
	if req.PollIsOutgoing {
		sender = cli.Store.GetJID().ToNonAD()
		if chat.Server == watypes.HiddenUserServer && !cli.Store.LID.IsEmpty() {
			sender = cli.Store.LID.ToNonAD()
		}
	} else if chat.Server == watypes.DefaultUserServer || chat.Server == watypes.HiddenUserServer {
		sender = chat
	}
	lookupCtx, cancel := context.WithTimeout(ctx, readReceiptAddressingTimeout)
	sender = b.groupSenderParticipant(cli, lookupCtx, chat, sender)
	cancel()
	if sender.IsEmpty() {
		return bridge.SendResult{}, markSendNotDispatched(ErrReactionTargetAuthorUnknown, true)
	}
	info := &watypes.MessageInfo{
		ID: req.PollMessageID,
		MessageSource: watypes.MessageSource{
			Chat: chat, Sender: sender, IsFromMe: req.PollIsOutgoing, IsGroup: chat.Server == watypes.GroupServer,
		},
	}
	message, err := cli.BuildPollVote(ctx, info, req.OptionNames)
	if err != nil {
		return bridge.SendResult{}, markSendNotDispatched(err, true)
	}
	// The transport uses the voter perspective for the poll's MessageKey.
	// BuildPollVote uses the same key that its decrypter reads on other clients.
	vote := &waE2E.PollVoteMessage{SelectedOptions: whatsmeow.HashPollOptions(req.OptionNames)}
	return b.sendPollMessage(ctx, cli, chat, message, vote, legacy)
}

func pollChat(conversationID string) (watypes.JID, error) {
	chat, err := parseConversationJID(conversationID)
	if err != nil {
		return watypes.EmptyJID, err
	}
	switch chat.Server {
	case watypes.DefaultUserServer, watypes.HiddenUserServer, watypes.GroupServer:
		return chat, nil
	default:
		return watypes.EmptyJID, fmt.Errorf("polls require a WhatsApp direct chat or group")
	}
}

func (b *Bridge) sendPollMessage(ctx context.Context, cli *whatsmeow.Client, chat watypes.JID, message *waE2E.Message, vote *waE2E.PollVoteMessage, legacy bool) (bridge.SendResult, error) {
	b.mu.RLock()
	ready := b.client == cli && (legacy && b.store != nil || !legacy && b.ingressObservation.durable && b.ingressObservation.callback != nil)
	b.mu.RUnlock()
	if !ready {
		return bridge.SendResult{}, markSendNotDispatched(ErrIngressNotObserved, true)
	}
	id := cli.GenerateMessageID()
	response, err := sendTextMessage(cli, ctx, chat, message, whatsmeow.SendRequestExtra{ID: id, CheckPermissions: true})
	if err != nil {
		b.reportConnectionError(err)
		return bridge.SendResult{}, fmt.Errorf("send WhatsApp poll: %w", err)
	}
	if response.ID != "" {
		id = response.ID
	}
	if response.Timestamp.IsZero() {
		response.Timestamp = time.Now()
	}
	if response.Sender.IsEmpty() {
		response.Sender = cli.Store.GetJID().ToNonAD()
	}
	if !response.Chat.IsEmpty() {
		chat = response.Chat
	}
	result := bridge.SendResult{RemoteMessageID: id, AcceptedAt: response.Timestamp}
	// Keep the outgoing poll on the same durable ingest path as phone messages.
	// A plain vote selection is needed for our echo, even if that echo arrives
	// after the server accepted the vote under a different sender JID.
	event := &waevents.Message{Info: watypes.MessageInfo{
		ID: id, Timestamp: response.Timestamp,
		MessageSource: watypes.MessageSource{Chat: chat, Sender: response.Sender, IsFromMe: true, IsGroup: chat.Server == watypes.GroupServer},
	}, Message: message}
	chatJID := b.normalizeConversationJID(chat)
	key, err := b.captureMessageWithPollVote(event, chatJID, vote)
	if legacy {
		if err != nil {
			b.logger.Warn().Err(err).Str("msg_id", id).Msg("Failed to mirror WhatsApp poll to v2 ingress")
		}
		return result, b.handleLegacyMessageRecovering(event, chatJID, vote)
	}
	if key == "" && err == nil {
		err = ErrIngressNotObserved
	}
	return result, err
}
