package readsource

import (
	"slices"

	"github.com/maxghenis/openmessage/internal/db"
)

// LegacyForMCP shares the legacy archive's chat metadata while keeping
// Telegram message content and previews in the local inbox.
type LegacyForMCP struct {
	*db.Store
}

func (s LegacyForMCP) GetMessagesByConversation(id string, limit int) ([]*db.Message, error) {
	if db.IsTelegramConversationID(id) {
		return nil, nil
	}
	return s.Store.GetMessagesByConversation(id, limit)
}

func (s LegacyForMCP) GetMessagesByConversationBefore(id string, before int64, beforeID string, limit int) ([]*db.Message, error) {
	if db.IsTelegramConversationID(id) {
		return nil, nil
	}
	return s.Store.GetMessagesByConversationBefore(id, before, beforeID, limit)
}

func (s LegacyForMCP) GetMessagesByConversationAfter(id string, after int64, afterID string, limit int) ([]*db.Message, error) {
	if db.IsTelegramConversationID(id) {
		return nil, nil
	}
	return s.Store.GetMessagesByConversationAfter(id, after, afterID, limit)
}

func (s LegacyForMCP) GetMessagesAroundMessage(id, messageID string, before, after int) ([]*db.Message, error) {
	if db.IsTelegramConversationID(id) {
		return nil, nil
	}
	return s.Store.GetMessagesAroundMessage(id, messageID, before, after)
}

func (s LegacyForMCP) GetMessagesByConversations(ids []string, limit int) ([]*db.Message, error) {
	return s.Store.GetMessagesByConversations(mcpHistoryIDs(ids), limit)
}

func (s LegacyForMCP) GetMessagesByConversationsRange(ids []string, after, before int64, limit int) ([]*db.Message, error) {
	return s.Store.GetMessagesByConversationsRange(mcpHistoryIDs(ids), after, before, limit)
}

func (s LegacyForMCP) SearchMessagesFiltered(query string, filter db.SearchFilter) ([]*db.Message, error) {
	filter.OmitTelegram = true
	return s.Store.SearchMessagesFiltered(query, filter)
}

func (s LegacyForMCP) LatestConversationPreviews(ids []string) (map[string]string, error) {
	return s.Store.LatestConversationPreviews(mcpHistoryIDs(ids))
}

func mcpHistoryIDs(ids []string) []string {
	return slices.DeleteFunc(slices.Clone(ids), db.IsTelegramConversationID)
}

var _ ReadSource = LegacyForMCP{}
