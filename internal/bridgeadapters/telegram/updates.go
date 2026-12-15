package telegram

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/ingest"
)

const (
	recentDialogLimit  = 30
	recentMessageLimit = 30
)

func (r *run) dispatcher() tg.UpdateDispatcher {
	dispatcher := tg.NewUpdateDispatcher()
	dispatcher.OnNewMessage(func(ctx context.Context, entities tg.Entities, update *tg.UpdateNewMessage) error {
		return r.appendMessage(ctx, entities, update.Message, "message", update.Pts)
	})
	dispatcher.OnEditMessage(func(ctx context.Context, entities tg.Entities, update *tg.UpdateEditMessage) error {
		return r.appendMessage(ctx, entities, update.Message, "edit", update.Pts)
	})
	dispatcher.OnNewChannelMessage(func(ctx context.Context, entities tg.Entities, update *tg.UpdateNewChannelMessage) error {
		return r.appendMessage(ctx, entities, update.Message, "message", update.Pts)
	})
	dispatcher.OnEditChannelMessage(func(ctx context.Context, entities tg.Entities, update *tg.UpdateEditChannelMessage) error {
		return r.appendMessage(ctx, entities, update.Message, "edit", update.Pts)
	})
	dispatcher.OnChat(func(ctx context.Context, entities tg.Entities, update *tg.UpdateChat) error {
		peer := peerRef{kind: "chat", id: update.ChatID}
		return r.appendGroup(ctx, peer, r.group(peer, entities), false)
	})
	dispatcher.OnChannel(func(ctx context.Context, entities tg.Entities, update *tg.UpdateChannel) error {
		peer := peerRef{kind: "channel", id: update.ChannelID}
		return r.appendGroup(ctx, peer, r.group(peer, entities), false)
	})
	dispatcher.OnDeleteMessages(func(ctx context.Context, _ tg.Entities, update *tg.UpdateDeleteMessages) error {
		return r.deleteMessages(ctx, peerRef{}, update.Messages, update.Pts)
	})
	dispatcher.OnDeleteChannelMessages(func(ctx context.Context, entities tg.Entities, update *tg.UpdateDeleteChannelMessages) error {
		peer := peerRef{kind: "channel", id: update.ChannelID}
		if r.group(peer, entities).title == "" {
			return nil
		}
		return r.deleteMessages(ctx, peer, update.Messages, update.Pts)
	})
	dispatcher.OnReadHistoryInbox(func(ctx context.Context, _ tg.Entities, update *tg.UpdateReadHistoryInbox) error {
		peer := telegramPeer(update.Peer)
		if peer.kind == "channel" {
			return nil
		}
		return r.recordRead(ctx, peer, update.MaxID, update.Pts)
	})
	dispatcher.OnReadChannelInbox(func(ctx context.Context, entities tg.Entities, update *tg.UpdateReadChannelInbox) error {
		peer := peerRef{kind: "channel", id: update.ChannelID}
		if !r.group(peer, entities).text {
			return nil
		}
		return r.recordRead(ctx, peer, update.MaxID, update.Pts)
	})
	dispatcher.OnUserTyping(func(ctx context.Context, entities tg.Entities, update *tg.UpdateUserTyping) error {
		if update.TopMsgID != 0 || update.UserID == r.self.ID {
			return nil
		}
		_, typing := update.Action.(*tg.SendMessageTypingAction)
		_, cancelled := update.Action.(*tg.SendMessageCancelAction)
		if !typing && !cancelled {
			return nil
		}
		return r.sink.EmitEphemeral(ctx, bridge.EphemeralEvent{
			AccountID: r.request.AccountID, Generation: r.request.Generation,
			Typing: &bridge.TypingEvent{
				RemoteConversationID: ingest.TelegramUserID(update.UserID),
				Actor:                bridge.IdentityRef{Raw: ingest.TelegramUserID(update.UserID), Name: displayName(entities.Users[update.UserID])},
				Typing:               typing, ExpiresAt: time.Now().Add(6 * time.Second),
			},
		})
	})
	return dispatcher
}

