package lifecycle

// Competitor is a competitor of an award response, as the outcome record keeps it (LLD §7.6.12 rule 6).
type Competitor struct {
	Name     string  `json:"name"`
	Price    *string `json:"price,omitempty"`
	Currency *string `json:"currency,omitempty"`
	Rank     *int    `json:"rank,omitempty"`
}

// AwardFacts is what an award response says for the outcome record: its date, the awarded value and its currency, the
// reason category and the competitors (LLD §7.6.12 rule 6).
type AwardFacts struct {
	AwardedOn      string
	Value          *string
	Currency       *string
	ReasonCategory *string
	Competitors    []Competitor
}

// The parties of a withdrawal, as the withdrawal event and the outcome record name them.
const (
	PartyCompany      = "company"
	PartyCounterparty = "counterparty"
)

// OutcomeFacts is what the cause of a move says for the outcome record (LLD §7.6.12 rules 5, 6 and 16). A field the
// move does not name is nil.
type OutcomeFacts struct {
	ReasonCategory *string
	Award          *AwardFacts
	WithdrawnBy    *string
}
