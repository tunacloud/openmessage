package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2read"
	"github.com/rs/zerolog"
)

type pollRouteAdapter struct {
	*v2EditHarnessAdapter
	created []bridge.PollCreateRequest
	voted   []bridge.PollVoteRequest
}

func (a *pollRouteAdapter) CreatePoll(_ context.Context, req bridge.PollCreateRequest) (bridge.SendResult, error) {
	a.created = append(a.created, req)
	return bridge.SendResult{RemoteMessageID: "created"}, nil
}

func (a *pollRouteAdapter) VoteInPoll(_ context.Context, req bridge.PollVoteRequest) (bridge.SendResult, error) {
	a.voted = append(a.voted, req)
	return bridge.SendResult{RemoteMessageID: "vote"}, nil
}

func TestWhatsAppPollRoutesValidateAndDispatch(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	legacy, err := db.New(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { legacy.Close() })
	now := time.Now().UnixMilli()
	account := sqlite.Account{AccountID: "wa-test", BridgeKey: "whatsmeow", Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: now, UpdatedAtMS: now}
	chat := sqlite.Conversation{ConversationID: "chat", AccountID: account.AccountID, RemoteConversationID: "whatsapp:15550001@s.whatsapp.net", Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}", CreatedAtMS: now, UpdatedAtMS: now}
	if err := store.UpsertAccount(account); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(chat); err != nil {
		t.Fatal(err)
	}
	messages, err := sqlite.NewMessageRepository(store, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{MessageID: "local-poll", ConversationID: chat.ConversationID, AccountID: account.AccountID, RemoteMessageID: "remote-poll", Body: "[Poll: When?]", Direction: sqlite.MessageDirectionOutgoing, State: sqlite.MessageStateActive, OccurredAtMS: now},
		Poll:    &bridge.Poll{Question: "When?", Options: []string{"Friday", "Saturday"}, MaxSelections: 1},
	}); err != nil {
		t.Fatal(err)
	}
	registry := bridge.NewRegistry()
	adapter := &pollRouteAdapter{v2EditHarnessAdapter: &v2EditHarnessAdapter{accountID: account.AccountID, platform: bridge.PlatformWhatsApp}}
	if err := registry.Register(adapter); err != nil {
		t.Fatal(err)
	}
	handler := APIHandlerWithOptions(legacy, nil, zerolog.Nop(), nil, APIOptions{
		V2: &V2Options{V2Store: store, Registry: registry}, V2Primary: true, Reads: v2read.New(store),
	})
	createPath := "/api/v1/conversations/chat/polls"
	votePath := "/api/v1/messages/local-poll/poll-vote"
	for _, test := range []struct {
		path, body string
		status     int
	}{
		{createPath, `{"question":"When?","options":["Friday","Friday"]}`, http.StatusBadRequest},
		{createPath, `{"question":" When? ","options":[" Friday ","Saturday"],"allow_multiple":true}`, http.StatusOK},
		{votePath, `{}`, http.StatusBadRequest},
		{votePath, `{"selected":[0,1]}`, http.StatusBadRequest},
		{votePath, `{"selected":[2]}`, http.StatusBadRequest},
		{votePath, `{"selected":[1]}`, http.StatusOK},
		{votePath, `{"selected":[]}`, http.StatusOK},
		{"/api/v1/messages/unknown/poll-vote", `{"selected":[0]}`, http.StatusNotFound},
	} {
		status, body := postJSONTo(t, handler, test.path, test.body)
		if status != test.status {
			t.Fatalf("%s %s = %d %v, want %d", test.path, test.body, status, body, test.status)
		}
	}
	if len(adapter.created) != 1 || adapter.created[0].ConversationID != chat.RemoteConversationID || adapter.created[0].Poll.Question != "When?" || adapter.created[0].Poll.MaxSelections != 0 || adapter.created[0].Poll.Options[0] != "Friday" {
		t.Fatalf("unexpected create calls: %+v", adapter.created)
	}
	if len(adapter.voted) != 2 || adapter.voted[0].PollMessageID != "remote-poll" || !adapter.voted[0].PollIsOutgoing || !slices.Equal(adapter.voted[0].OptionNames, []string{"Saturday"}) || len(adapter.voted[1].OptionNames) != 0 {
		t.Fatalf("unexpected vote calls: %+v", adapter.voted)
	}
}

