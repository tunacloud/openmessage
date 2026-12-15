package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/bridge"
	telegramadapter "github.com/maxghenis/openmessage/internal/bridgeadapters/telegram"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/ingest"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/web"
)

type telegramControl struct {
	dataDir string
	stack   *v2Stack
	adapter *telegramadapter.Adapter
	sink    bridge.ConnectionSink
	legacy  *telegramLegacy
	publish func(bool)

	mu         sync.Mutex
	managed    bool
	configured bool
	closed     bool
	supervisor *bridge.Supervisor
	stopWatch  context.CancelFunc
	watchDone  chan struct{}
}

func initTelegram(stack *v2Stack, store *db.Store, dataDir string, events *web.EventBroker, publish func(bool)) (*telegramControl, error) {
	idText := strings.TrimSpace(os.Getenv("OPENMESSAGES_TELEGRAM_API_ID"))
	hash := strings.TrimSpace(os.Getenv("OPENMESSAGES_TELEGRAM_API_HASH"))
	control := &telegramControl{dataDir: dataDir, stack: stack, publish: publish, managed: idText != "" || hash != ""}
	var credentials telegramadapter.Credentials
	var err error
	if control.managed {
		credentials, err = telegramadapter.ParseCredentials(idText, hash)
	} else {
		credentials, err = telegramadapter.LoadCredentials(dataDir)
	}
	if err != nil {
		return nil, err
	}
	control.configured = credentials.ID > 0
	if stack != nil {
		control.sink = telegramSink{Sink: stack.Sink, store: stack.Store, events: events}
	} else {
		control.legacy = &telegramLegacy{store: store, events: events}
		control.sink = control.legacy
	}
	if control.configured {
		if err := control.activate(credentials); err != nil {
			return nil, err
		}
	}
	return control, nil
}

func (c *telegramControl) activate(credentials telegramadapter.Credentials) error {
	if c.adapter != nil {
		c.stopSupervisor()
		c.adapter.SetCredentials(credentials)
	} else {
		newAdapter := telegramadapter.New
		if c.legacy != nil {
			newAdapter = telegramadapter.NewForLegacy
		}
		adapter, err := newAdapter(c.dataDir, credentials.ID, credentials.Hash)
		if err != nil {
			return err
		}
		if c.stack != nil {
			if err := c.stack.RegisterAdapter(adapter); err != nil {
				return err
			}
		}
		c.adapter = adapter
	}
	if c.stack != nil {
		if err := c.ensureDevice(time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	return c.startSupervisor()
}

func (c *telegramControl) ensureDevice(now int64) error {
	_, err := c.stack.Store.EnsureLocalInstallationDevice(context.Background(), sqlite.Device{
		DeviceID: "telegram-local", AccountID: c.adapter.AccountID(), Kind: sqlite.DeviceKindLocalInstallation,
		DisplayName: "OpenMessage", State: sqlite.DeviceStateActive, IsCurrent: true, CreatedAtMS: now, UpdatedAtMS: now,
	})
	if err != nil {
		return fmt.Errorf("create Telegram installation device: %w", err)
	}
	return nil
}

func (c *telegramControl) configure(id, hash string) error {
	credentials, err := telegramadapter.ParseCredentials(id, hash)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.canConfigure() {
		return errors.New("Telegram API credentials can only be changed while unlinked and outside server-managed configuration")
	}
	if err := telegramadapter.SaveCredentials(c.dataDir, credentials); err != nil {
		return fmt.Errorf("save Telegram API credentials: %w", err)
	}
	c.configured = true
	return c.activate(credentials)
}

func (c *telegramControl) canConfigure() bool {
	return !c.closed && !c.managed && !telegramadapter.HasSession(c.dataDir) &&
		(c.supervisor == nil || c.supervisor.Snapshot().State != bridge.StatePairing)
}

func (c *telegramControl) startSupervisor() error {
	start := make(chan struct{}, 1)
	initialState := bridge.StateUnpaired
	if c.adapter.Paired() {
		initialState = bridge.StateStopped
		start <- struct{}{}
	}
	supervisor, err := bridge.NewSupervisor(
		c.adapter.AccountID(), c.adapter.Platform(), c.adapter,
		bridge.Policy{
			ConnectTimeout: 90 * time.Second, ProbeEvery: 30 * time.Second, ProbeTimeout: 10 * time.Second,
			LivenessTimeout: 90 * time.Second, MinBackoff: 5 * time.Second, MaxBackoff: 5 * time.Minute,
			MaxSameFingerprint: 5,
		}, signalWallClock{}, signalRandom{},
		bridge.WithConnectionSink(c.sink), bridge.WithInitialState(initialState), bridge.WithPairer(c.adapter),
		bridge.WithSnapshotObserver(func(previous, current bridge.Snapshot) {
			if previous.State == bridge.StatePairing && current.State == bridge.StateStopped {
				select {
				case start <- struct{}{}:
				default:
				}
			}
			connected := current.State == bridge.StateOnline || current.State == bridge.StateDegraded
			c.publish(connected)
		}),
	)
	if err != nil {
		return err
	}
	watch, stopWatch := context.WithCancel(context.Background())
	watchDone := make(chan struct{})
	c.supervisor, c.stopWatch, c.watchDone = supervisor, stopWatch, watchDone
	go func() {
		defer close(watchDone)
		for {
			select {
			case <-watch.Done():
				return
			case <-start:
				_ = supervisor.Start(watch, bridge.StartRequest{})
			}
		}
	}()
	return nil
}

type telegramSink struct {
	*ingest.Sink
	store  *sqlite.Store
	events *web.EventBroker
}

func (s telegramSink) EmitEphemeral(ctx context.Context, event bridge.EphemeralEvent) error {
	if err := s.Sink.EmitEphemeral(ctx, event); err != nil || event.Typing == nil {
		return err
	}
	typing := event.Typing
	conversation, err := s.store.GetConversationByRemote(event.AccountID, typing.RemoteConversationID)
	if err == nil {
		s.events.PublishTyping(conversation.ConversationID, typing.Actor.Name, typing.Actor.Raw, typing.Typing)
	}
	return nil
}

func (c *telegramControl) status() web.TelegramStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	status := web.TelegramStatus{
		State:                 bridge.StateUnconfigured,
		CredentialsConfigured: c.configured, CanConfigure: c.canConfigure(),
	}
	if c.supervisor == nil {
		return status
	}
	snapshot := c.supervisor.Snapshot()
	pairing := c.adapter.PairingStatus()
	status.Ready = true
	status.State = snapshot.State
	status.Connected = snapshot.State == bridge.StateOnline || snapshot.State == bridge.StateDegraded
	status.Paired = c.adapter.Paired() && snapshot.State != bridge.StateUnpaired
	status.PasswordRequired, status.PasswordInvalid = pairing.PasswordRequired, pairing.PasswordInvalid
	status.HasQR = pairing.QRURL != "" && time.Now().Before(pairing.QRExpiresAt)
	if !pairing.QRExpiresAt.IsZero() {
		status.QRExpiresAtMS = pairing.QRExpiresAt.UnixMilli()
	}
	if snapshot.ErrorClass != "" {
		status.Error = string(snapshot.ErrorClass)
	}
	if snapshot.ErrorFingerprint == "telegram_account_mismatch" {
		status.Error = "account_mismatch"
	}
	return status
}

func (c *telegramControl) connect(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.supervisor == nil {
		return errors.New("Save Telegram API credentials before connecting")
	}
	switch c.supervisor.Snapshot().State {
	case bridge.StateUnpaired:
		return c.supervisor.BeginPairing(ctx, bridge.PairRequest{Method: bridge.PairQR}, nil)
	case bridge.StateStopped:
		return c.supervisor.Start(ctx, bridge.StartRequest{})
	case bridge.StateBlocked:
		if !c.adapter.Paired() {
			c.stopSupervisor()
			if err := c.startSupervisor(); err != nil {
				return err
			}
			return c.supervisor.BeginPairing(ctx, bridge.PairRequest{Method: bridge.PairQR}, nil)
		}
		return c.supervisor.RetryBlocked(ctx)
	default:
		return nil
	}
}

func (c *telegramControl) unpair(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.supervisor == nil {
		return errors.New("Telegram is shutting down")
	}
	c.stopSupervisor()
	unpairCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := c.adapter.Unpair(unpairCtx, c.adapter.AccountID())
	return errors.Join(err, c.startSupervisor())
}

func (c *telegramControl) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.stopSupervisor()
}

