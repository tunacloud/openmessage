package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"rsc.io/qr"
)

type TelegramStatus struct {
	Ready                 bool         `json:"ready"`
	CredentialsConfigured bool         `json:"credentials_configured"`
	CanConfigure          bool         `json:"can_configure"`
	State                 bridge.State `json:"state"`
	Connected             bool         `json:"connected"`
	Paired                bool         `json:"paired"`
	HasQR                 bool         `json:"has_qr"`
	QRExpiresAtMS         int64        `json:"qr_expires_at_ms,omitempty"`
	PasswordRequired      bool         `json:"password_required"`
	PasswordInvalid       bool         `json:"password_invalid"`
	Error                 string       `json:"error,omitempty"`
}

type TelegramOptions struct {
	Configure      func(string, string) error
	Status         func() TelegramStatus
	Connect        func(context.Context) error
	Unpair         func(context.Context) error
	QR             func() (string, time.Time)
	Password       func(string) error
	LegacySend     func(ctx context.Context, conversationID, body, replyToID, key, draftID string) (*db.Message, error)
	LegacyMarkRead func(context.Context, string) error
}

func registerTelegramRoutes(mux *http.ServeMux, opts *TelegramOptions) {
	if opts == nil {
		return
	}
	mux.HandleFunc("GET /api/telegram/status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, opts.Status())
	})
	if opts.Configure != nil {
		mux.HandleFunc("POST /api/telegram/configure", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			var request struct {
				ID   string `json:"api_id"`
				Hash string `json:"api_hash"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&request); err != nil {
				httpError(w, "invalid Telegram API credentials request", http.StatusBadRequest)
				return
			}
			if err := opts.Configure(request.ID, request.Hash); err != nil {
				httpError(w, err.Error(), http.StatusBadRequest)
				return
			}
			writeJSON(w, opts.Status())
		})
	}
	for pattern, action := range map[string]func(context.Context) error{
		"POST /api/telegram/connect": opts.Connect,
		"POST /api/telegram/unpair":  opts.Unpair,
	} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if err := action(r.Context()); err != nil {
				httpError(w, err.Error(), http.StatusBadGateway)
				return
			}
			writeJSON(w, opts.Status())
		})
	}
	mux.HandleFunc("GET /api/telegram/qr", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		url, expiresAt := opts.QR()
		if url == "" || !time.Now().Before(expiresAt) {
			httpError(w, "Telegram QR code is unavailable", http.StatusNotFound)
			return
		}
		code, err := qr.Encode(url, qr.M)
		if err != nil {
			httpError(w, "could not render Telegram QR code", http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]string{"png_data_url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG())})
	})
	mux.HandleFunc("POST /api/telegram/password", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var request struct {
			Password string `json:"password"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&request); err != nil {
			httpError(w, "invalid Telegram password request", http.StatusBadRequest)
			return
		}
		if err := opts.Password(request.Password); err != nil {
			httpError(w, err.Error(), http.StatusConflict)
			return
		}
		writeJSON(w, opts.Status())
	})
}

func sendLegacyTelegram(w http.ResponseWriter, r *http.Request, opts *TelegramOptions, conversationID, body, replyToID, key, draftID string) {
	if opts == nil || opts.LegacySend == nil {
		httpError(w, app.ErrTelegramUnavailable.Error(), http.StatusServiceUnavailable)
		return
	}
	msg, err := opts.LegacySend(r.Context(), conversationID, body, replyToID, key, draftID)
	switch {
	case errors.Is(err, app.ErrTelegramSendUnconfirmed):
		httpError(w, err.Error(), http.StatusConflict)
	case errors.Is(err, app.ErrTelegramUnavailable):
		httpError(w, err.Error(), http.StatusServiceUnavailable)
	case errors.Is(err, app.ErrTelegramLocalStore):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		writeJSON(w, map[string]any{
			"message_id": msg.MessageID, "status": "SENT_LOCAL_STORE_FAILED", "success": true, "warning": err.Error(),
		})
	case err != nil:
		httpError(w, err.Error(), http.StatusBadGateway)
	default:
		writeJSON(w, map[string]any{"message_id": msg.MessageID, "status": "SUCCESS", "success": true})
	}
}

// markTelegramRead returns true when it handled a Telegram chat in the serving store.
func markTelegramRead(w http.ResponseWriter, r *http.Request, opts APIOptions, conversationID string) bool {
	if !opts.V2Primary {
		if !db.IsTelegramConversationID(conversationID) {
			return false
		}
		if opts.Telegram == nil || opts.Telegram.LegacyMarkRead == nil {
			httpError(w, app.ErrTelegramUnavailable.Error(), http.StatusServiceUnavailable)
		} else if err := opts.Telegram.LegacyMarkRead(r.Context(), conversationID); err != nil {
			httpError(w, "could not mark Telegram chat as read", http.StatusBadGateway)
		} else {
			writeJSON(w, map[string]string{"status": "ok"})
		}
		return true
	}
	if opts.V2 == nil || opts.V2.V2Store == nil || opts.V2.Service == nil || opts.Telegram == nil {
		return false
	}
	store := opts.V2.V2Store
	conversation, err := store.GetConversation(conversationID)
	if err != nil || conversation.AccountID != bridge.TelegramAccountID {
		return false
	}
	message, err := store.TelegramReadTarget(r.Context(), conversationID, "")
	if errors.Is(err, sqlite.ErrNotFound) {
		writeJSON(w, map[string]string{"status": "ok"})
		return true
	}
	if err != nil {
		httpError(w, "could not resolve Telegram read position", http.StatusInternalServerError)
		return true
	}
	device, err := store.GetLocalInstallationDevice(r.Context(), conversation.AccountID)
	if err != nil {
		httpError(w, "could not resolve Telegram installation", http.StatusInternalServerError)
		return true
	}
	if _, err := opts.V2.Service.MarkRead(r.Context(), messaging.MarkReadCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID: conversation.AccountID, ConversationID: conversationID,
			IdempotencyKey: "telegram-read-" + message.MessageID,
		},
		DeviceID: device.DeviceID, LastReadMessageID: message.MessageID,
	}); err != nil {
		httpError(w, "could not mark Telegram chat as read", http.StatusBadGateway)
		return true
	}
	writeJSON(w, map[string]string{"status": "ok"})
	return true
}
