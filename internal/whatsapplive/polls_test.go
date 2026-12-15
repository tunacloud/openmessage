package whatsapplive

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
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
