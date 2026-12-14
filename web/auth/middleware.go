package auth

import (
	"github.com/danielgtaylor/huma/v2"
	"go.uber.org/fx"
	"go.uber.org/zap"

	"github.com/kiwiworks/rodent/logger"
)

type (
	Middleware struct {
		api       huma.API
		providers map[string]Provider
	}
	MiddlewareParams struct {
		fx.In
		API       huma.API
		Providers *Providers
	}
)

func NewMiddleware(params MiddlewareParams) *Middleware {
	return &Middleware{
		api:       params.API,
		providers: params.Providers.Registry,
	}
}

func (m *Middleware) writeError(ctx huma.Context, status int, msg string, err error) {
	op := ctx.Operation()
	log := logger.New().With(zap.String("http.method", ctx.Method()), zap.String("http.path", op.Path), zap.Int("http.status", status))

	if err = huma.WriteErr(m.api, ctx, status, msg, err); err != nil {
		log.Error("failed to write error response", zap.Error(err))
	}
}

func (m *Middleware) Middleware(ctx huma.Context, next func(ctx huma.Context)) {
	op := ctx.Operation()
	log := logger.New().With(zap.String("http.method", ctx.Method()), zap.String("http.path", op.Path))

	if op.Security == nil || len(op.Security) == 0 {
		next(ctx)
		return
	}

	// Try each security requirement (OR logic across entries; AND within one).
	insufficientScope := false
	for _, security := range op.Security {
		for name, scopes := range security {
			provider, exists := m.providers[name]
			if !exists {
				log.Error("operation defines a security scheme that is not supported: (missing provider)", zap.String("provider.name", name))
				m.writeError(ctx, 500, "internal server error: authentication provider not configured", nil)
				return
			}

			user, err := provider.UserResolver(ctx)
			if err == nil {
				if len(scopes) > 0 && !user.HasAllScopes(scopes) {
					insufficientScope = true
					continue
				}
				log.Info("authentication succeeded", zap.String("provider.name", name), zap.String("user.id", user.ProviderId))
				// Success! Use this authentication method
				next(huma.WithContext(ctx, InjectUser(ctx.Context(), user)))
				return
			}
			// Continue to try other authentication methods
		}
	}

	if insufficientScope {
		m.writeError(ctx, 403, "insufficient scope", nil)
		return
	}

	// All authentication methods failed
	m.writeError(ctx, 401, "authentication failed", nil)
}
