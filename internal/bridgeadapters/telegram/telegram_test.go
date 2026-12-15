package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/ingest"
)

func TestTelegramMessageScope(t *testing.T) {
	r := &run{self: &tg.User{ID: 1}}
	entities := tg.Entities{
		Users: map[int64]*tg.User{2: {ID: 2, FirstName: "Alice"}},
		Chats: map[int64]*tg.Chat{2: {ID: 2, Title: "Friends"}},
		Channels: map[int64]*tg.Channel{
			2: {ID: 2, Title: "Book club", Megagroup: true},
			3: {ID: 3, Title: "News", Broadcast: true},
			4: {ID: 4, Title: "Topics", Megagroup: true, Forum: true},
		},
	}
	message := tg.Message{ID: 7, Date: 1_800_000_000, Message: "example", PeerID: &tg.PeerUser{UserID: 2}}
	update, ok := r.messageUpdate(entities, &message, "message", 10)
	if !ok || update.PeerName != "Alice" || update.MessageID != 7 {
		t.Fatalf("direct update = %+v, %v", update, ok)
	}
	for name, mutate := range map[string]func(*tg.Message){
		"protected": func(m *tg.Message) { m.Noforwards = true },
		"expiring":  func(m *tg.Message) { m.TTLPeriod = 60 },
		"broadcast": func(m *tg.Message) { m.PeerID = &tg.PeerChannel{ChannelID: 3} },
		"forum":     func(m *tg.Message) { m.PeerID = &tg.PeerChannel{ChannelID: 4} },
		"media":     func(m *tg.Message) { m.Media = &tg.MessageMediaPhoto{} },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := message
			mutate(&candidate)
			if got, ok := r.messageUpdate(entities, &candidate, "message", 10); ok {
				t.Fatalf("unsupported content reached ingest: %+v", got)
			}
		})
	}
	message.FromID = &tg.PeerUser{UserID: 2}
	message.PeerID = &tg.PeerChat{ChatID: 2}
	if got, ok := r.messageUpdate(entities, &message, "message", 10); !ok || got.PeerKind != "chat" || got.PeerName != "Friends" || got.SenderName != "Alice" {
		t.Fatalf("basic group update = %+v, %v", got, ok)
	}
	message.PeerID = &tg.PeerChannel{ChannelID: 2}
	if got, ok := r.messageUpdate(entities, &message, "message", 10); !ok || got.PeerKind != "channel" || got.PeerName != "Book club" || got.SenderID != "user:2" {
		t.Fatalf("supergroup update = %+v, %v", got, ok)
	}
}

type telegramTestInvoker func(bin.Encoder, bin.Decoder)

func (f telegramTestInvoker) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	f(input, output)
	return nil
}

type telegramHistorySink struct {
	bridge.ConnectionSink
	updates []ingest.TelegramUpdate
}

func (s *telegramHistorySink) AppendHistoryIngress(_ context.Context, record bridge.RawIngressRecord) error {
	var update ingest.TelegramUpdate
	if err := json.Unmarshal(record.Payload, &update); err != nil {
		return err
	}
	s.updates = append(s.updates, update)
	return nil
}

func TestTelegramDiscoversGroupsAcrossPagesAndArchive(t *testing.T) {
	ctx := context.Background()
	sink := &telegramHistorySink{}
	state := updates.NewFileStorage(filepath.Join(t.TempDir(), "updates.json"))
	if err := state.SetState(ctx, 1, updates.State{Pts: 1}); err != nil {
		t.Fatal(err)
	}
	r := &run{self: &tg.User{ID: 1}, sink: sink, state: state}
	news := &tg.PeerChannel{ChannelID: 7}
	basic := &tg.PeerChat{ChatID: 8}
	archived := &tg.PeerChannel{ChannelID: 8}
	var pages, histories int
	api := tg.NewClient(telegramTestInvoker(func(input bin.Encoder, output bin.Decoder) {
		switch req := input.(type) {
		case *tg.MessagesGetDialogsRequest:
			pages++
			folder, ok := req.GetFolderID()
			if !ok {
				t.Fatal("dialog page did not specify a folder")
			}
			var result tg.MessagesDialogsClass
			switch {
			case folder == 0 && req.OffsetID == 0:
				result = &tg.MessagesDialogsSlice{Count: 2,
					Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: news, TopMessage: 5}},
					Chats:    []tg.ChatClass{&tg.Channel{ID: 7, Broadcast: true, Title: "News"}},
					Messages: []tg.MessageClass{&tg.Message{ID: 5, Date: 100, PeerID: news, Message: "News post"}},
				}
			case folder == 0 && req.OffsetID == 5:
				result = &tg.MessagesDialogs{Dialogs: []tg.DialogClass{&tg.Dialog{Peer: basic}},
					Chats: []tg.ChatClass{&tg.Chat{ID: 8, Title: "Empty group"}}}
			case folder == 1 && req.OffsetID == 0:
				result = &tg.MessagesDialogs{
					Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: archived, TopMessage: 5}},
					Chats:    []tg.ChatClass{&tg.Channel{ID: 8, AccessHash: 321, Megagroup: true, Title: "Archived group"}},
					Messages: []tg.MessageClass{&tg.Message{ID: 5, Date: 90, PeerID: archived, Message: "Archived message"}},
				}
			default:
				t.Fatalf("unexpected dialog page: %+v", req)
			}
			output.(*tg.MessagesDialogsBox).Dialogs = result
		case *tg.MessagesGetHistoryRequest:
			histories++
			if peer, ok := req.Peer.(*tg.InputPeerChat); !ok || peer.ChatID != 8 || req.Limit != recentMessageLimit {
				t.Fatalf("unexpected history request: %+v", req)
			}
			output.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{}
		default:
			t.Fatalf("unexpected RPC %T", input)
		}
	}))
	if err := r.syncRecent(ctx, api); err != nil {
		t.Fatal(err)
	}
	if pages != 3 || histories != 1 || len(sink.updates) != 3 {
		t.Fatalf("sync made %d dialog and %d history requests, recorded %+v", pages, histories, sink.updates)
	}
	if first, second, last := sink.updates[0], sink.updates[1], sink.updates[2]; first.Kind != "conversation" || first.PeerName != "Empty group" || first.PeerKind != "chat" ||
		second.Kind != "conversation" || second.PeerName != "Archived group" || second.PeerKind != "channel" ||
		last.Kind != "message" || last.Body != "Archived message" {
		t.Fatalf("unexpected group updates: %+v", sink.updates)
	}
}

func TestTelegramAccountBindingSurvivesAdapterRestart(t *testing.T) {
	dir := t.TempDir()
	a, err := New(dir, 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.bindUser(77); err != nil {
		t.Fatal(err)
	}
	afterRestart, err := New(dir, 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := afterRestart.bindUser(78); !errors.Is(err, errWrongUser) {
		t.Fatalf("switching the attached user = %v", err)
	}
	if err := afterRestart.bindUser(77); err != nil {
		t.Fatal(err)
	}
}

func TestTelegramSendIDIsStableAndMatchesOnlyTheRequestedUpdate(t *testing.T) {
	first := sendRandomID("stable-outbox-request")
	if first == 0 || first != sendRandomID("stable-outbox-request") || first == sendRandomID("other-outbox-request") {
		t.Fatal("Telegram random ID did not preserve outbox request identity")
	}
	response := &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateMessageID{RandomID: first + 2, ID: 16},
		&tg.UpdateMessageID{RandomID: first, ID: 17},
	}}
	if id := sentMessageID(response, first); id != 17 {
		t.Fatalf("Telegram returned message ID %d, want 17", id)
	}
}
