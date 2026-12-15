package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// TelegramReadTarget returns the last locally indexed incoming message at or
// below the Telegram read position. Pass an empty bound to mark the latest
// known incoming message as read.
func (s *Store) TelegramReadTarget(ctx context.Context, conversationID, maxRemoteID string) (Message, error) {
	query := `SELECT ` + messageColumns + ` FROM messages
		WHERE conversation_id = ? AND direction = 'incoming'`
	args := []any{conversationID}
	if maxRemoteID != "" {
		query += ` AND CAST(remote_message_id AS INTEGER) <= CAST(? AS INTEGER)`
		args = append(args, maxRemoteID)
	}
	query += ` ORDER BY CAST(remote_message_id AS INTEGER) DESC LIMIT 1`
	message, err := scanMessage(s.db.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, ErrNotFound
	}
	return message, err
}

// TelegramUnreadCount compares Telegram's numeric message sequence to the
// persisted read position, including when the read message was later deleted.
func (s *Store) TelegramUnreadCount(ctx context.Context, accountID, conversationID string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `
		SELECT count(*) FROM messages AS m
		WHERE m.conversation_id = ? AND m.direction = 'incoming' AND m.state != 'deleted'
		  AND CAST(m.remote_message_id AS INTEGER) > coalesce((
		    SELECT CAST(target.remote_message_id AS INTEGER)
		    FROM read_cursors AS cursor
		    JOIN devices AS device ON device.device_id = cursor.device_id
		    JOIN messages AS target ON target.message_id = cursor.last_read_message_id
		    WHERE cursor.account_id = ? AND cursor.conversation_id = m.conversation_id
		      AND device.kind = 'local_installation'
		    ORDER BY device.is_current DESC, device.device_id LIMIT 1
		  ), 0)
	`, conversationID, accountID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("read Telegram unread count: %w", err)
	}
	return count, nil
}
