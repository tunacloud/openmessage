package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/maxghenis/openmessage/internal/bridge"
)

// Poll is the chat view of a poll. Selections belong to the local account.
type Poll struct {
	Question      string       `json:"question"`
	Options       []PollOption `json:"options"`
	MaxSelections int          `json:"max_selections"`
	VoterCount    int          `json:"voter_count"`
	ClosesAtMS    int64        `json:"closes_at_ms,omitempty"`
	ReadOnly      bool         `json:"read_only,omitempty"`
}

type PollOption struct {
	Label    string `json:"label"`
	Votes    int    `json:"votes"`
	Selected bool   `json:"selected"`
}

func PollView(definition bridge.Poll, tally bridge.PollTally) *Poll {
	poll := &Poll{
		Question: definition.Question, MaxSelections: definition.MaxSelections,
		VoterCount: tally.VoterCount, ClosesAtMS: definition.ClosesAtMS, ReadOnly: definition.ReadOnly,
		Options: make([]PollOption, len(definition.Options)),
	}
	for index, label := range definition.Options {
		poll.Options[index] = PollOption{Label: label, Votes: tally.Counts[index], Selected: tally.Selected[index]}
	}
	return poll
}

func (p *Poll) Definition() bridge.Poll {
	definition := bridge.Poll{
		Question: p.Question, MaxSelections: p.MaxSelections, ClosesAtMS: p.ClosesAtMS, ReadOnly: p.ReadOnly,
		Options: make([]string, len(p.Options)),
	}
	for index, option := range p.Options {
		definition.Options[index] = option.Label
	}
	return definition
}

