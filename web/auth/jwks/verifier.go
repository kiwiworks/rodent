package jwks

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"github.com/kiwiworks/rodent/errors"
)

const (
	defaultClockSkew = 30 * time.Second
	defaultMaxTTL    = 15 * time.Minute
)

// Config controls JWT verification policy.
type Config struct {
	Issuer    string `envconfig:"ISSUER"`
	Audience  string `envconfig:"AUDIENCE"`
	JWKSURL   string `envconfig:"JWKS_URL"`
	KeySource KeySource
	// MaxTTL rejects tokens whose (exp - iat) exceeds this duration.
	// Defaults to 15m when zero. Set negative to disable the lifetime cap.
	MaxTTL    time.Duration `envconfig:"MAX_TTL" default:"15m"`
	ClockSkew time.Duration `envconfig:"CLOCK_SKEW" default:"30s"`
	Now       func() time.Time
}

// Claims holds verified standard OAuth 2.1 / OIDC JWT claims plus raw claims.
type Claims struct {
	Issuer    string
	Subject   string
	Actor     string
	TenantID  string
	Audience  []string
	Scopes    []string
	ID        string
	IssuedAt  time.Time
	NotBefore time.Time
	ExpiresAt time.Time
	Raw       map[string]any
}

// StringClaim returns a top-level string claim from Raw, or "" if absent/non-string.
func (c *Claims) StringClaim(key string) string {
	if c == nil || c.Raw == nil {
		return ""
	}
	v, _ := c.Raw[key].(string)
	return v
}

// HasScope reports whether the token carries the named OAuth scope.
func (c *Claims) HasScope(scope string) bool {
	if c == nil {
		return false
	}
	for _, s := range c.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// HasAllScopes reports whether the token carries every required OAuth scope.
func (c *Claims) HasAllScopes(required []string) bool {
	for _, r := range required {
		if !c.HasScope(r) {
			return false
		}
	}
	return true
}

// Verifier validates EdDSA and RS256 JWTs against a KeySource.
type Verifier struct {
	cfg Config
}

// NewVerifier constructs a strict asymmetric JWT verifier.
func NewVerifier(cfg Config) (*Verifier, error) {
	if cfg.Issuer == "" {
		return nil, errors.Newf("jwks verifier requires Issuer")
	}
	if cfg.Audience == "" {
		return nil, errors.Newf("jwks verifier requires Audience")
	}
	if cfg.KeySource == nil {
		if cfg.JWKSURL == "" {
			return nil, errors.Newf("jwks verifier requires KeySource or JWKSURL")
		}
		cfg.KeySource = &RemoteKeySource{URL: cfg.JWKSURL}
	}
	if cfg.ClockSkew == 0 {
		cfg.ClockSkew = defaultClockSkew
	}
	if cfg.MaxTTL == 0 {
		cfg.MaxTTL = defaultMaxTTL
	}
	return &Verifier{cfg: cfg}, nil
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ,omitempty"`
	Kid string `json:"kid"`
}

func (v *Verifier) now() time.Time {
	if v.cfg.Now != nil {
		return v.cfg.Now()
	}
	return time.Now()
}

// Verify parses, verifies the cryptographic signature, and enforces all policy claims.
func (v *Verifier) Verify(ctx context.Context, rawToken string) (*Claims, error) {
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		return nil, errors.Newf("malformed JWT")
	}

	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.Wrapf(err, "decode JWT header")
	}
	var hdr jwtHeader
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return nil, errors.Wrapf(err, "parse JWT header")
	}

	// Strictly allowlist asymmetric algorithms only (blocks alg:none & HS256 confusion).
	if hdr.Alg != "EdDSA" && hdr.Alg != "RS256" {
		return nil, errors.Newf("disallowed JWT alg %q", hdr.Alg)
	}
	if hdr.Kid == "" {
		return nil, errors.Newf("JWT missing kid header")
	}

	entry, err := v.cfg.KeySource.Key(ctx, hdr.Kid)
	if err != nil {
		return nil, errors.Wrapf(err, "resolve signing key")
	}
	if entry.Alg != "" && entry.Alg != hdr.Alg {
		return nil, errors.Newf("JWT alg %q does not match key alg %q", hdr.Alg, entry.Alg)
	}

	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.Wrapf(err, "decode JWT signature")
	}
	signingInput := []byte(parts[0] + "." + parts[1])
	if err := verifySignature(hdr.Alg, entry.Key, signingInput, sig); err != nil {
		return nil, err
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.Wrapf(err, "decode JWT payload")
	}
	var raw map[string]any
	if err := json.Unmarshal(payloadBytes, &raw); err != nil {
		return nil, errors.Wrapf(err, "parse JWT payload")
	}

	return v.validateClaims(raw)
}