type peerRef struct {
	kind string
	id   int64
}

func telegramPeer(peer tg.PeerClass) peerRef {
	switch peer := peer.(type) {
	case *tg.PeerUser:
		return peerRef{id: peer.UserID}
	case *tg.PeerChat:
		return peerRef{kind: "chat", id: peer.ChatID}
	case *tg.PeerChannel:
		return peerRef{kind: "channel", id: peer.ChannelID}
	default:
		return peerRef{}
	}
}

func (p peerRef) remoteID() string { return ingest.TelegramPeerID(p.kind, p.id) }

type groupInfo struct {
	title string
	text  bool
}

// Live updates can omit entities. Use the last known group type and title
// when Telegram provides no full entity for this peer.
func (r *run) group(peer peerRef, entities tg.Entities) groupInfo {
	var info groupInfo
	switch peer.kind {
	case "chat":
		chat := entities.Chats[peer.id]
		if chat != nil {
			if !chat.Left && !chat.Deactivated && chat.MigratedTo == nil {
				info = groupInfo{title: chat.Title, text: !chat.Noforwards}
			}
			r.rememberGroup(peer, info)
			return info
		}
	case "channel":
		channel := entities.Channels[peer.id]
		if channel != nil && !channel.Min {
			if !channel.Left && !channel.Broadcast && !channel.Monoforum && (channel.Megagroup || channel.Gigagroup) {
				info = groupInfo{title: channel.Title, text: !channel.Noforwards && !channel.Forum}
			}
			r.rememberGroup(peer, info)
			return info
		}
	}
	r.groupsMu.RLock()
	defer r.groupsMu.RUnlock()
	return r.groups[peer]
}

func (r *run) rememberGroup(peer peerRef, info groupInfo) {
	r.groupsMu.Lock()
	defer r.groupsMu.Unlock()
	if r.groups == nil {
		r.groups = make(map[peerRef]groupInfo)
	}
	r.groups[peer] = info
}

func (r *run) appendGroup(ctx context.Context, peer peerRef, info groupInfo, history bool) error {
	if info.title == "" {
		return nil
	}
	return r.append(ctx, ingest.TelegramUpdate{
		Kind: "conversation", SelfID: r.self.ID, PeerKind: peer.kind, PeerID: peer.id,
		PeerName: info.title, Date: time.Now().Unix(),
	}, history)
}

func (r *run) deleteMessages(ctx context.Context, peer peerRef, ids []int, pts int) error {
	for _, id := range ids {
		if err := r.append(ctx, ingest.TelegramUpdate{
			Kind: "delete", SelfID: r.self.ID, PeerKind: peer.kind, PeerID: peer.id, MessageID: id, PTS: pts,
		}, false); err != nil {
			return err
		}
	}
	return nil
}

func (r *run) recordRead(ctx context.Context, peer peerRef, maxID, pts int) error {
	if peer.id <= 0 || maxID <= 0 {
		return nil
	}
	return r.append(ctx, ingest.TelegramUpdate{
		Kind: "read", SelfID: r.self.ID, PeerKind: peer.kind, PeerID: peer.id, MessageID: maxID, PTS: pts,
	}, false)
}