func TestLegacyWhatsAppPollRoutesAndStatusWithoutV2(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const chatID = "whatsapp:15550001@s.whatsapp.net"
	if err := store.UpsertConversation(&db.Conversation{ConversationID: chatID, SourcePlatform: "whatsapp", Participants: "[]"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(&db.Conversation{ConversationID: "sms", SourcePlatform: "sms", Participants: "[]"}); err != nil {
		t.Fatal(err)
	}
	poll := &db.Message{
		MessageID: "imported-poll", Body: "[Poll: Which day?]", ConversationID: chatID,
		SourcePlatform: "whatsapp", SourceID: "remote-poll", SenderNumber: "+15550001", TimestampMS: time.Now().UnixMilli(),
	}
	if err := store.UpsertWhatsAppPoll(context.Background(), poll, bridge.Poll{
		Question: "Which day?", Options: []string{"Friday", "Saturday"}, MaxSelections: 1,
	}); err != nil {
		t.Fatal(err)
	}
	adapter := &pollRouteAdapter{}
	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{LegacyWhatsAppPolls: adapter})

	createPath := "/api/v1/conversations/" + chatID + "/polls"
	votePath := "/api/v1/messages/imported-poll/poll-vote"
	for _, test := range []struct {
		path, body string
		status     int
	}{
		{createPath, `{"question":"When?","options":["Friday","Saturday"]}`, http.StatusOK},
		{"/api/v1/conversations/sms/polls", `{"question":"When?","options":["Friday","Saturday"]}`, http.StatusConflict},
		{votePath, `{"selected":[0,1]}`, http.StatusBadRequest},
		{votePath, `{"selected":[1]}`, http.StatusOK},
		{votePath, `{"selected":[]}`, http.StatusOK},
		{"/api/v1/messages/unknown/poll-vote", `{"selected":[0]}`, http.StatusNotFound},
	} {
		status, response := postJSONTo(t, handler, test.path, test.body)
		if status != test.status {
			t.Fatalf("%s %s = %d %v, want %d", test.path, test.body, status, response, test.status)
		}
	}
	if len(adapter.created) != 1 || adapter.created[0].ConversationID != chatID || adapter.created[0].Poll.MaxSelections != 1 {
		t.Fatalf("create calls = %+v", adapter.created)
	}
	if len(adapter.voted) != 2 || adapter.voted[0].PollMessageID != "remote-poll" || adapter.voted[0].PollAuthor != "+15550001" ||
		!slices.Equal(adapter.voted[0].OptionNames, []string{"Saturday"}) || len(adapter.voted[1].OptionNames) != 0 {
		t.Fatalf("vote calls = %+v", adapter.voted)
	}
	status := httptest.NewRecorder()
	handler.ServeHTTP(status, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/status", nil))
	var report struct {
		Capabilities map[string]map[string]bool `json:"capabilities"`
	}
	if err := json.Unmarshal(status.Body.Bytes(), &report); err != nil || !report.Capabilities["whatsapp"]["polls"] {
		t.Fatalf("legacy poll capability missing: %s, error = %v", status.Body, err)
	}
	timeline := httptest.NewRecorder()
	handler.ServeHTTP(timeline, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/conversations/"+chatID+"/messages", nil))
	var messages []*db.Message
	if err := json.Unmarshal(timeline.Body.Bytes(), &messages); err != nil || len(messages) != 1 || messages[0].Poll == nil || messages[0].Poll.Question != "Which day?" {
		t.Fatalf("legacy poll timeline = %s, error = %v", timeline.Body, err)
	}
}
