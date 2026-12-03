package http

// Handlers holds the handlers of every module. Each module adds its handler
// set here as its routes are built.
type Handlers struct {
	Tenders *TenderHandlers
}

// ServiceRoutes is the route table of every module. Each route names its
// release phase (LLD §1.3); a route above the deployed phase is not registered.
// A nil h, or a nil handler set, still lists the routes, for the parity tests.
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
