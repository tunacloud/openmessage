package migration

import (
	"context"
	"crypto/sha256"
	"path/filepath"
	"testing"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2read"
)

func TestMigratedWhatsAppPollKeepsCountsAndSelection(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	source := filepath.Join(root, "messages.db")
	legacy, err := db.New(source)
	mustNoError(t, err)
	const chat = "whatsapp:15550005555@s.whatsapp.net"
	mustNoError(t, legacy.UpsertConversation(&db.Conversation{
		ConversationID: chat, Name: "Test chat", SourcePlatform: "whatsapp", Participants: "[]", LastMessageTS: fixtureBaseMS,
	}))
	mustNoError(t, legacy.UpsertWhatsAppPoll(ctx, &db.Message{
		MessageID: "whatsapp:poll1", ConversationID: chat, Body: "[Poll: When?]", TimestampMS: fixtureBaseMS,
		SourcePlatform: "whatsapp", SourceID: "poll1", IsFromMe: true, Status: "sent",
	}, bridge.Poll{Question: "When?", Options: []string{"Friday", "Saturday"}, MaxSelections: 1}))
	hash := sha256.Sum256([]byte("Saturday"))
	_, err = legacy.ApplyWhatsAppPollVotes(ctx, chat, "poll1", []db.WhatsAppPollVote{{
		VoterKey: bridge.SelfPollVoter, VoteRemoteID: "vote1", OptionHashes: [][]byte{hash[:]}, OccurredAtMS: fixtureBaseMS + 1,
	}})
	mustNoError(t, err)
	mustNoError(t, legacy.Close())

	staged := filepath.Join(root, "store.sqlite3.tmp")
	_, err = Transform(ctx, Options{
		SourcePath: source, TempStorePath: staged, TempBlobPath: filepath.Join(root, "blobs.tmp"),
		TargetPath: filepath.Join(root, "canonical"), TargetStorePath: filepath.Join(root, "canonical", "store.sqlite3"), Check: true,
	})
	mustNoError(t, err)
	target, err := sqlite.Open(staged)
	mustNoError(t, err)
	defer target.Close()
	messages, err := v2read.New(target).GetMessagesByConversation(chat, 20)
	mustNoError(t, err)
	if len(messages) != 1 || messages[0].Poll == nil || messages[0].Poll.VoterCount != 1 ||
		!messages[0].Poll.Options[1].Selected || messages[0].Poll.Options[1].Votes != 1 {
		t.Fatalf("migrated poll message = %+v", messages)
	}
}
