package whatsapplive

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"go.mau.fi/whatsmeow"
	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waHistorySync "go.mau.fi/whatsmeow/proto/waHistorySync"
	waWeb "go.mau.fi/whatsmeow/proto/waWeb"
	wastore "go.mau.fi/whatsmeow/store"
	watypes "go.mau.fi/whatsmeow/types"
	waevents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type pollTestSecrets struct {
	wastore.MsgSecretStore
	secret []byte
}

func (s pollTestSecrets) GetMessageSecret(_ context.Context, _, sender watypes.JID, _ watypes.MessageID) ([]byte, watypes.JID, error) {
	return s.secret, sender, nil
}

func TestWhatsAppPollSendCapturesCreationAndEncryptedVote(t *testing.T) {
	b := connectedMediaTestBridge()
	own := watypes.NewJID("15555550100", watypes.DefaultUserServer)
	peer := watypes.NewJID("15555550101", watypes.DefaultUserServer)
	b.client.Store = &wastore.Device{ID: &own, MsgSecrets: pollTestSecrets{secret: bytes.Repeat([]byte{4}, 32)}}
	prevSend, prevConnected := sendTextMessage, clientIsConnected
	t.Cleanup(func() { sendTextMessage, clientIsConnected = prevSend, prevConnected })
	clientIsConnected = func(*whatsmeow.Client) bool { return true }
	var sent []*waE2E.Message
	var frames []whatsappMessageIngressEnvelope
	stop := b.ObserveIngress(func(frame IngressFrame) error {
		var envelope whatsappMessageIngressEnvelope
		if err := json.Unmarshal(frame.Payload, &envelope); err != nil {
			return err
		}
		frames = append(frames, envelope)
		return nil
	}, true)
	defer stop()
	sendTextMessage = func(_ *whatsmeow.Client, _ context.Context, chat watypes.JID, message *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		sent = append(sent, message)
		return whatsmeow.SendResponse{ID: extra[0].ID, Timestamp: time.Now(), Sender: own, Chat: chat}, nil
	}
	ctx := context.Background()
	chatID := waConversationID(peer)
	created, err := b.CreatePoll(ctx, bridge.PollCreateRequest{ConversationID: chatID, Poll: bridge.Poll{Question: "When?", Options: []string{"Friday", "Saturday"}, MaxSelections: 1}})
	if err != nil || created.RemoteMessageID == "" || len(frames) != 1 {
		t.Fatalf("create = %+v, frames %d, error %v", created, len(frames), err)
	}
	var captured waE2E.Message
	if err := proto.Unmarshal(frames[0].ProtoB64, &captured); err != nil {
		t.Fatal(err)
	}
	if poll := ExtractPoll(&captured); poll == nil || poll.Question != "When?" || !frames[0].IsFromMe {
		t.Fatalf("captured creation = %+v", poll)
	}
	_, err = b.VoteInPoll(ctx, bridge.PollVoteRequest{ConversationID: chatID, PollMessageID: "peer-poll", OptionNames: []string{"Saturday"}})
	if err != nil || len(frames) != 2 {
		t.Fatalf("vote frames %d, error %v", len(frames), err)
	}
	update := sent[1].GetPollUpdateMessage()
	if update.GetPollCreationMessageKey().GetID() != "peer-poll" || len(update.GetVote().GetEncPayload()) == 0 {
		t.Fatal("vote was not sent as an encrypted update targeted at the poll")
	}
	decoded := b.decryptIncomingPollVote(&waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: peer, Sender: own, IsFromMe: true}},
		Message: sent[1],
	})
	if !proto.Equal(decoded, frames[1].PollVote) || len(decoded.GetSelectedOptions()) != 1 {
		t.Fatal("the durable selection did not match the decrypted protocol vote")
	}
}

