package db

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