func (c *telegramControl) stopSupervisor() {
	if c.supervisor == nil {
		return
	}
	c.stopWatch()
	_ = c.supervisor.Stop(context.Background())
	<-c.watchDone
	c.supervisor = nil
}

func (c *telegramControl) webOptions() *web.TelegramOptions {
	if c == nil {
		return nil
	}
	opts := &web.TelegramOptions{
		Status: c.status, Connect: c.connect, Unpair: c.unpair,
		Configure: c.configure,
		Password: func(password string) error {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.supervisor == nil {
				return errors.New("Telegram is unavailable")
			}
			return c.adapter.SubmitPassword(password)
		},
		QR: func() (string, time.Time) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.supervisor == nil {
				return "", time.Time{}
			}
			pairing := c.adapter.PairingStatus()
			return pairing.QRURL, pairing.QRExpiresAt
		},
	}
	if c.legacy != nil {
		opts.LegacySend = c.legacySend
		opts.LegacyMarkRead = c.legacyMarkRead
	}
	return opts
}

func (c *telegramControl) legacySend(ctx context.Context, conversationID, body, replyToID, key, draftID string) (*db.Message, error) {
	adapter := c.availableAdapter()
	if adapter == nil {
		return nil, app.ErrTelegramUnavailable
	}
	return c.legacy.send(ctx, adapter, conversationID, body, replyToID, key, draftID)
}

func (c *telegramControl) legacyMarkRead(ctx context.Context, conversationID string) error {
	var reader bridge.ReadReceiptSender
	if adapter := c.availableAdapter(); adapter != nil {
		reader = adapter
	}
	return c.legacy.markRead(ctx, reader, conversationID)
}

func (c *telegramControl) availableAdapter() *telegramadapter.Adapter {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	return c.adapter
}

func (c *telegramControl) mcpStatus() func() (bool, bool) {
	if c == nil {
		return nil
	}
	return func() (bool, bool) {
		status := c.status()
		return status.Connected, status.Paired
	}
}