// UpsertWhatsAppPoll stores a message and its poll card together. Vote
// updates already received for the poll are included in the first card.
func (s *Store) UpsertWhatsAppPoll(ctx context.Context, message *Message, definition bridge.Poll) error {
	if message.SourcePlatform != "whatsapp" || message.SourceID == "" || message.ConversationID == "" {
		return errors.New("WhatsApp poll requires a source message ID and conversation")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Native imports may have given this WhatsApp message a different local
	// ID. Keep it so a replay can hydrate the row already in the timeline.
	var localID string
	err = tx.QueryRowContext(ctx, `
		SELECT message_id FROM messages WHERE source_platform = 'whatsapp' AND source_id <> '' AND source_id = ?
	`, message.SourceID).Scan(&localID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if localID != "" {
		message.MessageID = localID
	}
	if err := s.upsertMessageAndIndexTx(tx, message); err != nil {
		return err
	}
	poll, err := refreshWhatsAppPollTx(ctx, tx, message.ConversationID, message.SourceID, message.MessageID, definition)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	message.Poll = poll
	return nil
}

type WhatsAppPollVote struct {
	VoterKey     string
	VoteRemoteID string
	OptionHashes [][]byte
	OccurredAtMS int64
}

// ApplyWhatsAppPollVotes merges selections for a single poll. It retains
// withdrawals and votes received before the poll, and reports visible changes.
func (s *Store) ApplyWhatsAppPollVotes(ctx context.Context, conversationID, pollID string, votes []WhatsAppPollVote) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var changed, removed bool
	for _, vote := range votes {
		applied, err := recordWhatsAppPollVoteTx(ctx, tx, conversationID, pollID, vote)
		if err != nil {
			return false, err
		}
		changed = changed || applied
		deleted, err := s.removeWhatsAppPollPlaceholderTx(ctx, tx, conversationID, vote.VoteRemoteID)
		if err != nil {
			return false, err
		}
		removed = removed || deleted
	}
	var refreshed bool
	if changed {
		refreshed, err = refreshStoredWhatsAppPollTx(ctx, tx, conversationID, pollID)
		if err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return refreshed || removed, nil
}

func recordWhatsAppPollVoteTx(ctx context.Context, tx *sql.Tx, conversationID, pollID string, vote WhatsAppPollVote) (bool, error) {
	selected, err := json.Marshal(vote.OptionHashes)
	if err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO whatsapp_poll_votes
			(conversation_id, poll_message_id, voter_key, vote_remote_id, selected_json, occurred_at_ms)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (conversation_id, poll_message_id, voter_key) DO UPDATE SET
		`+latestWhatsAppPollVoteSQL,
		conversationID, pollID, vote.VoterKey, vote.VoteRemoteID, string(selected), vote.OccurredAtMS)
	if err != nil {
		return false, fmt.Errorf("save WhatsApp vote: %w", err)
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func (s *Store) removeWhatsAppPollPlaceholderTx(ctx context.Context, tx *sql.Tx, conversationID, voteID string) (bool, error) {
	// A decoded vote proves which old text fallback can be removed.
	const placeholder = `conversation_id = ? AND source_platform = 'whatsapp' AND body = '[Poll vote]'
		AND (source_id = ? OR (source_id = '' AND message_id = ?))`
	args := []any{conversationID, voteID, "whatsapp:" + voteID}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM messages WHERE `+placeholder+`)`, args...).Scan(&exists); err != nil || !exists {
		return false, err
	}
	_, err := s.deleteMessages(tx, placeholder, args...)
	return err == nil, err
}

const latestWhatsAppPollVoteSQL = `
	vote_remote_id = excluded.vote_remote_id,
	selected_json = excluded.selected_json,
	occurred_at_ms = excluded.occurred_at_ms
	WHERE (excluded.occurred_at_ms, excluded.vote_remote_id) >
	      (whatsapp_poll_votes.occurred_at_ms, whatsapp_poll_votes.vote_remote_id)
`

func refreshStoredWhatsAppPollTx(ctx context.Context, tx *sql.Tx, conversationID, remoteID string) (bool, error) {
	var localID, encoded string
	err := tx.QueryRowContext(ctx, `
		SELECT message_id, poll_json FROM messages
		WHERE conversation_id = ? AND source_platform = 'whatsapp' AND source_id = ? AND poll_json <> ''
	`, conversationID, remoteID).Scan(&localID, &encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var poll Poll
	if err := json.Unmarshal([]byte(encoded), &poll); err != nil {
		return false, err
	}
	_, err = refreshWhatsAppPollTx(ctx, tx, conversationID, remoteID, localID, poll.Definition())
	return err == nil, err
}

func refreshWhatsAppPollTx(ctx context.Context, tx *sql.Tx, conversationID, remoteID, localID string, definition bridge.Poll) (*Poll, error) {
	tally := bridge.NewPollTally(definition.Options)
	rows, err := tx.QueryContext(ctx, `
		SELECT voter_key, selected_json FROM whatsapp_poll_votes
		WHERE conversation_id = ? AND poll_message_id = ?
	`, conversationID, remoteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var voter, selection string
		if err := rows.Scan(&voter, &selection); err != nil {
			return nil, err
		}
		var hashes [][]byte
		if err := json.Unmarshal([]byte(selection), &hashes); err != nil {
			return nil, err
		}
		tally.AddVote(hashes, voter == bridge.SelfPollVoter)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	poll := PollView(definition, tally)
	encoded, err := json.Marshal(poll)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET poll_json = ? WHERE message_id = ?`, string(encoded), localID); err != nil {
		return nil, err
	}
	return poll, nil
}

// mergeWhatsAppPollVotesTx moves vote state after the conversation's messages
// have been rekeyed. Buffered votes and existing cards may be on either side.
func mergeWhatsAppPollVotesTx(tx *sql.Tx, sourceID, targetID string) error {
	if _, err := tx.Exec(`
		INSERT INTO whatsapp_poll_votes
			(conversation_id, poll_message_id, voter_key, vote_remote_id, selected_json, occurred_at_ms)
		SELECT ?, poll_message_id, voter_key, vote_remote_id, selected_json, occurred_at_ms
		FROM whatsapp_poll_votes WHERE conversation_id = ?
		ON CONFLICT (conversation_id, poll_message_id, voter_key) DO UPDATE SET
		`+latestWhatsAppPollVoteSQL, targetID, sourceID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM whatsapp_poll_votes WHERE conversation_id = ?`, sourceID); err != nil {
		return err
	}
	rows, err := tx.Query(`
		SELECT source_id FROM messages WHERE conversation_id = ? AND source_platform = 'whatsapp' AND poll_json <> ''
	`, targetID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var pollIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		pollIDs = append(pollIDs, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range pollIDs {
		if _, err := refreshStoredWhatsAppPollTx(context.Background(), tx, targetID, id); err != nil {
			return err
		}
	}
	return nil
}
