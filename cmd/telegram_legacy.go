package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/ingest"
	"github.com/maxghenis/openmessage/internal/web"
)

type telegramLegacy struct {
	store  *db.Store
	events *web.EventBroker
}

func (s telegramLegacy) AppendIngress(ctx context.Context, record bridge.RawIngressRecord) error {
	if record.AccountID != bridge.TelegramAccountID ||
		(record.Codec != ingest.TelegramCodec && record.Codec != ingest.TelegramHistoryCodec) {
		return errors.New("invalid Telegram ingress")
	}
	events, err := (ingest.TelegramDecoder{}).Decode(ctx, record)
	if err != nil {
		return err
	}
	switch event := events[0]; event.Kind {
	case bridge.EventConversation:
		chat := event.Conversation
		type participant struct {
			Name   string `json:"name"`
			Number string `json:"number"`
			IsMe   bool   `json:"is_me"`
		}
		participants := make([]participant, 0, len(chat.Participants))
		for _, member := range chat.Participants {
			identity := member.Identity
			participants = append(participants, participant{identity.Name, identity.Raw, identity.IsSelf})
		}
		encoded, err := json.Marshal(participants)
		if err != nil {
			return err
		}
		id := telegramLocalID(chat.RemoteConversationID)
		conversation := &db.Conversation{ConversationID: id, Name: chat.Title, IsGroup: chat.Kind == "group", Participants: string(encoded)}
		if len(events) == 1 {
			if err := s.store.RecordTelegramConversation(ctx, conversation); err != nil {
				return err
			}
			s.events.PublishConversations()
			return nil
		}
		message := events[1].Message
		msg := &db.Message{
			MessageID: telegramMessageID(id, message.RemoteMessageID), ConversationID: id,
			Body: message.Body, TimestampMS: message.OccurredAt.UnixMilli(),
			SenderName: message.Sender.Name, SenderNumber: message.Sender.Raw,
			ReplyToID: telegramMessageID(id, message.ReplyToRemoteID), IsFromMe: message.Direction == "outgoing",
			SourcePlatform: "telegram", SourceID: message.RemoteMessageID,
		}
		if msg.IsFromMe {
			msg.Status = "OUTGOING_SENT"
		}
		if err := s.store.RecordTelegramMessage(ctx, conversation, msg, "", ""); err != nil {
			return err
		}
		s.publishMessages(id)
	case bridge.EventMessageMutation:
		mutation := event.MessageMutation
		messageID := telegramMessageID(telegramLocalID(mutation.RemoteConversationID), mutation.RemoteMessageID)
		id, err := s.store.MutateTelegramMessage(ctx, messageID, mutation.Kind,
			mutation.Body, mutation.OccurredAt.UnixMilli())
		if err != nil {
			return err
		}
		if id != "" {
			s.publishMessages(id)
		}
	case bridge.EventReceipt:
		receipt := event.Receipt
		if err := s.store.AdvanceTelegramRead(ctx, telegramLocalID(receipt.RemoteConversationID), receipt.RemoteMessageIDs[0]); err != nil {
			return err
		}
		s.events.PublishConversations()
	}
	return nil
}

func (s telegramLegacy) AppendHistoryIngress(ctx context.Context, record bridge.RawIngressRecord) error {
	return s.AppendIngress(ctx, record)
}

func (telegramLegacy) DurableIngress() bool { return true }

func (telegramLegacy) Beat(bridge.Generation, time.Time, string) {}

func (s telegramLegacy) EmitEphemeral(_ context.Context, event bridge.EphemeralEvent) error {
	if typing := event.Typing; typing != nil {
		s.events.PublishTyping(telegramLocalID(typing.RemoteConversationID), typing.Actor.Name, typing.Actor.Raw, typing.Typing)
	}
	return nil
}

func telegramLocalID(remote string) string {
	if remote == "" {
		return ""
	}
	return "telegram:" + remote
}

// Supergroups have a separate message sequence per group. Basic groups and
// direct chats share Telegram's account-wide sequence.
func telegramMessageID(conversationID, remoteID string) string {
	if remoteID != "" && strings.HasPrefix(conversationID, "telegram:channel:") {
		return conversationID + ":" + remoteID
	}
	return telegramLocalID(remoteID)
}

func telegramConversationRef(conversationID string) bridge.ConversationRef {
	remoteID := strings.TrimPrefix(conversationID, "telegram:")
	kind := "group"
	if strings.HasPrefix(remoteID, "user:") {
		kind = "direct"
	}
	return bridge.ConversationRef{RemoteID: remoteID, Kind: kind}
}

