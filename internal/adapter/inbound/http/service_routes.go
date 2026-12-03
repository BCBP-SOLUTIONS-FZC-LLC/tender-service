package http

type Handlers struct {
	Tenders  *TenderHandlers
	Bindings *BindingHandlers
}

func ServiceRoutes(h *Handlers) Routes {
	if h == nil {
		h = &Handlers{}
	}
	tenders, bindings := h.Tenders, h.Bindings
	if tenders == nil {
		tenders = &TenderHandlers{}
	}
	if bindings == nil {
		bindings = &BindingHandlers{}
	}
	user := append(append(tenders.routes(), tenders.moveRoutes()...), tenders.stageRoutes()...)
	return Routes{User: append(user, bindings.routes()...)}
}
