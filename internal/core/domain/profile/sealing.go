package profile

// RiskRules is the Risk Profile rule set of the Domain Profile (LLD §16.12, §7.4.20).
type RiskRules struct {
	RuleVersion  string       `json:"rule_version"`
	Factors      []RiskFactor `json:"factors"`
	BidThreshold float64      `json:"bid_threshold"`
}

// RiskFactor names the Key Tender Information fields a factor reads and its weight in the score.
type RiskFactor struct {
	Key       string   `json:"key"`
	FieldKeys []string `json:"field_keys"`
	Weight    float64  `json:"weight"`
}

// ResponseNode is the node key of the receive task that waits for a counterparty response of the kind (§7.4.18 step 12).
func (p Profile) ResponseNode(kind string) (string, bool) {
	node, ok := p.body.IntakeFlow.ResponseNodes[kind]
	return node, ok && node != ""
}

// SubmissionNode is the Submission kind that a connector send step of the node records (§7.4.17 step 1).
func (p Profile) SubmissionNode(node string) (string, bool) {
	kind, ok := p.body.IntakeFlow.SubmissionNodes[node]
	return kind, ok && kind != ""
}

// RiskRuleSet is the rule set of the Risk Profile; a profile with none, one with no factor, or one whose weights are not
// positive in sum, cannot be resolved (§7.4.20 step 4).
func (p Profile) RiskRuleSet() (RiskRules, bool) {
	r := p.body.Compliance.RiskRules
	if r == nil || r.RuleVersion == "" || len(r.Factors) == 0 {
		return RiskRules{}, false
	}
	var total float64
	for _, f := range r.Factors {
		if f.Weight < 0 {
			return RiskRules{}, false
		}
		total += f.Weight
	}
	if total <= 0 {
		return RiskRules{}, false
	}
	return *r, true
}
