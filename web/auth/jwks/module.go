package jwks

import (
	"github.com/kiwiworks/rodent/app"
	"github.com/kiwiworks/rodent/app/module"
	"github.com/kiwiworks/rodent/web/auth"
)

// Module wires a JWKS Verifier and a corresponding rodent web/auth.Provider
// into an application's FX container.
func Module(providerName string, cfg Config) app.Module {
	return app.NewModule(
		module.Public(
			func() (*Verifier, error) {
				return NewVerifier(cfg)
			},
			auth.AsProvider(func(v *Verifier) *Provider {
				return NewProvider(providerName, v)
			}),
		),
	)
}
