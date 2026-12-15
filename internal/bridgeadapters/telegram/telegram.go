// Package telegram connects a single personal Telegram account to the v2 bridge.
package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/maxghenis/openmessage/internal/bridge"
)

type Adapter struct {
	appID   int
	appHash string
	dir     string
	legacy  bool

	mu        sync.Mutex
	current   *run
	pairing   PairingStatus
	passwords chan string
}

func New(dataDir string, appID int, appHash string) (*Adapter, error) {
	return newAdapter(dataDir, appID, appHash, false)
}

func NewForLegacy(dataDir string, appID int, appHash string) (*Adapter, error) {
	return newAdapter(dataDir, appID, appHash, true)
}

func newAdapter(dataDir string, appID int, appHash string, legacy bool) (*Adapter, error) {
	if appID <= 0 || appHash == "" {
		return nil, errors.New("Telegram API ID and hash are required")
	}
	dir := filepath.Join(dataDir, "telegram")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create Telegram session directory: %w", err)
	}
	return &Adapter{appID: appID, appHash: appHash, dir: dir, legacy: legacy}, nil
}

func (*Adapter) AccountID() string         { return bridge.TelegramAccountID }
func (*Adapter) Platform() bridge.Platform { return bridge.PlatformTelegram }

func (a *Adapter) Start(ctx context.Context, req bridge.StartRequest, sink bridge.ConnectionSink) (bridge.Run, error) {
	if req.AccountID != a.AccountID() || sink == nil {
		return nil, errors.New("Telegram requires its registered account and a durable inbox")
	}
	if !a.Paired() {
		return nil, bridge.OpError{Class: bridge.FailureUnpaired, Operation: "connect", Fingerprint: "telegram_unpaired"}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.current != nil {
		return nil, errors.New("a Telegram connection is already running")
	}
	runCtx, cancel := context.WithCancel(ctx)
	r := &run{
		ctx: runCtx, cancel: cancel, request: req, sink: sink,
		state: updates.NewFileStorage(a.updatePath()), ready: make(chan struct{}),
		done: make(chan error, 1), stopped: make(chan struct{}),
	}
	a.current = r
	go func() {
		defer cancel()
		err := r.connect(a)
		a.mu.Lock()
		a.current = nil
		a.mu.Unlock()
		if err != nil && runCtx.Err() == nil {
			err = telegramFailure("connect", err)
		}
		r.done <- err
		close(r.done)
		close(r.stopped)
	}()
	return r, nil
}

type run struct {
	ctx      context.Context
	cancel   context.CancelFunc
	request  bridge.StartRequest
	sink     bridge.ConnectionSink
	state    *updates.FileStorage
	client   *telegram.Client
	self     *tg.User
	manager  *updates.Manager
	ready    chan struct{}
	done     chan error
	stopped  chan struct{}
	groupsMu sync.RWMutex
	groups   map[peerRef]groupInfo
}

func (r *run) connect(a *Adapter) error {
	dispatcher := r.dispatcher()
	r.manager = updates.New(updates.Config{
		Handler: dispatcher, Storage: r.state, AccessHasher: r.state,
		BeforeRun: updates.BeforeRunBuffer, StopOnApplyError: true,
		MaxChannelDifferenceConcurrency: 2,
	})
	r.client = a.newClient(sessionFile{path: a.sessionPath()}, r.manager)
	return r.client.Run(r.ctx, func(ctx context.Context) error {
		self, err := r.client.Self(ctx)
		if err != nil {
			return err
		}
		if err := a.checkAccount(self); err != nil {
			return err
		}
		r.self = self

		// Save a checkpoint before the first history request. Live updates that
		// race history are buffered, then replayed after the history is queued.
		if _, found, err := r.state.GetState(ctx, self.ID); err != nil {
			return err
		} else if !found {
			state, err := r.client.API().UpdatesGetState(ctx)
			if err != nil {
				return err
			}
			if err := r.state.SetState(ctx, self.ID, updates.State{
				Pts: state.Pts, Qts: state.Qts, Date: state.Date, Seq: state.Seq,
			}); err != nil {
				return err
			}
		}
		if err := r.syncRecent(ctx, r.client.API()); err != nil {
			return err
		}
		return r.manager.Run(ctx, r.client.API(), self.ID, updates.AuthOptions{
			OnStart: func(context.Context) { close(r.ready) },
		})
	})
}

func (r *run) Ready() <-chan struct{} { return r.ready }
func (r *run) Done() <-chan error     { return r.done }

func (r *run) Stop(ctx context.Context) error {
	r.cancel()
	select {
	case <-r.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *run) Probe(ctx context.Context) (bridge.Liveness, error) {
	if err := r.client.Ping(ctx); err != nil {
		return bridge.Liveness{}, telegramFailure("probe", err)
	}
	return bridge.Liveness{AliveAt: time.Now(), Detail: "telegram"}, nil
}

func (a *Adapter) activeRun() (*run, error) {
	a.mu.Lock()
	r := a.current
	a.mu.Unlock()
	if r != nil {
		select {
		case <-r.ready:
			if r.ctx.Err() == nil {
				return r, nil
			}
		default:
		}
	}
	return nil, bridge.OpError{
		Class: bridge.FailureTransient, Operation: "send", Dispatch: bridge.DispatchNotCalled,
		Fingerprint: "telegram_disconnected", Cause: errors.New("Telegram is disconnected"),
	}
}

func (r *run) inputPeer(ctx context.Context, remoteID string) (tg.InputPeerClass, error) {
	kind, value, _ := strings.Cut(remoteID, ":")
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 {
		return nil, errors.New("invalid Telegram chat ID")
	}
	switch kind {
	case "chat":
		return &tg.InputPeerChat{ChatID: id}, nil
	case "channel":
		hash, found, err := r.state.GetChannelAccessHash(ctx, r.self.ID, id)
		if err != nil {
			return nil, err
		}
		if found {
			return &tg.InputPeerChannel{ChannelID: id, AccessHash: hash}, nil
		}
	case "user":
		if id == r.self.ID {
			return &tg.InputPeerSelf{}, nil
		}
		hash, found, err := r.state.GetUserAccessHash(ctx, r.self.ID, id)
		if err != nil {
			return nil, err
		}
		if found {
			return &tg.InputPeerUser{UserID: id, AccessHash: hash}, nil
		}
	default:
		return nil, errors.New("invalid Telegram chat ID")
	}
	return nil, errors.New("Telegram has not synced this chat's access information")
}

func (a *Adapter) SendText(ctx context.Context, req bridge.TextRequest) (bridge.SendResult, error) {
	var result bridge.SendResult
	if req.AccountID != a.AccountID() || req.RequestID == "" {
		return result, rejectedSend(errors.New("invalid Telegram send request"))
	}
	r, err := a.activeRun()
	if err != nil {
		return result, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(r.ctx, cancel)()
	peer, err := r.inputPeer(ctx, req.Conversation.RemoteID)
	if err != nil {
		return result, rejectedSend(err)
	}
	if err := r.checkSendPeer(ctx, peer); err != nil {
		return result, err
	}
	request := &tg.MessagesSendMessageRequest{
		Peer: peer, Message: req.Body, RandomID: sendRandomID(req.RequestID),
	}
	if req.ReplyTo != nil {
		id, err := strconv.Atoi(req.ReplyTo.RemoteID)
		if err != nil || id <= 0 || req.ReplyTo.ProvisionalRemoteID {
			return result, rejectedSend(errors.New("Telegram reply target has no confirmed message ID"))
		}
		request.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: id})
	}
	response, err := r.client.API().MessagesSendMessage(ctx, request)
	if err != nil {
		failure := telegramFailure("send", err)
		switch {
		case failure.Class == bridge.FailureRateLimited || failure.Class == bridge.FailureUnpaired:
			failure.Dispatch = bridge.DispatchNotCalled
		case tgerr.Is(err, "RANDOM_ID_DUPLICATE"):
			failure.Dispatch = bridge.DispatchUncertain
		case tgerr.IsCode(err, 400, 403, 406):
			return result, rejectedSend(err)
		default:
			failure.Dispatch = bridge.DispatchUncertain
		}
		return result, failure
	}
	id := sentMessageID(response, request.RandomID)
	if id <= 0 {
		failure := telegramFailure("send", errors.New("Telegram accepted the request without confirming a message ID"))
		failure.Dispatch = bridge.DispatchUncertain
		return result, failure
	}
	// Both full and short RPC results carry update sequence information. The
	// outbox already has the confirmed ID if the update manager is stopping.
	_ = r.manager.Handle(ctx, response)
	return bridge.SendResult{RemoteMessageID: strconv.Itoa(id), AcceptedAt: time.Now()}, nil
}

func (a *Adapter) MarkRead(ctx context.Context, request bridge.ReadReceiptRequest) error {
	if request.AccountID != a.AccountID() || len(request.Messages) != 1 {
		return rejectedSend(errors.New("invalid Telegram read request"))
	}
	maxID, err := strconv.Atoi(request.Messages[0].RemoteID)
	if err != nil || maxID <= 0 {
		return rejectedSend(errors.New("Telegram chat has no supported read target"))
	}
	r, err := a.activeRun()
	if err != nil {
		return err
	}
	peer, err := r.inputPeer(ctx, request.Conversation.RemoteID)
	if err != nil {
		return rejectedSend(err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(r.ctx, cancel)()
	if channel, ok := peer.(*tg.InputPeerChannel); ok {
		read, err := r.client.API().ChannelsReadHistory(ctx, &tg.ChannelsReadHistoryRequest{
			Channel: &tg.InputChannel{ChannelID: channel.ChannelID, AccessHash: channel.AccessHash}, MaxID: maxID,
		})
		if err == nil && !read {
			err = errors.New("Telegram did not confirm the group read position")
		}
		if err != nil {
			failure := telegramFailure("mark_read", err)
			failure.Dispatch = bridge.DispatchNotCalled
			return failure
		}
		return nil
	}
	result, err := r.client.API().MessagesReadHistory(ctx, &tg.MessagesReadHistoryRequest{Peer: peer, MaxID: maxID})
	if err != nil {
		failure := telegramFailure("mark_read", err)
		// Repeating a read cursor advance is safe, even after a lost response.
		failure.Dispatch = bridge.DispatchNotCalled
		return failure
	}
	return r.manager.HandleAffected(ctx, 0, result.Pts, result.PtsCount)
}

func (r *run) checkSendPeer(ctx context.Context, input tg.InputPeerClass) error {
	api := r.client.API()
	var err error
	var ttl int
	var group *tg.MessagesChatFull
	var peer peerRef
	switch input := input.(type) {
	case *tg.InputPeerUser:
		var user *tg.UsersUserFull
		user, err = api.UsersGetFullUser(ctx, &tg.InputUser{UserID: input.UserID, AccessHash: input.AccessHash})
		if err == nil {
			ttl = user.FullUser.TTLPeriod
		}
	case *tg.InputPeerChat:
		peer = peerRef{kind: "chat", id: input.ChatID}
		group, err = api.MessagesGetFullChat(ctx, input.ChatID)
	case *tg.InputPeerChannel:
		peer = peerRef{kind: "channel", id: input.ChannelID}
		group, err = api.ChannelsGetFullChannel(ctx, &tg.InputChannel{ChannelID: input.ChannelID, AccessHash: input.AccessHash})
	}
	if err != nil {
		failure := telegramFailure("check_chat", err)
		failure.Dispatch = bridge.DispatchNotCalled
		return failure
	}
	if group != nil {
		info := r.group(peer, tg.EntitiesFromResult(group))
		if !info.text {
			return rejectedSend(errors.New("open this group in Telegram to send messages"))
		}
		switch full := group.FullChat.(type) {
		case *tg.ChatFull:
			ttl = full.TTLPeriod
		case *tg.ChannelFull:
			ttl = full.TTLPeriod
		}
	}
	if ttl > 0 {
		return rejectedSend(errors.New("use Telegram to send in a chat with auto-delete enabled"))
	}
	return nil
}

func rejectedSend(err error) bridge.OpError {
	return bridge.OpError{Class: bridge.FailureUnsupported, Operation: "send", Dispatch: bridge.DispatchNotCalled, Cause: err}
}

func sendRandomID(requestID string) int64 {
	sum := sha256.Sum256([]byte("telegram.send:" + requestID))
	return int64(binary.LittleEndian.Uint64(sum[:8])) | 1
}

func sentMessageID(response tg.UpdatesClass, randomID int64) int {
	var events []tg.UpdateClass
	switch value := response.(type) {
	case *tg.UpdateShortSentMessage:
		return value.ID
	case *tg.UpdateShort:
		events = []tg.UpdateClass{value.Update}
	case *tg.Updates:
		events = value.Updates
	case *tg.UpdatesCombined:
		events = value.Updates
	}
	for _, event := range events {
		if id, ok := event.(*tg.UpdateMessageID); ok && id.RandomID == randomID {
			return id.ID
		}
	}
	return 0
}

var (
	_ bridge.Adapter           = (*Adapter)(nil)
	_ bridge.TextSender        = (*Adapter)(nil)
	_ bridge.ReadReceiptSender = (*Adapter)(nil)
	_ bridge.Pairer            = (*Adapter)(nil)
)
