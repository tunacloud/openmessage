package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

func IsTelegramConversationID(id string) bool {
	return strings.HasPrefix(id, "telegram:user:") || strings.HasPrefix(id, "telegram:chat:") ||
		strings.HasPrefix(id, "telegram:channel:")
}

const upsertTelegramConversation = `
	INSERT INTO conversations (conversation_id, name, is_group, participants, source_platform)
	VALUES (?, ?, ?, ?, 'telegram')
	ON CONFLICT(conversation_id) DO UPDATE SET
		name = excluded.name, is_group = excluded.is_group, participants = excluded.participants
	WHERE conversations.source_platform = 'telegram'
		AND (excluded.name <> '' OR conversations.name = '')`

// RecordTelegramConversation updates dialog metadata independently of its messages.
func (s *Store) RecordTelegramConversation(ctx context.Context, chat *Conversation) error {
	_, err := s.db.ExecContext(ctx, upsertTelegramConversation, chat.ConversationID, chat.Name, chat.IsGroup, chat.Participants)
	return err
}

// RecordTelegramMessage commits a projected message and its unread count.
// History and live delivery can overlap, and neither can undo an edit or deletion.
func (s *Store) RecordTelegramMessage(ctx context.Context, chat *Conversation, msg *Message, sendKey, draftID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if chat != nil {
		if _, err := tx.ExecContext(ctx, upsertTelegramConversation, chat.ConversationID, chat.Name, chat.IsGroup, chat.Participants); err != nil {
			return err
		}
	}

	var kind, editedBody string
	err = tx.QueryRow(`SELECT kind, body FROM telegram_message_mutations WHERE message_id = ?`, msg.MessageID).
		Scan(&kind, &editedBody)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE message_id = ?)`, msg.MessageID).Scan(&exists); err != nil {
		return err
	}
	if !exists && kind != "delete" {
		if kind == "edit" {
			msg.Body, msg.Edited = editedBody, true
		}
		if err := s.upsertMessageAndIndexTx(tx, msg); err != nil {
			return err
		}
		if _, err := tx.Exec(`
			UPDATE conversations SET last_message_ts = MAX(last_message_ts, ?),
				unread_count = unread_count + CASE WHEN ? = 0 AND
					CAST(? AS INTEGER) > COALESCE((SELECT max_message_id FROM telegram_read_positions
						WHERE conversation_id = conversations.conversation_id), 0)
				THEN 1 ELSE 0 END
			WHERE conversation_id = ? AND source_platform = 'telegram'
		`, msg.TimestampMS, msg.IsFromMe, msg.SourceID, msg.ConversationID); err != nil {
			return err
		}
	}
	if sendKey != "" {
		if _, err := tx.Exec(`UPDATE outgoing_send_keys SET message_id = ?, status = ?, updated_at = ?
			WHERE idempotency_key = ?`, msg.MessageID, OutgoingSendStatusSent, time.Now().UnixMilli(), sendKey); err != nil {
			return err
		}
	}
	if draftID != "" {
		if _, err := tx.Exec(`DELETE FROM drafts WHERE draft_id = ? AND conversation_id = ?`, draftID, msg.ConversationID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) MutateTelegramMessage(ctx context.Context, messageID, kind, body string, occurredAt int64) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	result, err := tx.Exec(`
		INSERT INTO telegram_message_mutations (message_id, kind, body, occurred_at_ms)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET kind = excluded.kind, body = excluded.body,
			occurred_at_ms = excluded.occurred_at_ms
		WHERE telegram_message_mutations.kind <> 'delete'
			AND (excluded.kind = 'delete' OR excluded.occurred_at_ms >= telegram_message_mutations.occurred_at_ms)
	`, messageID, kind, body, occurredAt)
	if err != nil {
		return "", err
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		return "", err
	}

	var conversationID string
	err = tx.QueryRow(`SELECT conversation_id FROM messages WHERE message_id = ? AND source_platform = 'telegram'`, messageID).
		Scan(&conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", tx.Commit()
	}
	if err != nil {
		return "", err
	}
	if kind == "edit" {
		if err := s.withSearchIndexSyncTx(tx, messageID, func(existed bool) (bool, error) {
			_, err := tx.Exec(`UPDATE messages SET body = ?, edited = 1 WHERE message_id = ?`, body, messageID)
			return existed, err
		}); err != nil {
			return "", err
		}
	} else {
		if _, err := s.deleteMessages(tx, "message_id = ?", messageID); err != nil {
			return "", err
		}
		if _, err := tx.Exec(`UPDATE conversations SET last_message_ts = COALESCE(
			(SELECT MAX(timestamp_ms) FROM messages WHERE conversation_id = ?), 0)
			WHERE conversation_id = ?`, conversationID, conversationID); err != nil {
			return "", err
		}
		if err := refreshTelegramUnread(tx, conversationID); err != nil {
			return "", err
		}
	}
	return conversationID, tx.Commit()
}

func (s *Store) AdvanceTelegramRead(ctx context.Context, conversationID, remoteID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	updated, err := tx.Exec(`
		INSERT INTO telegram_read_positions (conversation_id, max_message_id) VALUES (?, CAST(? AS INTEGER))
		ON CONFLICT(conversation_id) DO UPDATE SET max_message_id = excluded.max_message_id
		WHERE excluded.max_message_id > telegram_read_positions.max_message_id
	`, conversationID, remoteID)
	if err != nil {
		return err
	}
	if rows, err := updated.RowsAffected(); err != nil {
		return err
	} else if rows != 0 {
		if err := refreshTelegramUnread(tx, conversationID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func refreshTelegramUnread(tx *sql.Tx, id string) error {
	_, err := tx.Exec(`
		UPDATE conversations SET unread_count = (
			SELECT COUNT(*) FROM messages WHERE conversation_id = ? AND source_platform = 'telegram'
				AND is_from_me = 0 AND CAST(source_id AS INTEGER) > COALESCE((
					SELECT max_message_id FROM telegram_read_positions WHERE conversation_id = ?), 0)
		) WHERE conversation_id = ? AND source_platform = 'telegram'
	`, id, id, id)
	return err
}

func (s *Store) TelegramReadTarget(ctx context.Context, conversationID string) (string, error) {
	var target string
	err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(CAST(source_id AS INTEGER)), 0) FROM messages WHERE conversation_id = ?
			AND source_platform = 'telegram' AND is_from_me = 0 AND CAST(source_id AS INTEGER) > COALESCE((
				SELECT max_message_id FROM telegram_read_positions WHERE conversation_id = ?), 0)
	`, conversationID, conversationID).Scan(&target)
	return target, err
}
