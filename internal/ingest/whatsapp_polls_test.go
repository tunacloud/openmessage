package ingest

import (
	"context"
	"slices"
	"testing"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/v2read"
	"go.mau.fi/whatsmeow"
	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waWeb "go.mau.fi/whatsmeow/proto/waWeb"
	"google.golang.org/protobuf/proto"
)

func TestWhatsAppPollProjectionLiveAndHistory(t *testing.T) {
	h := newWhatsAppWorkerHarness(t)
	ctx := context.Background()
	seed := waBaseMessageEnvelope()
	seed.SenderJID = seed.ChatJID
	creation := (&whatsmeow.Client{}).BuildPollCreation("When?", []string{"Friday", "Saturday"}, 1)
	appendFrame := func(record bridge.RawIngressRecord, key string, expected int64) {
		t.Helper()
		record.AccountID = waWorkerAccountID
		record.ReceivedAt = waWorkerNow
		record.DedupeKey = key
		if err := h.sink.AppendIngress(ctx, record); err != nil {
			t.Fatal(err)
		}
		i01WaitFor(t, key, func() bool {
			return i01QueryInt64(t, h.path, `SELECT COUNT(*) FROM inbox WHERE processed_at_ms IS NOT NULL`) == expected
		})
	}
	appendVote := func(id string, offset int64, isSelf bool, choices []string, expected int64) {
		t.Helper()
		envelope := seed
		envelope.MessageID = id
		envelope.IsFromMe = isSelf
		envelope.PollVote = &waE2E.PollVoteMessage{SelectedOptions: whatsmeow.HashPollOptions(choices)}
		record, _ := waMessageRecord(t, envelope, &waE2E.Message{PollUpdateMessage: &waE2E.PollUpdateMessage{
			PollCreationMessageKey: &waCommon.MessageKey{ID: proto.String("poll")},
			SenderTimestampMS:      proto.Int64(waTimestampMS + offset),
		}})
		appendFrame(record, "msg:"+id, expected)
	}
	// A vote can reach the inbox before the poll and even before its chat.
	appendVote("peer-vote", 2, false, []string{"Saturday"}, 1)
	seed.MessageID = "poll"
	record, _ := waMessageRecord(t, seed, creation)
	appendFrame(record, "msg:poll", 2)
	appendVote("own-vote", 3, true, []string{"Friday"}, 3)

	conversation, err := h.store.GetConversationByRemote(waWorkerAccountID, "whatsapp:"+seed.ChatJID)
	if err != nil {
		t.Fatal(err)
	}
	message, err := h.messages.GetMessageByRemote(ctx, waWorkerAccountID, conversation.ConversationID, "poll")
	if err != nil {
		t.Fatal(err)
	}
	assertSummary := func(counts []int, selected []bool, voters int) {
		t.Helper()
		polls, err := h.store.PollsForMessages(ctx, []string{message.MessageID})
		if err != nil {
			t.Fatal(err)
		}
		poll := polls[message.MessageID]
		if poll == nil || poll.Question != "When?" || !slices.Equal(poll.Counts, counts) || !slices.Equal(poll.Selected, selected) || poll.VoterCount != voters {
			t.Fatalf("poll summary = %+v, want counts %v, selected %v, voters %d", poll, counts, selected, voters)
		}
	}
	assertSummary([]int{1, 1}, []bool{true, false}, 2)
	appendVote("own-change", 5, true, []string{"Saturday"}, 4)
	appendVote("older-own", 4, true, []string{"Friday"}, 5)
	assertSummary([]int{0, 2}, []bool{false, true}, 2)
	appendVote("own-withdrawal", 6, true, nil, 6)
	assertSummary([]int{0, 1}, []bool{false, false}, 1)

	history := waHistoryFixture()
	item := history.GetConversations()[0].GetMessages()[0].GetMessage()
	history.Conversations[0].Messages = history.Conversations[0].Messages[:1]
	item.Key.ID = proto.String("poll")
	item.Participant = proto.String(seed.ChatJID)
	item.MessageTimestamp = proto.Uint64(uint64(waTimestampMS / 1000))
	item.Message = creation
	item.PollUpdates = []*waWeb.PollUpdate{{
		PollUpdateMessageKey: &waCommon.MessageKey{ID: proto.String("peer-history-vote")},
		Vote:                 &waE2E.PollVoteMessage{SelectedOptions: whatsmeow.HashPollOptions([]string{"Friday"})},
		SenderTimestampMS:    proto.Int64(waTimestampMS + 7),
	}}
	appendFrame(waHistoryRecord(t, history), "hist:poll", 7)
	i01WaitFor(t, "historical vote", func() bool {
		polls, err := h.store.PollsForMessages(ctx, []string{message.MessageID})
		return err == nil && slices.Equal(polls[message.MessageID].Counts, []int{1, 0})
	})
	assertSummary([]int{1, 0}, []bool{false, false}, 1)
	reads := v2read.New(h.store)
	messages, err := reads.GetMessagesByConversation(conversation.ConversationID, 10)
	if err != nil || len(messages) != 1 || messages[0].Poll == nil || messages[0].Poll.Options[0].Votes != 1 {
		t.Fatalf("poll chat contains %v, error %v", messages, err)
	}
	if got := i01QueryInt64(t, h.path, `SELECT count(*) FROM messages WHERE body = '[Poll vote]'`); got != 0 {
		t.Fatalf("vote placeholders = %d, want zero", got)
	}
}
