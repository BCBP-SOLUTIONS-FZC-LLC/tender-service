package http

// Handlers holds the handlers of every module. Each module adds its handler
// set here as its routes are built.
type Handlers struct{}

// ServiceRoutes is the route table of every module. Each route names its
// release phase (LLD §1.3); a route above the deployed phase is not registered.
func ServiceRoutes(_ *Handlers) Routes {
	return Routes{}
}
