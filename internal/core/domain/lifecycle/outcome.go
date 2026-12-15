package lifecycle

// Competitor is a competitor of an award response, as the outcome record keeps it (LLD §7.6.12 rule 6).
type Competitor struct {
	Name     string  `json:"name"`
	Price    *string `json:"price,omitempty"`
	Currency *string `json:"currency,omitempty"`
	Rank     *int    `json:"rank,omitempty"`
}

// AwardFacts is what the current award response says for the outcome record: its date, the awarded value and its
// currency, and the competitors (LLD §7.6.12 rule 6).
type AwardFacts struct {
	AwardedOn   string
	Value       *string
	Currency    *string
	Competitors []Competitor
}

// OutcomeFacts is what the cause of a move says for the outcome record (LLD §7.6.12 rules 5 and 6). Both are nil when
// the move names neither.
type OutcomeFacts struct {
	ReasonCategory *string
	Award          *AwardFacts
}
