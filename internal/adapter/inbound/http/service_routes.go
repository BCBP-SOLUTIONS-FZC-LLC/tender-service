package http

type Handlers struct {
	Tenders *TenderHandlers
}

func ServiceRoutes(h *Handlers) Routes {
	if h == nil {
		h = &Handlers{}
	}
	tenders := h.Tenders
	if tenders == nil {
		tenders = &TenderHandlers{}
	}
	return Routes{User: tenders.routes()}
}
