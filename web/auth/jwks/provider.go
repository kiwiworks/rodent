package jwks

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.uber.org/zap"

	"github.com/kiwiworks/rodent/errors"
	"github.com/kiwiworks/rodent/logger"
	"github.com/kiwiworks/rodent/web/auth"
)

type claimsCtxKey struct{}

// InjectClaims stores verified JWT claims in ctx.
func InjectClaims(ctx context.Context, claims *Claims) context.Context {
	return context.WithValue(ctx, claimsCtxKey{}, claims)
}

// ClaimsFromContext retrieves verified JWT claims from ctx, if present.
func ClaimsFromContext(ctx context.Context) *Claims {
	claims, _ := ctx.Value(claimsCtxKey{}).(*Claims)
	return claims
}

// ProtectedResourceMetadata implements RFC 9728 OAuth 2.0 Protected Resource Metadata
// served at /.well-known/oauth-protected-resource.
type ProtectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported,omitempty"`
	BearerMethodsSupported []string `json:"bearer_methods_supported,omitempty"`
}

// ProtectedResourceMetadataHandler serves RFC 9728 JSON metadata.
func ProtectedResourceMetadataHandler(meta ProtectedResourceMetadata) http.HandlerFunc {
	if len(meta.BearerMethodsSupported) == 0 {
		meta.BearerMethodsSupported = []string{"header"}
	}
	payload, _ := json.Marshal(meta)
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}
}

// ExtractBearer parses an Authorization: Bearer <token> header value.
func ExtractBearer(headerVal string) (string, error) {
	parts := strings.SplitN(strings.TrimSpace(headerVal), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || strings.TrimSpace(parts[1]) == "" {
		return "", errors.Newf("missing or malformed Bearer token")
	}
	return strings.TrimSpace(parts[1]), nil
}

// HTTPMiddleware protects standard net/http or Chi handlers using a Verifier,
// optional required scopes, and RFC 9728 WWW-Authenticate headers on 401.
func HTTPMiddleware(verifier *Verifier, resourceMetadataURL string, requiredScopes ...string) func(http.Handler) http.Handler {
	log := logger.New()
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tok, err := ExtractBearer(r.Header.Get("Authorization"))
			if err != nil {
				writeUnauthorized(w, resourceMetadataURL, "missing or invalid bearer token")
				return
			}
			claims, err := verifier.Verify(r.Context(), tok)
			if err != nil {
				log.Warn("bearer token verification failed", zap.Error(err))
				writeUnauthorized(w, resourceMetadataURL, "invalid or expired token")
				return
			}
			if len(requiredScopes) > 0 && !claims.HasAllScopes(requiredScopes) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "insufficient_scope"})
				return
			}
			ctx := InjectClaims(r.Context(), claims)
			ctx = auth.InjectUser(ctx, claimsToResolvedUser("oauth2", claims))
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func writeUnauthorized(w http.ResponseWriter, resourceMetadataURL, msg string) {
	if resourceMetadataURL != "" {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q`, resourceMetadataURL))
	} else {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized", "message": msg})
}

// Provider adapts Verifier to rodent's Huma web/auth.Provider interface.
type Provider struct {
	name     string
	verifier *Verifier
}

// NewProvider constructs a rodent web/auth.Provider backed by a JWKS Verifier.
func NewProvider(name string, verifier *Verifier) *Provider {
	if name == "" {
		name = "bearerAuth"
	}
	return &Provider{name: name, verifier: verifier}
}

func (p *Provider) Manifest() *auth.Manifest {
	return &auth.Manifest{
		Name: p.name,
		SecurityScheme: &huma.SecurityScheme{
			Type:         "http",
			Scheme:       "bearer",
			BearerFormat: "JWT",
		},
	}
}

func (p *Provider) UserResolver(ctx huma.Context) (*auth.ResolvedUser, error) {
	tok, err := ExtractBearer(ctx.Header("Authorization"))
	if err != nil {
		return nil, err
	}
	claims, err := p.verifier.Verify(ctx.Context(), tok)
	if err != nil {
		return nil, err
	}
	return claimsToResolvedUser(p.name, claims), nil
}

func (p *Provider) AuthMiddleware(ctx huma.Context, next func(ctx huma.Context)) {
	user, err := p.UserResolver(ctx)
	if err != nil {
		ctx.SetStatus(http.StatusUnauthorized)
		return
	}
	next(huma.WithContext(ctx, auth.InjectUser(ctx.Context(), user)))
}

func claimsToResolvedUser(providerName string, c *Claims) *auth.ResolvedUser {
	return &auth.ResolvedUser{
		ProviderName: providerName,
		ProviderId:   c.Subject,
		Username:     c.Subject,
		TenantID:     c.TenantID,
		Actor:        c.Actor,
		Scopes:       c.Scopes,
		Claims:       c.Raw,
	}
}