func (r *run) syncRecent(ctx context.Context, api *tg.Client) error {
	recent := make([]dialogs.Elem, 0, recentDialogLimit)
	for _, folder := range []int{0, 1} {
		pages := dialogs.NewIterator(dialogs.QueryFunc(func(ctx context.Context, offset dialogs.Request) (tg.MessagesDialogsClass, error) {
			request := &tg.MessagesGetDialogsRequest{
				Limit: offset.Limit, OffsetID: offset.OffsetID, OffsetDate: offset.OffsetDate, OffsetPeer: offset.OffsetPeer,
			}
			request.SetFolderID(folder)
			return api.MessagesGetDialogs(ctx, request)
		}), 100)
		for pages.Next(ctx) {
			item := pages.Value()
			dialog, ok := item.Dialog.(*tg.Dialog)
			if !ok {
				continue
			}
			peer := telegramPeer(dialog.Peer)
			entities := dialogEntities(item)
			if peer.kind != "" {
				info := r.group(peer, entities)
				if info.title == "" {
					continue
				}
				if err := r.appendGroup(ctx, peer, info, true); err != nil {
					return err
				}
				if channel := entities.Channels[peer.id]; peer.kind == "channel" && channel != nil && !channel.Min && channel.AccessHash != 0 {
					if err := r.state.SetChannelAccessHash(ctx, r.self.ID, peer.id, channel.AccessHash); err != nil {
						return err
					}
					if info.text && dialog.Pts > 0 {
						if err := r.manager.TrackChannel(ctx, peer.id, channel.AccessHash, dialog.Pts); err != nil {
							return err
						}
					}
				}
				if !info.text {
					continue
				}
			}
			if folder == 0 && len(recent) < recentDialogLimit {
				recent = append(recent, item)
			} else if latest, ok := item.Last.(*tg.Message); peer.kind != "" && ok {
				// The dialog page includes its latest message, even when the
				// dialog is outside the bounded history backfill.
				if err := r.appendHistory(ctx, dialog, entities, []tg.MessageClass{latest}); err != nil {
					return err
				}
			}
		}
		if err := pages.Err(); err != nil {
			return err
		}
	}
	for _, item := range recent {
		dialog := item.Dialog.(*tg.Dialog)
		peer := telegramPeer(dialog.Peer)
		entities := dialogEntities(item)
		if peer.kind == "" {
			if !supportedUser(entities.Users[peer.id]) {
				continue
			}
			if err := r.rememberUser(ctx, entities.Users[peer.id]); err != nil {
				return err
			}
		}
		input, err := r.inputPeer(ctx, peer.remoteID())
		if err != nil {
			// A partial entity may lack the access hash needed for history.
			continue
		}
		result, err := api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: input, Limit: recentMessageLimit})
		if tgerr.Is(err, "PEER_ID_INVALID", "USER_DEACTIVATED", "CHANNEL_PRIVATE", "CHANNEL_INVALID", "CHAT_ID_INVALID") {
			continue
		}
		if err != nil {
			return err
		}
		if history, ok := result.AsModified(); ok {
			historyEntities := tg.EntitiesFrom(history.GetUsers(), history.GetChats())
			if peer.kind == "" && historyEntities.Users[peer.id] == nil {
				historyEntities.Users[peer.id] = entities.Users[peer.id]
			}
			if err := r.appendHistory(ctx, dialog, historyEntities, history.GetMessages()); err != nil {
				return err
			}
		}
	}
	return nil
}

func dialogEntities(item dialogs.Elem) tg.Entities {
	return tg.Entities{Users: item.Entities.Users(), Chats: item.Entities.Chats(), Channels: item.Entities.Channels()}
}

func (r *run) appendHistory(ctx context.Context, dialog *tg.Dialog, entities tg.Entities, messages []tg.MessageClass) error {
	peer := telegramPeer(dialog.Peer)
	var lastReadID int
	var lastReadDate int64
	for i := len(messages) - 1; i >= 0; i-- {
		update, ok := r.messageUpdate(entities, messages[i], "message", 0)
		if !ok || update.PeerID != peer.id || update.PeerKind != peer.kind {
			continue
		}
		if err := r.append(ctx, update, true); err != nil {
			return err
		}
		if update.MessageID <= dialog.ReadInboxMaxID && update.MessageID > lastReadID {
			lastReadID, lastReadDate = update.MessageID, update.Date
		}
	}
	if lastReadID == 0 {
		return nil
	}
	return r.append(ctx, ingest.TelegramUpdate{
		Kind: "read", SelfID: r.self.ID, PeerKind: peer.kind, PeerID: peer.id, MessageID: lastReadID, Date: lastReadDate,
	}, true)
}