func TestLegacyWhatsAppPollsSendAndSyncWithoutV2Ingress(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	b := connectedMediaTestBridge()
	b.store = store
	own := b.client.Store.GetJID().ToNonAD()
	peer := watypes.NewJID("15555550101", watypes.DefaultUserServer)
	b.client.Store.MsgSecrets = pollTestSecrets{secret: bytes.Repeat([]byte{4}, 32)}
	sender := b.LegacyPollSender()
	previousSend, previousConnected := sendTextMessage, clientIsConnected
	t.Cleanup(func() { sendTextMessage, clientIsConnected = previousSend, previousConnected })
	clientIsConnected = func(*whatsmeow.Client) bool { return true }
	var sent []*waE2E.Message
	sendTextMessage = func(_ *whatsmeow.Client, _ context.Context, chat watypes.JID, message *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		if update := message.GetPollUpdateMessage(); update != nil {
			update.SenderTimestampMS = proto.Int64(1_800_000_000_000 + int64(len(sent)))
		}
		sent = append(sent, message)
		return whatsmeow.SendResponse{ID: extra[0].ID, Timestamp: time.Now(), Sender: own, Chat: chat}, nil
	}

	ctx := context.Background()
	conversationID := waConversationID(peer)
	definition := bridge.Poll{Question: "When?", Options: []string{"Friday", "Saturday"}, MaxSelections: 1}
	created, err := sender.CreatePoll(ctx, bridge.PollCreateRequest{ConversationID: conversationID, Poll: definition})
	if err != nil || created.RemoteMessageID == "" {
		t.Fatalf("create poll = %+v, err = %v", created, err)
	}
	readPoll := func() *db.Poll {
		t.Helper()
		messages, err := store.GetMessagesByConversation(conversationID, 20)
		if err != nil || len(messages) != 1 || messages[0].Poll == nil {
			t.Fatalf("legacy chat messages = %+v, err = %v", messages, err)
		}
		return messages[0].Poll
	}
	if poll := readPoll(); poll.Question != definition.Question || poll.VoterCount != 0 {
		t.Fatalf("new poll = %+v", poll)
	}
	request := bridge.PollVoteRequest{
		ConversationID: conversationID, PollMessageID: created.RemoteMessageID, PollIsOutgoing: true,
		OptionNames: []string{"Saturday"},
	}
	if _, err := sender.VoteInPoll(ctx, request); err != nil {
		t.Fatal(err)
	}
	if poll := readPoll(); !poll.Options[1].Selected || poll.Options[1].Votes != 1 {
		t.Fatalf("poll after voting = %+v", poll)
	}
	request.OptionNames = nil
	if _, err := sender.VoteInPoll(ctx, request); err != nil {
		t.Fatal(err)
	}
	if poll := readPoll(); poll.VoterCount != 0 || poll.Options[1].Selected {
		t.Fatalf("poll after withdrawal = %+v", poll)
	}

	historicalPoll := &waWeb.WebMessageInfo{
		Key:     &waCommon.MessageKey{RemoteJID: proto.String(peer.String()), ID: proto.String(created.RemoteMessageID), FromMe: proto.Bool(true)},
		Message: sent[0], MessageTimestamp: proto.Uint64(uint64(created.AcceptedAt.Unix())),
		PollUpdates: []*waWeb.PollUpdate{{
			PollUpdateMessageKey: &waCommon.MessageKey{ID: proto.String("peer-vote")},
			Vote:                 &waE2E.PollVoteMessage{SelectedOptions: whatsmeow.HashPollOptions([]string{"Friday"})},
			ServerTimestampMS:    proto.Int64(created.AcceptedAt.UnixMilli() + 1),
		}},
	}
	b.handleHistorySync(&waevents.HistorySync{Data: &waHistorySync.HistorySync{
		Conversations: []*waHistorySync.Conversation{{
			ID: proto.String(peer.String()), Messages: []*waHistorySync.HistorySyncMsg{{Message: historicalPoll}},
		}},
	}})
	if poll := readPoll(); poll.VoterCount != 1 || poll.Options[0].Selected || poll.Options[0].Votes != 1 {
		t.Fatalf("poll after history sync = %+v", poll)
	}
}
