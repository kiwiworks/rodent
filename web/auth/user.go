package auth

import (
	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
)

type ResolvedUser struct {
	ProviderName    string
	ProviderId      string
	Username        string
	Firstname       string
	Lastname        string
	Email           string
	IsEmailVerified bool
	Avatar          string
	IsAdmin         bool
	TenantID        string
	Actor           string
	Scopes          []string
	Claims          map[string]any
}

// HasScope reports whether the resolved user holds the named OAuth scope.
func (r *ResolvedUser) HasScope(scope string) bool {
	if r == nil {
		return false
	}
	for _, s := range r.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// HasAllScopes reports whether the resolved user holds every required scope.
func (r *ResolvedUser) HasAllScopes(required []string) bool {
	for _, req := range required {
		if !r.HasScope(req) {
			return false
		}
	}
	return true
}

func (r *ResolvedUser) ProviderUUID() uuid.UUID {
	return uuid.MustParse(r.ProviderId)
}

func (r *ResolvedUser) Resolve(ctx huma.Context) []error {
	user := UserFromContext(ctx.Context())
	if user == nil {
		return []error{
			huma.Error401Unauthorized("Invalid credentials"),
		}
	}
	*r = *user
	return nil
}
