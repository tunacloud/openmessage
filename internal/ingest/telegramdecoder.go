package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
)

const (
	TelegramCodec        = "telegram.update"
	TelegramHistoryCodec = "telegram.history"
)

// TelegramUpdate contains the supported fields of a cloud chat update.
// No session credentials, phone numbers, or peer access hashes enter the inbox.
type TelegramUpdate struct {
	Kind       string `json:"kind"`
	SelfID     int64  `json:"self_id,omitempty"`
	PeerID     int64  `json:"peer_id,omitempty"`
	PeerKind   string `json:"peer_kind,omitempty"` // Empty for direct chats and older frames.
	PeerName   string `json:"peer_name,omitempty"`
	SenderID   string `json:"sender_id,omitempty"`
	SenderName string `json:"sender_name,omitempty"`
	MessageID  int    `json:"message_id"`
	ReplyToID  int    `json:"reply_to_id,omitempty"`
	Body       string `json:"body,omitempty"`
	Outgoing   bool   `json:"outgoing,omitempty"`
	Date       int64  `json:"date,omitempty"`
	PTS        int    `json:"pts,omitempty"`
}

func TelegramUserID(id int64) string { return TelegramPeerID("user", id) }

func TelegramPeerID(kind string, id int64) string {
	if kind == "" {
		kind = "user"
	}
	return kind + ":" + strconv.FormatInt(id, 10)
}

func (update TelegramUpdate) Ingress(req bridge.StartRequest, history bool) (bridge.RawIngressRecord, error) {
	payload, err := json.Marshal(update)
	if err != nil {
		return bridge.RawIngressRecord{}, err
	}
	codec := TelegramCodec
	if history {
		codec = TelegramHistoryCodec
	}
	return bridge.RawIngressRecord{
		AccountID: req.AccountID, Generation: req.Generation,
		Codec: codec, CodecVersion: 1, ReceivedAt: time.Now(),
		DedupeKey: fmt.Sprintf("%s:%x", codec, sha256.Sum256(payload)), Payload: payload,
	}, nil
}

type TelegramDecoder struct{}

func (TelegramDecoder) Decode(_ context.Context, record bridge.RawIngressRecord) ([]bridge.Event, error) {
	var update TelegramUpdate
	if record.CodecVersion != 1 {
		return nil, fmt.Errorf("unknown Telegram codec version %d", record.CodecVersion)
	}
	if err := json.Unmarshal(record.Payload, &update); err != nil {
		return nil, err
	}
	commonDelete := update.Kind == "delete" && update.PeerKind == "" && update.PeerID == 0
	if (update.Kind != "conversation" && update.MessageID <= 0) ||
		(!commonDelete && (update.SelfID <= 0 || update.PeerID <= 0)) {
		return nil, fmt.Errorf("invalid Telegram update identifiers")
	}
	conversationKind := "direct"
	switch update.PeerKind {
	case "", "user":
	case "chat", "channel":
		conversationKind = "group"
	default:
		return nil, fmt.Errorf("unknown Telegram peer kind %q", update.PeerKind)
	}
	remoteID := TelegramPeerID(update.PeerKind, update.PeerID)
	messageID := strconv.Itoa(update.MessageID)
	when := time.Unix(update.Date, 0)
	if update.Date == 0 {
		when = record.ReceivedAt
	}
	self := bridge.IdentityRef{Raw: TelegramUserID(update.SelfID), IsSelf: true}
	peer := bridge.IdentityRef{Raw: remoteID, Name: update.PeerName}

	switch update.Kind {
	case "conversation", "message":
		participants := []bridge.Participant{{Identity: self, Active: true}}
		if conversationKind == "direct" && update.PeerID != update.SelfID {
			participants = append(participants, bridge.Participant{Identity: peer, Active: true})
		}
		conversation := bridge.Event{Kind: bridge.EventConversation, Conversation: &bridge.ConversationEvent{
			RemoteConversationID: remoteID, Kind: conversationKind, Title: update.PeerName,
			Participants: participants,
		}}
		if update.Kind == "conversation" {
			return []bridge.Event{conversation}, nil
		}
		direction, sender := "incoming", peer
		if conversationKind == "group" {
			sender = bridge.IdentityRef{Raw: update.SenderID, Name: update.SenderName}
			if sender.Raw == "" {
				sender = peer
			}
		}
		if update.Outgoing {
			direction, sender = "outgoing", self
		}
		message := &bridge.MessageEvent{
			RemoteConversationID: remoteID, RemoteMessageID: messageID,
			Sender: sender, Direction: direction, Body: update.Body, OccurredAt: when,
		}
		if update.ReplyToID > 0 {
			message.ReplyToRemoteID = strconv.Itoa(update.ReplyToID)
		}
		return []bridge.Event{conversation, {Kind: bridge.EventMessage, Message: message}}, nil
	case "edit", "delete":
		if commonDelete {
			// Direct chats and basic groups share a message sequence.
			remoteID = ""
		}
		return []bridge.Event{{Kind: bridge.EventMessageMutation, MessageMutation: &bridge.MessageMutationEvent{
			RemoteConversationID: remoteID, RemoteMessageID: messageID,
			Kind: update.Kind, Body: update.Body, OccurredAt: when,
		}}}, nil
	case "read":
		return []bridge.Event{{Kind: bridge.EventReceipt, Receipt: &bridge.ReceiptEvent{
			RemoteConversationID: remoteID, RemoteMessageIDs: []string{messageID},
			Actor: self, Status: "read", OccurredAt: when,
		}}}, nil
	default:
		return nil, fmt.Errorf("unknown Telegram update kind %q", update.Kind)
	}
}
