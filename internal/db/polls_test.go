package db

import (
	"context"
	"crypto/sha256"
	"path/filepath"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
)

func TestLegacyWhatsAppPollKeepsLatestVoteAcrossAliasMerge(t *testing.T) {
	ctx := context.Background()
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const alias = "whatsapp:555@lid"
	const canonical = "whatsapp:15550005555@s.whatsapp.net"
	for _, conversationID := range []string{alias, canonical} {
		if err := store.UpsertConversation(&Conversation{ConversationID: conversationID, SourcePlatform: "whatsapp", Participants: "[]"}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UnixMilli()
	choice := sha256.Sum256([]byte("Saturday"))
	firstChoice := sha256.Sum256([]byte("Friday"))
	early := WhatsAppPollVote{VoterKey: bridge.SelfPollVoter, VoteRemoteID: "own-early", OptionHashes: [][]byte{choice[:]}, OccurredAtMS: now}
	if visible, err := store.ApplyWhatsAppPollVotes(ctx, alias, "p1", []WhatsAppPollVote{early}); err != nil || visible {
		t.Fatalf("vote before creation visible = %v, err = %v", visible, err)
	}
	legacyPoll := &Message{MessageID: "imported-poll", ConversationID: canonical, SourcePlatform: "whatsapp", SourceID: "p1", TimestampMS: now, Body: "[Poll: Weekend travel?]"}
	if err := store.UpsertMessage(legacyPoll); err != nil {
		t.Fatal(err)
	}
	poll := &Message{MessageID: "whatsapp:p1", ConversationID: canonical, SourcePlatform: "whatsapp", SourceID: "p1", TimestampMS: now, Body: legacyPoll.Body}
	if err := store.UpsertWhatsAppPoll(ctx, poll, bridge.Poll{Question: "Weekend travel?", Options: []string{"Friday", "Saturday"}, MaxSelections: 1}); err != nil {
		t.Fatal(err)
	}
	if poll.MessageID != legacyPoll.MessageID {
		t.Fatalf("poll hydration changed the local ID to %s", poll.MessageID)
	}
	if err := store.MergeConversationIDs(alias, canonical); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetMessageByID(poll.MessageID)
	if err != nil || got == nil || got.Poll == nil || got.Poll.Options[1].Votes != 1 || !got.Poll.Options[1].Selected {
		t.Fatalf("poll after merge = %+v, err = %v", got, err)
	}

	placeholder := &Message{MessageID: "whatsapp:own-withdrawal", ConversationID: canonical, SourcePlatform: "whatsapp", SourceID: "own-withdrawal", Body: "[Poll vote]", TimestampMS: now + 10}
	if err := store.UpsertMessage(placeholder); err != nil {
		t.Fatal(err)
	}
	withdrawal := WhatsAppPollVote{VoterKey: bridge.SelfPollVoter, VoteRemoteID: "own-withdrawal", OccurredAtMS: now + 10}
	peer := WhatsAppPollVote{VoterKey: "e164:+15550005555", VoteRemoteID: "peer", OptionHashes: [][]byte{firstChoice[:], firstChoice[:]}, OccurredAtMS: now + 1}
	if visible, err := store.ApplyWhatsAppPollVotes(ctx, canonical, "p1", []WhatsAppPollVote{withdrawal, peer, early}); err != nil || !visible {
		t.Fatalf("vote application visible = %v, err = %v", visible, err)
	}
	if got, err := store.GetMessageByID(placeholder.MessageID); err != nil || got != nil {
		t.Fatalf("old vote placeholder = %+v, err = %v", got, err)
	}
	results, err := store.SearchMessagesFiltered("Weekend travel", SearchFilter{})
	if err != nil || len(results) != 1 || results[0].Poll == nil {
		t.Fatalf("poll search results = %+v, err = %v", results, err)
	}
	card := results[0].Poll
	if card.VoterCount != 1 || card.Options[0].Votes != 1 || card.Options[1].Votes != 0 || card.Options[0].Selected || card.Options[1].Selected {
		t.Fatalf("poll after withdrawal and stale replay = %+v", card)
	}
}

func TestLegacyWhatsAppPollMigratesExistingStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	message := &Message{
		MessageID: "whatsapp:old-poll", SourceID: "old-poll", SourcePlatform: "whatsapp",
		ConversationID: "whatsapp:15550005555@s.whatsapp.net", Body: "[Poll: Which day?]",
	}
	if err := store.UpsertMessage(message); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		DROP TRIGGER whatsapp_poll_votes_delete_chat;
		DROP TABLE whatsapp_poll_votes;
		ALTER TABLE messages DROP COLUMN poll_json;
	`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	got, err := store.GetMessageByID(message.MessageID)
	if err != nil || got == nil || got.Poll != nil || got.Body != message.Body {
		t.Fatalf("legacy row after the schema upgrade = %+v, error = %v", got, err)
	}
	if err := store.UpsertWhatsAppPoll(context.Background(), message, bridge.Poll{
		Question: "Which day?", Options: []string{"Friday", "Saturday"},
	}); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetMessageByID(message.MessageID)
	if err != nil || got == nil || got.Poll == nil || got.Poll.Question != "Which day?" {
		t.Fatalf("poll after structured replay = %+v, error = %v", got, err)
	}
}
