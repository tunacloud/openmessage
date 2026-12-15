package whatsapplive

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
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

func (b *Bridge) decryptIncomingPollVote(evt *waevents.Message) *waE2E.PollVoteMessage {
	message := unwrapWhatsAppMessage(evt.Message)
	if message.GetPollUpdateMessage() == nil {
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

func (b *Bridge) CreatePoll(ctx context.Context, req bridge.PollCreateRequest) (bridge.SendResult, error) {
	chat, err := pollChat(req.ConversationID)
	if err != nil {
		return bridge.SendResult{}, markSendNotDispatched(err, true)
	}
	cli, err := b.ensureSendClient()
	if err != nil {
		return bridge.SendResult{}, markSendNotDispatched(err, true)
	}
	message := cli.BuildPollCreation(req.Poll.Question, req.Poll.Options, req.Poll.MaxSelections)
	return b.sendPollMessage(ctx, cli, chat, message, nil)
}

func (b *Bridge) VoteInPoll(ctx context.Context, req bridge.PollVoteRequest) (bridge.SendResult, error) {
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
	return b.sendPollMessage(ctx, cli, chat, message, vote)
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

func (b *Bridge) sendPollMessage(ctx context.Context, cli *whatsmeow.Client, chat watypes.JID, message *waE2E.Message, vote *waE2E.PollVoteMessage) (bridge.SendResult, error) {
	b.mu.RLock()
	ready := b.client == cli && b.ingressObservation.durable && b.ingressObservation.callback != nil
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
	key, err := b.captureMessageWithPollVote(&waevents.Message{Info: watypes.MessageInfo{
		ID: id, Timestamp: response.Timestamp,
		MessageSource: watypes.MessageSource{Chat: chat, Sender: response.Sender, IsFromMe: true, IsGroup: chat.Server == watypes.GroupServer},
	}, Message: message}, b.normalizeConversationJID(chat), vote)
	if key == "" && err == nil {
		err = ErrIngressNotObserved
	}
	return result, err
}
