package authoring

import "strings"

// AfterContent is the state and tier reached of a Section once a content version is recorded on it
// (§7.3.6 steps 11 and 12, §7.3.7 step 7). A Section that declares no tier is approved by its filed version.
func AfterContent(s Section) (SectionState, Tier) {
	if len(s.Tiers) == 0 {
		return SectionApproved, 0
	}
	if s.Highest() == TierPrepare && s.State != SectionInReview {
		return SectionApproved, TierPrepare
	}
	return SectionInReview, TierPrepare
}

// NamedFacts splits fact keys into those the text does not name and those it names. A text names a fact key
// when it holds the key, or the key's words separated by spaces, in any case (§7.3.20 step 14, TS-Q39).
func NamedFacts(text string, keys []string) (missing, named []string) {
	lower := strings.ToLower(text)
	for _, k := range keys {
		key := strings.ToLower(k)
		if strings.Contains(lower, key) || strings.Contains(lower, strings.ReplaceAll(key, "_", " ")) {
			named = append(named, k)
		} else {
			missing = append(missing, k)
		}
	}
	return missing, named
}
