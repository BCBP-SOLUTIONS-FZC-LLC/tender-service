package documents

// PostAwardRequirement is one security the Key Tender Information requires once the client awards the contract: the
// performance bond, the advance payment guarantee or an insurance (LLD §7.6.6 step 1). Kind is the security kind of
// the record it becomes.
type PostAwardRequirement struct {
	Kind   string
	Amount *string
	// Currency is stated with Amount.
	Currency *string
	// DueDays is the number of days after the award in which the instrument is due; nil when the terms state none.
	DueDays *int
	// RequiredUntil is the contractual period end the instrument must cover, as an ISO date; nil when the terms state none.
	RequiredUntil *string
}