func (r *run) appendMessage(ctx context.Context, entities tg.Entities, message tg.MessageClass, kind string, pts int) error {
	update, ok := r.messageUpdate(entities, message, kind, pts)
	if !ok {
		if service, ok := message.(*tg.MessageService); ok {
			if peer := telegramPeer(service.PeerID); peer.kind != "" {
				return r.appendGroup(ctx, peer, r.group(peer, entities), false)
			}
		}
		return nil
	}
	if update.PeerKind == "" {
		if err := r.rememberUser(ctx, entities.Users[update.PeerID]); err != nil {
			return err
		}
	}
	return r.append(ctx, update, false)
}

func (r *run) messageUpdate(entities tg.Entities, message tg.MessageClass, kind string, pts int) (ingest.TelegramUpdate, bool) {
	msg, ok := message.(*tg.Message)
	if !ok || msg.ID <= 0 || forumReply(msg.ReplyTo) {
		return ingest.TelegramUpdate{}, false
	}
	peer := telegramPeer(msg.PeerID)
	if peer.id <= 0 {
		return ingest.TelegramUpdate{}, false
	}
	update := ingest.TelegramUpdate{
		Kind: kind, SelfID: r.self.ID, PeerID: peer.id, PeerKind: peer.kind,
		MessageID: msg.ID, Date: int64(msg.Date), PTS: pts,
	}
	if kind == "edit" && msg.EditDate > 0 {
		update.Date = int64(msg.EditDate)
	}
	if peer.kind == "" {
		user := entities.Users[peer.id]
		if !supportedUser(user) {
			return ingest.TelegramUpdate{}, false
		}
		update.PeerName = displayName(user)
		if peer.id == r.self.ID {
			update.PeerName = "Saved Messages"
		}
	} else {
		info := r.group(peer, entities)
		if !info.text {
			return ingest.TelegramUpdate{}, false
		}
		update.PeerName = info.title
		if sender := telegramPeer(msg.FromID); sender.id > 0 {
			update.SenderID = sender.remoteID()
			switch sender.kind {
			case "":
				update.SenderName = displayName(entities.Users[sender.id])
			case "channel":
				if channel := entities.Channels[sender.id]; channel != nil {
					update.SenderName = channel.Title
				} else if sender == peer {
					update.SenderName = info.title
				}
			}
		}
	}
	if msg.Noforwards || msg.TTLPeriod > 0 || msg.Message == "" || !textMedia(msg.Media) {
		if kind == "edit" {
			update.Kind = "delete"
			return update, true
		}
		return ingest.TelegramUpdate{}, false
	}
	update.Body, update.Outgoing = msg.Message, msg.Out
	if reply, ok := msg.ReplyTo.(*tg.MessageReplyHeader); ok && reply.ReplyToPeerID == nil {
		update.ReplyToID = reply.ReplyToMsgID
	}
	return update, true
}

func forumReply(reply tg.MessageReplyHeaderClass) bool {
	header, ok := reply.(*tg.MessageReplyHeader)
	return ok && header.ForumTopic
}

func textMedia(media tg.MessageMediaClass) bool {
	switch media.(type) {
	case nil, *tg.MessageMediaEmpty, *tg.MessageMediaWebPage:
		return true
	default:
		return false
	}
}

func supportedUser(user *tg.User) bool { return user == nil || !user.BotForumView }

func displayName(user *tg.User) string {
	if user == nil {
		return ""
	}
	if name := strings.TrimSpace(user.FirstName + " " + user.LastName); name != "" {
		return name
	}
	return user.Username
}

func (r *run) rememberUser(ctx context.Context, user *tg.User) error {
	if user == nil || user.Min || user.AccessHash == 0 || user.ID == r.self.ID {
		return nil
	}
	return r.state.SetUserAccessHash(ctx, r.self.ID, user.ID, user.AccessHash)
}

func (r *run) append(ctx context.Context, update ingest.TelegramUpdate, history bool) error {
	record, err := update.Ingress(r.request, history)
	if err != nil {
		return err
	}
	if history {
		sink, ok := r.sink.(bridge.HistoryIngressSink)
		if !ok {
			return errors.New("Telegram history requires a durable history inbox")
		}
		return sink.AppendHistoryIngress(ctx, record)
	}
	return r.sink.AppendIngress(ctx, record)
}
