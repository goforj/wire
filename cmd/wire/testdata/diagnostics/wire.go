//go:build wireinject

package diagnostics

import "github.com/goforj/wire"

type service struct{}
type controller struct{}
type router struct{}
type server struct{}
type application struct{}

// newController requires the missing service inside an imported provider set.
func newController(*service) controller { return controller{} }

// newRouter connects the controller to the server.
func newRouter(controller) router { return router{} }

// newServer extends the chain beyond the terminal line limit.
func newServer(router) server { return server{} }

// newApp provides the injector output.
func newApp(server) application { return application{} }

var handlers = wire.NewSet(newController)

// initialize exercises a pointer mismatch inside a nested set.
func initialize(s service) application {
	wire.Build(handlers, newRouter, newServer, newApp)
	return application{}
}