func (s telegramLegacy) publishMessages(id string) {
	s.events.PublishMessages(id)
	s.events.PublishConversations()
}

func (s telegramLegacy) send(ctx context.Context, sender bridge.TextSender, conversationID, body, replyToID, key, draftID string) (*db.Message, error) {
	chat, err := s.store.GetConversation(conversationID)
	if err != nil {
		return nil, err
	}
	if chat == nil || chat.SourcePlatform != "telegram" || !db.IsTelegramConversationID(conversationID) {
		return nil, errors.New("Telegram chat not found")
	}
	req := bridge.TextRequest{
		AccountID:    bridge.TelegramAccountID,
		Conversation: telegramConversationRef(conversationID),
		Body:         body,
	}
	if replyToID != "" {
		reply, err := s.store.GetMessageByID(replyToID)
		if err != nil {
			return nil, err
		}
		if reply == nil || reply.SourcePlatform != "telegram" || reply.ConversationID != conversationID {
			return nil, errors.New("Telegram reply target is not in this chat")
		}
		req.ReplyTo = &bridge.MessageRef{RemoteID: reply.SourceID}
	}

	if key == "" {
		key = uuid.NewString()
	}
	// Share claims across the browser and MCP. Reserve a namespace callers of
	// the generic legacy API cannot claim, and keep raw client keys out of MTProto.
	req.RequestID = fmt.Sprintf("legacy/telegram/%x", sha256.Sum256([]byte(key)))
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	claimed, prior, err := s.store.ClaimOutgoingSendKey(req.RequestID, conversationID)
	if err != nil {
		return nil, err
	}
	if !claimed {
		if prior == nil || prior.ConversationID != conversationID {
			return nil, errors.New("Telegram send key could not be claimed for this chat")
		}
		if prior.Status == db.OutgoingSendStatusSent {
			// A confirmation remains valid even if the message was later deleted.
			return &db.Message{MessageID: prior.MessageID, ConversationID: conversationID,
				IsFromMe: true, SourcePlatform: "telegram", Status: "OUTGOING_SENT",
				SourceID: prior.MessageID[strings.LastIndexByte(prior.MessageID, ':')+1:]}, nil
		}
		return nil, fmt.Errorf("%w. Check the Telegram chat before sending again", app.ErrTelegramSendUnconfirmed)
	}

	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	result, err := sender.SendText(sendCtx, req)
	if err != nil {
		var op bridge.OpError
		if errors.As(err, &op) && op.Dispatch == bridge.DispatchNotCalled {
			return nil, errors.Join(err, s.store.ReleaseOutgoingSendKey(req.RequestID))
		}
		return nil, fmt.Errorf("%w. Check the Telegram chat before sending again: %v", app.ErrTelegramSendUnconfirmed, err)
	}
	if result.RemoteMessageID == "" {
		return nil, app.ErrTelegramSendUnconfirmed
	}
	msg := &db.Message{
		MessageID: telegramMessageID(conversationID, result.RemoteMessageID), ConversationID: conversationID,
		Body: body, TimestampMS: result.AcceptedAt.UnixMilli(), Status: "OUTGOING_SENT", IsFromMe: true,
		ReplyToID: replyToID, SourcePlatform: "telegram", SourceID: result.RemoteMessageID,
	}
	storeCtx, cancelStore := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelStore()
	if err := s.store.RecordTelegramMessage(storeCtx, nil, msg, req.RequestID, draftID); err != nil {
		return msg, fmt.Errorf("%w: %v", app.ErrTelegramLocalStore, err)
	}
	s.publishMessages(conversationID)
	if draftID != "" {
		s.events.PublishDrafts(conversationID)
	}
	return msg, nil
}

func (s telegramLegacy) markRead(ctx context.Context, reader bridge.ReadReceiptSender, conversationID string) error {
	target, err := s.store.TelegramReadTarget(ctx, conversationID)
	if err != nil || target == "0" {
		return err
	}
	if reader == nil {
		return app.ErrTelegramUnavailable
	}
	if err := reader.MarkRead(ctx, bridge.ReadReceiptRequest{
		AccountID:    bridge.TelegramAccountID,
		Conversation: telegramConversationRef(conversationID),
		Messages:     []bridge.MessageRef{{RemoteID: target}}, ReadAt: time.Now(),
	}); err != nil {
		return err
	}
	if err := s.store.AdvanceTelegramRead(ctx, conversationID, target); err != nil {
		return err
	}
	s.events.PublishConversations()
	return nil
}
