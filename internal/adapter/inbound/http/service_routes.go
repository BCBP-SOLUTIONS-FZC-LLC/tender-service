package http

type Handlers struct {
	Tenders  *TenderHandlers
	Bindings *BindingHandlers
	Failures *FailureHandlers
}

func ServiceRoutes(h *Handlers) Routes {
	if h == nil {
		h = &Handlers{}
	}
	tenders, bindings, failures := h.Tenders, h.Bindings, h.Failures
	if tenders == nil {
		tenders = &TenderHandlers{}
	}
	if bindings == nil {
		bindings = &BindingHandlers{}
	}
	if failures == nil {
		failures = &FailureHandlers{}
	}
	var user []Route
	for _, rs := range [][]Route{tenders.routes(), tenders.moveRoutes(), tenders.stageRoutes(), bindings.routes(), failures.routes()} {
		user = append(user, rs...)
	}
	return Routes{User: user}
}