func verifySignature(alg string, key crypto.PublicKey, input, sig []byte) error {
	switch alg {
	case "EdDSA":
		pub, ok := key.(ed25519.PublicKey)
		if !ok {
			return errors.Newf("key is not Ed25519")
		}
		if !ed25519.Verify(pub, input, sig) {
			return errors.Newf("invalid EdDSA signature")
		}
		return nil
	case "RS256":
		pub, ok := key.(*rsa.PublicKey)
		if !ok {
			return errors.Newf("key is not RSA")
		}
		sum := sha256.Sum256(input)
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
			return errors.Newf("invalid RS256 signature")
		}
		return nil
	default:
		return errors.Newf("unsupported alg %q", alg)
	}
}

func (v *Verifier) validateClaims(raw map[string]any) (*Claims, error) {
	now := v.now()
	skew := v.cfg.ClockSkew

	iss, _ := raw["iss"].(string)
	if iss != v.cfg.Issuer {
		return nil, errors.Newf("invalid iss %q", iss)
	}
	sub, _ := raw["sub"].(string)
	if sub == "" {
		return nil, errors.Newf("missing sub claim")
	}

	aud := parseStringList(raw["aud"])
	if !containsString(aud, v.cfg.Audience) {
		return nil, errors.Newf("token audience %v does not include %q", aud, v.cfg.Audience)
	}

	expUnix, ok := parseNumericClaim(raw["exp"])
	if !ok {
		return nil, errors.Newf("missing exp claim")
	}
	exp := time.Unix(expUnix, 0).UTC()
	if now.After(exp.Add(skew)) {
		return nil, errors.Newf("token expired")
	}

	var iat time.Time
	if iatUnix, hasIat := parseNumericClaim(raw["iat"]); hasIat {
		iat = time.Unix(iatUnix, 0).UTC()
		if iat.After(now.Add(skew)) {
			return nil, errors.Newf("token iat is in the future")
		}
	} else if v.cfg.MaxTTL > 0 {
		return nil, errors.Newf("missing iat claim required for MaxTTL enforcement")
	}

	if v.cfg.MaxTTL > 0 && exp.Sub(iat) > v.cfg.MaxTTL {
		return nil, errors.Newf("token lifetime %s exceeds max TTL %s", exp.Sub(iat), v.cfg.MaxTTL)
	}

	var nbf time.Time
	if nbfUnix, hasNbf := parseNumericClaim(raw["nbf"]); hasNbf {
		nbf = time.Unix(nbfUnix, 0).UTC()
		if now.Add(skew).Before(nbf) {
			return nil, errors.Newf("token not yet valid (nbf)")
		}
	}

	act, _ := raw["act"].(string)
	tenantID, _ := raw["tenant_id"].(string)
	jti, _ := raw["jti"].(string)
	scopes := parseScopes(raw["scope"])

	return &Claims{
		Issuer:    iss,
		Subject:   sub,
		Actor:     act,
		TenantID:  tenantID,
		Audience:  aud,
		Scopes:    scopes,
		ID:        jti,
		IssuedAt:  iat,
		NotBefore: nbf,
		ExpiresAt: exp,
		Raw:       raw,
	}, nil
}

func parseNumericClaim(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}

func parseStringList(v any) []string {
	switch t := v.(type) {
	case string:
		if t == "" {
			return nil
		}
		return []string{t}
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func parseScopes(v any) []string {
	switch t := v.(type) {
	case string:
		return strings.Fields(t)
	case []any:
		return parseStringList(t)
	default:
		return nil
	}
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
