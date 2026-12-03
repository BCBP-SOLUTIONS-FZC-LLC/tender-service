package http

// Handlers holds the handlers of every module. Each module adds its handler
// set here as its routes are built.
type Handlers struct{}

// ServiceRoutes is the route table of every module. A route is added here in
// the same change that marks its operation built in api/phases.yaml; the
// parity test fails when the two differ.
func ServiceRoutes(_ *Handlers) Routes {
	return Routes{}
}
