package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/maxghenis/openmessage/internal/bridge"
)

const SelfPollVoter = "self"
const HiddenPollVoteStatus = "HIDDEN_WHATSAPP_POLL_VOTE"

type PollSummary struct {
	bridge.Poll
	Counts     []int
	Selected   []bool
	VoterCount int
}

// recordPoll attaches the definition to the effective message row, whose
// local ID can differ from the derived ID after a historical import.
func recordPoll(ctx context.Context, tx *sql.Tx, message Message, poll *bridge.Poll) error {
	if poll == nil {
		return nil
	}
	data, err := json.Marshal(poll)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO whatsapp_polls (message_id, definition_json)
		SELECT message_id, ? FROM messages
		WHERE account_id = ? AND conversation_id = ? AND remote_message_id = ? AND state <> 'deleted'
		ON CONFLICT (message_id) DO NOTHING
	`, string(data), message.AccountID, message.ConversationID, message.RemoteMessageID)
	if err != nil {
		return fmt.Errorf("record WhatsApp poll: %w", err)
	}
	return nil
}

// ApplyPollVote keeps the newest complete selection for a voter, including
// withdrawals. A decoded replay can remove its older placeholder row.
func (s *Store) ApplyPollVote(ctx context.Context, accountID, conversationID, voterKey string, vote bridge.PollVoteEvent) (bool, error) {
	data, err := json.Marshal(vote.OptionHashes)
	if err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
		INSERT INTO whatsapp_poll_votes (account_id, conversation_id, poll_remote_id, voter_key, vote_remote_id, selected_json, occurred_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (account_id, conversation_id, poll_remote_id, voter_key) DO UPDATE SET
		    vote_remote_id = excluded.vote_remote_id,
		    selected_json = excluded.selected_json,
		    occurred_at_ms = excluded.occurred_at_ms
		WHERE (excluded.occurred_at_ms, excluded.vote_remote_id) >
		      (whatsapp_poll_votes.occurred_at_ms, whatsapp_poll_votes.vote_remote_id)
	`, accountID, conversationID, vote.PollRemoteMessageID, voterKey, vote.VoteRemoteMessageID, string(data), vote.OccurredAt.UnixMilli())
	if err != nil {
		return false, fmt.Errorf("apply WhatsApp vote: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	removed, err := tx.ExecContext(ctx, `
		UPDATE messages SET body = '', state = 'deleted', legacy_send_status = ?
		WHERE account_id = ? AND conversation_id = ? AND remote_message_id = ? AND body = '[Poll vote]'
	`, HiddenPollVoteStatus, accountID, conversationID, vote.VoteRemoteMessageID)
	if err != nil {
		return false, fmt.Errorf("remove superseded WhatsApp vote placeholder: %w", err)
	}
	count, err := removed.RowsAffected()
	if err != nil {
		return false, err
	}
	return changed+count > 0, tx.Commit()
}

// PollsForMessages returns aggregate counts and this account's selection.
func (s *Store) PollsForMessages(ctx context.Context, ids []string) (map[string]*PollSummary, error) {
	summaries := make(map[string]*PollSummary)
	for start := 0; start < len(ids); start += 500 {
		batch := ids[start:min(start+500, len(ids))]
		if err := s.loadPollSummaries(ctx, batch, summaries); err != nil {
			return nil, err
		}
	}
	return summaries, nil
}

func (s *Store) loadPollSummaries(ctx context.Context, ids []string, summaries map[string]*PollSummary) error {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.message_id, p.definition_json, v.voter_key, v.selected_json
		FROM whatsapp_polls p JOIN messages m ON m.message_id = p.message_id
		LEFT JOIN whatsapp_poll_votes v ON v.account_id = m.account_id AND v.conversation_id = m.conversation_id
		    AND v.poll_remote_id = m.remote_message_id
		WHERE m.state <> 'deleted' AND p.message_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+`)
	`, args...)
	if err != nil {
		return fmt.Errorf("read WhatsApp polls: %w", err)
	}
	defer rows.Close()
	hashIndexes := make(map[string]map[string]int)
	for rows.Next() {
		var id, definition string
		var voter, selection sql.NullString
		if err := rows.Scan(&id, &definition, &voter, &selection); err != nil {
			return err
		}
		summary := summaries[id]
		if summary == nil {
			summary = &PollSummary{}
			if err := json.Unmarshal([]byte(definition), &summary.Poll); err != nil {
				return err
			}
			summary.Counts = make([]int, len(summary.Options))
			summary.Selected = make([]bool, len(summary.Options))
			summaries[id] = summary
			indexes := make(map[string]int, len(summary.Options))
			for i, option := range summary.Options {
				hash := sha256.Sum256([]byte(option))
				indexes[string(hash[:])] = i
			}
			hashIndexes[id] = indexes
		}
		if !voter.Valid {
			continue
		}
		var hashes [][]byte
		if err := json.Unmarshal([]byte(selection.String), &hashes); err != nil {
			return err
		}
		seen := make(map[int]bool, len(hashes))
		for _, hash := range hashes {
			if index, ok := hashIndexes[id][string(hash)]; ok && !seen[index] {
				seen[index] = true
				summary.Counts[index]++
				if voter.String == SelfPollVoter {
					summary.Selected[index] = true
				}
			}
		}
		if len(seen) > 0 {
			summary.VoterCount++
		}
	}
	return rows.Err()
}
