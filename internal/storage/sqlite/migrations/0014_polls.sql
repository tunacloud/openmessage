CREATE TABLE whatsapp_polls (
    message_id TEXT PRIMARY KEY REFERENCES messages(message_id) ON DELETE CASCADE,
    definition_json TEXT NOT NULL CHECK (json_valid(definition_json))
) STRICT;

-- Votes can arrive before their poll. The conversation and wire message ID
-- address those votes until the poll message is projected.
CREATE TABLE whatsapp_poll_votes (
    account_id TEXT NOT NULL,
    conversation_id TEXT NOT NULL,
    poll_remote_id TEXT NOT NULL,
    voter_key TEXT NOT NULL,
    vote_remote_id TEXT NOT NULL,
    selected_json TEXT NOT NULL CHECK (json_valid(selected_json)),
    occurred_at_ms INTEGER NOT NULL CHECK (occurred_at_ms > 0),
    PRIMARY KEY (account_id, conversation_id, poll_remote_id, voter_key),
    FOREIGN KEY (account_id, conversation_id)
        REFERENCES conversations(account_id, conversation_id) ON DELETE CASCADE
) STRICT;
