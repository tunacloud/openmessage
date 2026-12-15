package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/bridgeadapters/scripted"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/ingest"
	"github.com/maxghenis/openmessage/internal/migration"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/tools"
	"github.com/maxghenis/openmessage/internal/v2read"
	"github.com/maxghenis/openmessage/internal/web"
	"github.com/rs/zerolog"
)

func TestTelegramCredentialsActivateInEitherStore(t *testing.T) {
	t.Setenv("OPENMESSAGES_TELEGRAM_API_ID", "")
	t.Setenv("OPENMESSAGES_TELEGRAM_API_HASH", "")
	dir := t.TempDir()
	events := web.NewEventBroker()
	store, err := db.New(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	legacy, err := initTelegram(nil, store, dir, events, func(bool) {})
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.stop()
	if status := legacy.status(); status.Ready || !status.CanConfigure || status.CredentialsConfigured {
		t.Fatalf("unconfigured legacy Telegram status = %+v", status)
	}
	if err := legacy.configure("12345", "test-hash"); err != nil {
		t.Fatal(err)
	}
	if status := legacy.status(); !status.Ready || status.State != bridge.StateUnpaired || !status.CredentialsConfigured {
		t.Fatalf("configured legacy Telegram status = %+v", status)
	}
	info, err := os.Stat(filepath.Join(dir, "telegram", "api.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("saved Telegram credential permissions: %v, %v", info, err)
	}
	stack, err := newV2Stack(v2StackDeps{DataDir: dir, Logger: zerolog.Nop()})
	if err != nil {
		t.Fatal(err)
	}
	defer stack.Store.Close()
	primary, err := initTelegram(stack, store, dir, events, func(bool) {})
	if err != nil {
		t.Fatal(err)
	}
	defer primary.stop()
	if status := primary.status(); !status.Ready || status.State != bridge.StateUnpaired || !status.CanConfigure {
		t.Fatalf("configured v2 Telegram status = %+v", status)
	}
	if err := primary.configure("12346", "corrected-hash"); err != nil {
		t.Fatal(err)
	}
	if !stack.Registry.Capabilities(bridge.TelegramAccountID).TextSend {
		t.Fatal("Telegram send capability was not registered")
	}
}

type telegramTestReader struct {
	request bridge.ReadReceiptRequest
}

func (reader *telegramTestReader) MarkRead(_ context.Context, req bridge.ReadReceiptRequest) error {
	reader.request = req
	return nil
}

func TestTelegramLegacyInboxAndSends(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "messages.db")
	store, err := db.New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	now := time.Now()
	sink := telegramLegacy{store: store, events: web.NewEventBroker()}
	adapter := scripted.New(bridge.TelegramAccountID, bridge.PlatformTelegram)
	reader := &telegramTestReader{}
	send := func(ctx context.Context, id, body, reply, key, draft string) (*db.Message, error) {
		return sink.send(ctx, adapter, id, body, reply, key, draft)
	}
	api := web.APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, web.APIOptions{
		Telegram: &web.TelegramOptions{
			LegacySend: send,
			LegacyMarkRead: func(ctx context.Context, id string) error {
				return sink.markRead(ctx, reader, id)
			},
		},
	})
	request := func(method, path, body string, wantStatus int) string {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:45678"
		api.ServeHTTP(w, req)
		if w.Code != wantStatus {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, wantStatus, w.Body)
		}
		return w.Body.String()
	}
	project := func(update ingest.TelegramUpdate, history bool) {
		t.Helper()
		record, err := update.Ingress(bridge.StartRequest{AccountID: bridge.TelegramAccountID}, history)
		if err != nil {
			t.Fatal(err)
		}
		appendRecord := sink.AppendIngress
		if history {
			appendRecord = sink.AppendHistoryIngress
		}
		if err := appendRecord(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	const chatID = "telegram:user:202"
	const privateText = "private Telegram message"
	const editedText = "private Telegram revision"
	message := ingest.TelegramUpdate{Kind: "message", SelfID: 101, PeerID: 202, PeerName: "Telegram test contact",
		MessageID: 77, Body: privateText, Date: now.Add(-time.Minute).Unix()}
	edit := message
	edit.Kind, edit.Body, edit.Date = "edit", editedText, now.Unix()
	project(edit, false)
	project(message, true)
	project(message, false)
	checkUnread := func(want int) {
		t.Helper()
		chat, err := store.GetConversation(chatID)
		if err != nil || chat.UnreadCount != want {
			t.Fatalf("chat = %+v, %v, want %d unread", chat, err, want)
		}
	}
	checkUnread(1)
	inbox := request(http.MethodGet, "/api/search/messages?q=revision", "", 200)
	if !strings.Contains(inbox, editedText) {
		t.Fatalf("local inbox did not return Telegram content: %s", inbox)
	}
	request(http.MethodPost, "/api/mark-read", `{"conversation_id":"telegram:user:202"}`, 200)
	if got := reader.request; len(got.Messages) != 1 || got.Messages[0].RemoteID != "77" || got.Conversation.RemoteID != "user:202" {
		t.Fatalf("Telegram mark read sent %+v", got)
	}
	read := message
	read.Kind, read.MessageID = "read", 76
	project(read, true)
	project(message, true)
	checkUnread(0)

	server := mcpserver.NewMCPServer("openmessage-test", "test")
	tools.Register(server, &app.App{Store: store, TelegramSend: send})
	call := func(name string, args map[string]any) string {
		t.Helper()
		req := mcp.CallToolRequest{}
		req.Params.Arguments = args
		result, err := server.GetTool(name).Handler(ctx, req)
		if err != nil || result.IsError {
			t.Fatalf("%s: %+v, %v", name, result, err)
		}
		response, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		return string(response)
	}
	if result := call("list_conversations", map[string]any{"source_platform": "telegram"}); !strings.Contains(result, chatID) {
		t.Fatalf("Telegram chat cannot be selected: %s", result)
	}
	for name, args := range map[string]map[string]any{
		"get_conversation":          {"conversation_id": chatID},
		"get_messages":              {},
		"search_messages":           {"query": "revision"},
		"get_person_messages":       {"name": message.PeerName},
		"get_person_messages_range": {"name": message.PeerName, "after": "2024-01-01", "before": "2100-01-01"},
		"conversation_stats":        {"conversation_id": chatID},
		"person_stats":              {"name": message.PeerName},
	} {
		result := call(name, args)
		if strings.Contains(result, privateText) || strings.Contains(result, editedText) {
			t.Fatalf("%s returned Telegram content: %s", name, result)
		}
	}

	adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "80", AcceptedAt: now})
	payload := `{"conversation_id":"telegram:user:202","message":"reply from the inbox","reply_to_id":"telegram:77","idempotency_key":"browser-send"}`
	response := request(http.MethodPost, "/api/send", payload, 200)
	if !strings.Contains(response, "telegram:80") || request(http.MethodPost, "/api/send", payload, 200) != response {
		t.Fatalf("unexpected send confirmation: %s", response)
	}
	adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "81", AcceptedAt: now})
	args := map[string]any{"conversation_id": chatID, "message": "reply from MCP", "idempotency_key": "agent-send"}
	for i := 0; i < 2; i++ {
		if result := call("send_to_conversation", args); !strings.Contains(result, "telegram:81") || strings.Contains(result, "reply from MCP") {
			t.Fatalf("unexpected MCP send result: %s", result)
		}
	}
	adapter.EnqueueTextError(bridge.OpError{Operation: "send", Class: bridge.FailureTransient, Dispatch: bridge.DispatchUncertain})
	for i := 0; i < 2; i++ {
		if _, err := send(ctx, chatID, "ambiguous send", "", "uncertain", ""); !errors.Is(err, app.ErrTelegramSendUnconfirmed) {
			t.Fatalf("ambiguous send returned %v", err)
		}
	}
	got := adapter.TextRequests()
	if len(got) != 3 || got[0].ReplyTo == nil || got[0].ReplyTo.RemoteID != "77" || got[1].Conversation.RemoteID != "user:202" {
		t.Fatalf("unexpected Telegram requests: %+v", got)
	}
	const groupID = "telegram:channel:202"
	group := ingest.TelegramUpdate{Kind: "conversation", SelfID: 101, PeerKind: "channel", PeerID: 202, PeerName: "Weekend plans"}
	project(group, true)
	if chat, err := store.GetConversation(groupID); err != nil || !chat.IsGroup || chat.Name != group.PeerName {
		t.Fatalf("empty Telegram group = %+v, %v", chat, err)
	}
	if list := request(http.MethodGet, "/api/conversations", "", 200); !strings.Contains(list, groupID) {
		t.Fatalf("group missing from inbox: %s", list)
	}
	group.Kind, group.MessageID, group.Body, group.Date = "message", 77, "Group message", now.Unix()
	group.SenderID, group.SenderName = "user:203", "Sam"
	project(group, true)
	const groupMessageID = "telegram:channel:202:77"
	if msg, err := store.GetMessageByID(groupMessageID); err != nil || msg == nil || msg.SenderName != "Sam" {
		t.Fatalf("Telegram group message = %+v, %v", msg, err)
	}
	request(http.MethodPost, "/api/mark-read", `{"conversation_id":"telegram:channel:202"}`, 200)
	if route := reader.request.Conversation; route.RemoteID != "channel:202" || route.Kind != "group" {
		t.Fatalf("group read route = %+v", route)
	}
	adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "80", AcceptedAt: now})
	groupReply := `{"conversation_id":"telegram:channel:202","message":"Group reply","reply_to_id":"telegram:channel:202:77","idempotency_key":"group-reply"}`
	if result := request(http.MethodPost, "/api/send", groupReply, 200); !strings.Contains(result, "telegram:channel:202:80") {
		t.Fatalf("group reply = %s", result)
	}
	if sends := adapter.TextRequests(); len(sends) != 4 || sends[3].Conversation.Kind != "group" || sends[3].ReplyTo == nil || sends[3].ReplyTo.RemoteID != "77" {
		t.Fatalf("group send request = %+v", sends)
	}
	project(ingest.TelegramUpdate{Kind: "delete", MessageID: 77}, false)
	project(message, true)
	if deleted, err := store.GetMessageByID("telegram:77"); err != nil || deleted != nil {
		t.Fatalf("deleted message restored after replay: %+v, %v", deleted, err)
	}
	if msg, err := store.GetMessageByID(groupMessageID); err != nil || msg == nil || msg.Body != group.Body {
		t.Fatalf("direct deletion touched group message: %+v, %v", msg, err)
	}
	checkUnread(0)

	staged := filepath.Join(dir, "telegram-v2.sqlite3")
	report, err := migration.Transform(ctx, migration.Options{
		SourcePath: path, TempStorePath: staged, TempBlobPath: filepath.Join(dir, "blobs"),
		TargetPath: filepath.Join(dir, "target"), TargetStorePath: filepath.Join(dir, "target", "store.sqlite3"),
		Check: true,
	})
	if err != nil {
		t.Fatalf("migrate Telegram chat: %v (%+v)", err, report)
	}
	migrated, err := sqlite.Open(staged)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	if _, err := migrated.GetConversationByRemote(bridge.TelegramAccountID, "user:202"); err != nil {
		t.Fatalf("find migrated Telegram chat: %v", err)
	}
	if chat, err := migrated.GetConversationByRemote(bridge.TelegramAccountID, "channel:202"); err != nil || chat.Kind != sqlite.ConversationKindGroup {
		t.Fatalf("migrated Telegram group = %+v, %v", chat, err)
	}
}

