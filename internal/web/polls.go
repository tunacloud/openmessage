package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
	"go.mau.fi/whatsmeow"
)

func (a *v1API) createPoll(w http.ResponseWriter, r *http.Request) {
	if !a.pollsAvailable(w) {
		return
	}
	var request struct {
		Question      string   `json:"question"`
		Options       []string `json:"options"`
		AllowMultiple bool     `json:"allow_multiple"`
	}
	if !decodePollRequest(w, r, &request) {
		return
	}
	question := strings.TrimSpace(request.Question)
	if question == "" || utf8.RuneCountInString(question) > 255 || len(request.Options) < 2 || len(request.Options) > 12 {
		httpError(w, "Enter a question of up to 255 characters and 2 to 12 options.", http.StatusBadRequest)
		return
	}
	seen := make(map[string]bool, len(request.Options))
	for i, raw := range request.Options {
		option := strings.TrimSpace(raw)
		if option == "" || utf8.RuneCountInString(option) > 100 || seen[option] {
			httpError(w, "Each option must be unique and contain 1 to 100 characters.", http.StatusBadRequest)
			return
		}
		request.Options[i] = option
		seen[option] = true
	}
	conversation, err := a.v2.V2Store.GetConversation(r.PathValue("id"))
	if err != nil {
		a.pollLookupError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()
	lease, ok := a.acquirePollSender(ctx, w, conversation)
	if !ok {
		return
	}
	defer lease.Close()
	limit := 1
	if request.AllowMultiple {
		limit = 0
	}
	result, err := lease.Poll.CreatePoll(lease.Ctx, bridge.PollCreateRequest{
		ConversationID: conversation.RemoteConversationID,
		Poll:           bridge.Poll{Question: question, Options: request.Options, MaxSelections: limit},
	})
	a.pollSendResult(w, result, err)
}

func (a *v1API) voteInPoll(w http.ResponseWriter, r *http.Request) {
	if !a.pollsAvailable(w) {
		return
	}
	var request struct {
		Selected *[]int `json:"selected"`
	}
	if !decodePollRequest(w, r, &request) {
		return
	}
	if request.Selected == nil || len(*request.Selected) > 12 {
		httpError(w, "Select up to 12 answers, or send an empty selection to withdraw your vote.", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()
	store := a.v2.V2Store
	repository, err := sqlite.NewMessageRepository(store, time.Now)
	if err != nil {
		a.pollLookupError(w, err)
		return
	}
	target, err := repository.GetMessage(ctx, r.PathValue("id"))
	if err != nil {
		a.pollLookupError(w, err)
		return
	}
	polls, err := store.PollsForMessages(ctx, []string{target.MessageID})
	if err != nil {
		a.pollLookupError(w, err)
		return
	}
	poll := polls[target.MessageID]
	if poll == nil {
		a.pollLookupError(w, sqlite.ErrNotFound)
		return
	}
	if poll.ReadOnly || poll.ClosesAtMS > 0 && poll.ClosesAtMS <= time.Now().UnixMilli() {
		httpError(w, "This poll is closed or can only be voted on in WhatsApp.", http.StatusConflict)
		return
	}
	selected, err := pollOptionNames(poll, *request.Selected)
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	conversation, err := store.GetConversation(target.ConversationID)
	if err != nil {
		a.pollLookupError(w, err)
		return
	}
	author := ""
	if target.SenderIdentityID != nil {
		identity, err := store.GetIdentity(*target.SenderIdentityID)
		if err != nil {
			a.pollLookupError(w, err)
			return
		}
		author = identity.CanonicalValue
	}
	lease, ok := a.acquirePollSender(ctx, w, conversation)
	if !ok {
		return
	}
	defer lease.Close()
	result, err := lease.Poll.VoteInPoll(lease.Ctx, bridge.PollVoteRequest{
		ConversationID: conversation.RemoteConversationID,
		PollMessageID:  target.RemoteMessageID,
		PollAuthor:     author,
		PollIsOutgoing: target.Direction == sqlite.MessageDirectionOutgoing,
		OptionNames:    selected,
	})
	a.pollSendResult(w, result, err)
}

func pollOptionNames(poll *sqlite.PollSummary, selected []int) ([]string, error) {
	if poll.MaxSelections > 0 && len(selected) > poll.MaxSelections {
		return nil, errors.New("Too many options selected.")
	}
	result := make([]string, 0, len(selected))
	seen := make(map[int]bool, len(selected))
	for _, index := range selected {
		if index < 0 || index >= len(poll.Options) || seen[index] {
			return nil, errors.New("Choose distinct options from this poll.")
		}
		seen[index] = true
		result = append(result, poll.Options[index])
	}
	return result, nil
}

func (a *v1API) pollsAvailable(w http.ResponseWriter) bool {
	if !a.primary || a.v2 == nil || a.v2.V2Store == nil || a.v2.Registry == nil {
		httpError(w, "WhatsApp polls require the v2 message store.", http.StatusServiceUnavailable)
		return false
	}
	return true
}

func (a *v1API) acquirePollSender(ctx context.Context, w http.ResponseWriter, conversation sqlite.Conversation) (*bridge.DispatchLease, bool) {
	account, err := a.v2.V2Store.GetAccount(conversation.AccountID)
	if err != nil {
		a.pollLookupError(w, err)
		return nil, false
	}
	if !account.Enabled || account.Mode != sqlite.AccountModeLive || account.BridgeKey != "whatsmeow" ||
		(conversation.Kind != sqlite.ConversationKindDirect && conversation.Kind != sqlite.ConversationKindGroup) {
		httpError(w, "Polls are available in linked WhatsApp direct chats and groups.", http.StatusConflict)
		return nil, false
	}
	lease, err := a.v2.Registry.Acquire(ctx, account.AccountID, bridge.CapabilityPolls)
	if err != nil {
		httpError(w, "WhatsApp is unavailable. Reconnect to send the poll or vote.", http.StatusServiceUnavailable)
		return nil, false
	}
	return lease, true
}

func (a *v1API) pollLookupError(w http.ResponseWriter, err error) {
	if errors.Is(err, sqlite.ErrNotFound) {
		httpError(w, "Poll or conversation not found.", http.StatusNotFound)
		return
	}
	a.logger.Error().Err(err).Msg("Read WhatsApp poll")
	httpError(w, "Could not read the poll.", http.StatusInternalServerError)
}

func (a *v1API) pollSendResult(w http.ResponseWriter, result bridge.SendResult, err error) {
	if result.RemoteMessageID != "" {
		response := map[string]any{"accepted": true, "remote_message_id": result.RemoteMessageID}
		if err != nil {
			a.logger.Error().Err(err).Msg("WhatsApp accepted poll content before local capture failed")
			response["warning"] = "WhatsApp accepted this, but OpenMessage could not update the chat yet."
		}
		writeJSON(w, response)
		return
	}
	if errors.Is(err, whatsmeow.ErrOriginalMessageSecretNotFound) {
		httpError(w, "The vote key for this poll is unavailable. Open WhatsApp to vote.", http.StatusConflict)
		return
	}
	if errors.Is(err, whatsapplive.ErrSendNotDispatched) || errors.Is(err, whatsmeow.ErrNotConnected) {
		httpError(w, "WhatsApp could not send this. Check the connection and try again.", http.StatusServiceUnavailable)
		return
	}
	a.logger.Warn().Err(err).Msg("WhatsApp poll delivery could not be confirmed")
	httpError(w, "WhatsApp delivery could not be confirmed. Check the chat before trying again.", http.StatusBadGateway)
}

func decodePollRequest(w http.ResponseWriter, r *http.Request, dst any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil || decoder.Decode(new(any)) != io.EOF {
		httpError(w, "Invalid poll request.", http.StatusBadRequest)
		return false
	}
	return true
}
