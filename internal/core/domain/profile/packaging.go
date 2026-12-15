package profile

// DeliverableKeys are the keys of every Deliverable the profile's stage types declare, the sources a Client Packaging
// rule names as deliverable:<key> (LLD §7.4.24 rule 3).
func (p Profile) DeliverableKeys() map[string]bool {
	out := map[string]bool{}
	for _, st := range p.body.IntakeFlow.StageTypes {
		for _, d := range st.Deliverables {
			out[d.Key] = true
		}
	}
	return out
}

// DeliverableRoles maps a Deliverable key to the role its stage type gives it, the sources a rule names as
// document_role:<role>.
func (p Profile) DeliverableRoles() map[string]string {
	out := map[string]string{}
	for _, st := range p.body.IntakeFlow.StageTypes {
		for key, role := range st.DeliverableRoles {
			out[key] = role
		}
	}
	return out
}