func TestTelegramV2InboxAndMCPSend(t *testing.T) {
	stack, err := newV2Stack(v2StackDeps{DataDir: t.TempDir(), Logger: zerolog.Nop()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	adapter := scripted.New(bridge.TelegramAccountID, bridge.PlatformTelegram)
	if err := stack.RegisterAdapter(adapter); err != nil {
		stack.Store.Close()
		t.Fatal(err)
	}
	stop := stack.Start(ctx, nil, web.NewEventBroker(), true)
	t.Cleanup(stop)
	waitR5(t, "Telegram ingest worker", stack.worker.Running)
	now := time.Now()
	if _, err := stack.Store.EnsureLocalInstallationDevice(ctx, sqlite.Device{
		DeviceID: "telegram-local", AccountID: bridge.TelegramAccountID, Kind: sqlite.DeviceKindLocalInstallation,
		State: sqlite.DeviceStateActive, IsCurrent: true, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	appendUpdate := func(update ingest.TelegramUpdate, history bool) {
		t.Helper()
		record, err := update.Ingress(bridge.StartRequest{AccountID: bridge.TelegramAccountID, Generation: 1}, history)
		if err != nil {
			t.Fatal(err)
		}
		if history {
			err = stack.Sink.AppendHistoryIngress(ctx, record)
		} else {
			err = stack.Sink.AppendIngress(ctx, record)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := stack.worker.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		if got := stack.Counters.Snapshot(bridge.TelegramAccountID).Quarantined; got != 0 {
			t.Fatalf("Telegram frames quarantined: %d", got)
		}
	}
	message := ingest.TelegramUpdate{
		Kind: "message", SelfID: 101, PeerID: 202, PeerName: "Telegram test contact",
		MessageID: 77, Body: "private Telegram history", Date: now.Add(-time.Minute).Unix(),
	}
	appendUpdate(message, true)
	conversation, err := stack.Store.GetConversationByRemote(bridge.TelegramAccountID, "user:202")
	if err != nil {
		t.Fatal(err)
	}
	reads := v2read.New(stack.Store)
	group := ingest.TelegramUpdate{Kind: "conversation", SelfID: 101, PeerKind: "channel", PeerID: 202, PeerName: "Weekend plans"}
	appendUpdate(group, true)
	group.PeerName = "Sunday plans"
	appendUpdate(group, true)
	groupChat, err := stack.Store.GetConversationByRemote(bridge.TelegramAccountID, "channel:202")
	if err != nil || groupChat.Kind != sqlite.ConversationKindGroup || groupChat.Title != group.PeerName {
		t.Fatalf("empty Telegram group = %+v, %v", groupChat, err)
	}
	group.Kind, group.MessageID, group.Body, group.Date = "message", 77, "Group message", now.Unix()
	group.SenderID, group.SenderName = "user:203", "Sam"
	appendUpdate(group, true)
	if got, err := reads.GetMessagesByConversation(groupChat.ConversationID, 10); err != nil || len(got) != 1 || got[0].SenderName != "Sam" {
		t.Fatalf("Telegram group history = %+v, %v", got, err)
	}
	checkInbox := func(body string, unread int) {
		t.Helper()
		messages, err := reads.GetMessagesByConversation(conversation.ConversationID, 10)
		if err != nil || len(messages) != 1 || messages[0].Body != body {
			t.Fatalf("inbox = %+v, %v, want %q", messages, err, body)
		}
		chat, err := reads.GetConversation(conversation.ConversationID)
		if err != nil || chat.UnreadCount != unread || chat.SourcePlatform != "telegram" {
			t.Fatalf("conversation = %+v, %v, want Telegram with %d unread", chat, err, unread)
		}
	}
	checkInbox(message.Body, 1)
	appendUpdate(ingest.TelegramUpdate{Kind: "read", SelfID: 101, PeerID: 202, MessageID: 80, PTS: 1}, false)
	checkInbox(message.Body, 0)
	edit := message
	edit.Kind, edit.Body, edit.PTS = "edit", "private Telegram edit", 2
	appendUpdate(edit, false)
	appendUpdate(message, false)
	checkInbox(edit.Body, 0)

	server := mcpserver.NewMCPServer("openmessage-test", "test")
	tools.RegisterWithOptions(server, &app.App{}, tools.Options{
		Reads: v2read.NewForMCP(stack.Store), V2Primary: true, V2: mcpV2Dependencies(stack)[0],
	})
	call := func(name string, args map[string]any) string {
		t.Helper()
		request := mcp.CallToolRequest{}
		request.Params.Arguments = args
		result, err := server.GetTool(name).Handler(ctx, request)
		if err != nil || result.IsError {
			t.Fatalf("%s: %+v, %v", name, result, err)
		}
		response, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		return string(response)
	}
	if result := call("list_conversations", map[string]any{"source_platform": "telegram"}); !strings.Contains(result, conversation.ConversationID) {
		t.Fatalf("Telegram chat cannot be selected: %s", result)
	}
	for name, args := range map[string]map[string]any{
		"get_conversation": {"conversation_id": conversation.ConversationID},
		"get_messages":     {},
		"search_messages":  {"query": "Telegram edit"},
	} {
		result := call(name, args)
		if strings.Contains(result, edit.Body) || strings.Contains(result, message.Body) {
			t.Fatalf("%s returned Telegram content: %s", name, result)
		}
	}
	appendUpdate(ingest.TelegramUpdate{Kind: "delete", MessageID: 77, PTS: 3}, false)
	appendUpdate(message, false)
	if got, err := reads.GetMessagesByConversation(conversation.ConversationID, 10); err != nil || len(got) != 0 {
		t.Fatalf("deleted message returned after replay: %+v, %v", got, err)
	}
	if got, err := reads.GetMessagesByConversation(groupChat.ConversationID, 10); err != nil || len(got) != 1 || got[0].Body != group.Body {
		t.Fatalf("direct deletion touched group history: %+v, %v", got, err)
	}
	group.Kind = "delete"
	appendUpdate(group, false)
	if got, err := reads.GetMessagesByConversation(groupChat.ConversationID, 10); err != nil || len(got) != 0 {
		t.Fatalf("supergroup deletion did not remove message: %+v, %v", got, err)
	}

	adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "81", AcceptedAt: now})
	args := map[string]any{"conversation_id": conversation.ConversationID, "message": "Requested text", "idempotency_key": "telegram-mcp-example"}
	call("send_to_conversation", args)
	call("send_to_conversation", args)
	requests := adapter.TextRequests()
	if len(requests) != 1 || requests[0].Conversation.RemoteID != "user:202" || requests[0].Body != "Requested text" {
		t.Fatalf("dispatched Telegram requests = %+v", requests)
	}
}
