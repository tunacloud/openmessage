package telegram

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/maxghenis/openmessage/internal/bridge"
)

type PairingStatus struct {
	QRURL            string    `json:"-"`
	QRExpiresAt      time.Time `json:"qr_expires_at,omitempty"`
	PasswordRequired bool      `json:"password_required"`
	PasswordInvalid  bool      `json:"password_invalid"`
}

func (a *Adapter) PairingStatus() PairingStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pairing
}

func (a *Adapter) Paired() bool {
	_, err := os.Stat(a.sessionPath())
	return err == nil
}

func (a *Adapter) SubmitPassword(password string) error {
	if password == "" || len(password) > 1024 {
		return errors.New("enter a valid Telegram two-step verification password")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.pairing.PasswordRequired || a.passwords == nil {
		return errors.New("Telegram is not waiting for a password")
	}
	select {
	case a.passwords <- password:
		a.pairing = PairingStatus{}
		return nil
	default:
		return errors.New("Telegram is already checking a password")
	}
}

func (a *Adapter) Pair(ctx context.Context, req bridge.PairRequest, _ bridge.PairSink) (bridge.PairResult, error) {
	if req.AccountID != a.AccountID() || req.Method != bridge.PairQR {
		return bridge.PairResult{}, errors.New("Telegram requires QR pairing for its local account")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	passwords := make(chan string, 1)
	a.mu.Lock()
	a.passwords = passwords
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.pairing = PairingStatus{}
		a.passwords = nil
		a.mu.Unlock()
	}()

	memory := new(session.StorageMemory)
	dispatcher := tg.NewUpdateDispatcher()
	loggedIn := qrlogin.OnLoginToken(dispatcher)
	client := a.newClient(memory, dispatcher)
	var userID int64
	err := client.Run(ctx, func(ctx context.Context) error {
		_, err := client.QR().Auth(ctx, loggedIn, func(_ context.Context, token qrlogin.Token) error {
			a.mu.Lock()
			a.pairing = PairingStatus{QRURL: token.URL(), QRExpiresAt: token.Expires()}
			a.mu.Unlock()
			return nil
		})
		for attempts := 0; attempts < 3 && tgerr.Is(err, "SESSION_PASSWORD_NEEDED", "PASSWORD_HASH_INVALID"); attempts++ {
			a.mu.Lock()
			a.pairing = PairingStatus{PasswordRequired: true, PasswordInvalid: attempts > 0}
			a.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case password := <-passwords:
				_, err = client.Auth().Password(ctx, password)
			}
		}
		if err != nil {
			return err
		}
		self, err := client.Self(ctx)
		if err != nil {
			return err
		}
		if err := a.checkAccount(self); err != nil {
			// The in-memory login belongs to the account the user actually scanned.
			// Revoke that new authorization if it cannot be installed here.
			_, _ = client.API().AuthLogOut(ctx)
			return err
		}
		data, err := memory.Bytes(nil)
		if err == nil {
			err = (sessionFile{path: a.sessionPath()}).StoreSession(ctx, data)
		}
		if err != nil {
			_, _ = client.API().AuthLogOut(ctx)
			return err
		}
		userID = self.ID
		return nil
	})
	if err != nil {
		return bridge.PairResult{}, telegramFailure("pair", err)
	}
	return bridge.PairResult{RemoteAccountID: strconv.FormatInt(userID, 10)}, nil
}

// Unpair is called after the connection and any pairing attempt have stopped.
// Retaining the account binding prevents old threads and queued sends from
// being routed through a different Telegram account after re-linking.
func (a *Adapter) Unpair(ctx context.Context, accountID string) error {
	if accountID != a.AccountID() {
		return errors.New("Telegram account mismatch")
	}
	if a.Paired() {
		client := a.newClient(sessionFile{path: a.sessionPath()}, nil)
		err := client.Run(ctx, func(ctx context.Context) error {
			_, err := client.API().AuthLogOut(ctx)
			return err
		})
		if err != nil && !telegramUnauthorized(err) {
			return telegramFailure("unlink", err)
		}
	}
	for _, path := range []string{a.sessionPath(), filepath.Join(a.dir, "updates.json"), filepath.Join(a.dir, "updates-legacy.json")} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

var errWrongUser = errors.New("this data directory is bound to a different Telegram account")

func (a *Adapter) bindUser(userID int64) error {
	path := filepath.Join(a.dir, "account")
	value := strconv.FormatInt(userID, 10)
	previous, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return writePrivateFile(path, []byte(value))
	case err != nil:
		return err
	case strings.TrimSpace(string(previous)) != value:
		return errWrongUser
	default:
		return nil
	}
}

func (a *Adapter) sessionPath() string { return filepath.Join(a.dir, "session.json") }
func (a *Adapter) updatePath() string {
	// Each store resumes from its own last successfully recorded update.
	if a.legacy {
		return filepath.Join(a.dir, "updates-legacy.json")
	}
	return filepath.Join(a.dir, "updates.json")
}

func (a *Adapter) newClient(storage telegram.SessionStorage, handler telegram.UpdateHandler) *telegram.Client {
	a.mu.Lock()
	defer a.mu.Unlock()
	return telegram.NewClient(a.appID, a.appHash, telegram.Options{
		SessionStorage: storage,
		UpdateHandler:  handler,
		Device: telegram.DeviceConfig{
			DeviceModel: "OpenMessage", AppVersion: "OpenMessage", LangCode: "en",
		},
	})
}

type sessionFile struct{ path string }

func (f sessionFile) LoadSession(context.Context) ([]byte, error) {
	data, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, session.ErrNotFound
	}
	return data, err
}

func (f sessionFile) StoreSession(_ context.Context, data []byte) error {
	return writePrivateFile(f.path, data)
}

func writePrivateFile(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".telegram-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func telegramUnauthorized(err error) bool {
	return tgerr.Is(err, "SESSION_REVOKED", "SESSION_EXPIRED", "AUTH_KEY_UNREGISTERED", "AUTH_KEY_INVALID", "AUTH_KEY_DUPLICATED", "USER_DEACTIVATED", "USER_DEACTIVATED_BAN")
}

func telegramFailure(operation string, err error) bridge.OpError {
	failure := bridge.OpError{Class: bridge.FailureTransient, Operation: operation, Cause: err, Fingerprint: "telegram_" + operation}
	if wait, ok := tgerr.AsFloodWait(err); ok {
		failure.Class = bridge.FailureRateLimited
		failure.RetryAt = time.Now().Add(wait)
	} else if telegramUnauthorized(err) {
		failure.Class = bridge.FailureUnpaired
	} else if errors.Is(err, errWrongUser) {
		failure.Class = bridge.FailureMisconfigured
		failure.Fingerprint = "telegram_account_mismatch"
	} else if tgerr.Is(err, "API_ID_INVALID", "API_ID_PUBLISHED_FLOOD") {
		failure.Class = bridge.FailureMisconfigured
	} else if tgerr.Is(err, "UPDATE_APP_TO_LOGIN") {
		failure.Class = bridge.FailureUpgradeRequired
	}
	return failure
}

func (a *Adapter) checkAccount(user *tg.User) error {
	if user == nil || user.ID <= 0 {
		return fmt.Errorf("Telegram returned an invalid account")
	}
	return a.bindUser(user.ID)
}
