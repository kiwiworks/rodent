package jwks

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"sync"
	"time"

	"github.com/kiwiworks/rodent/errors"
)

const (
	defaultCacheTTL           = 5 * time.Minute
	defaultMinRefreshInterval = 15 * time.Second
	maxJWKSBodyBytes          = 1 << 20 // 1 MiB
)

// JWK represents a minimal JSON Web Key (RFC 7517) for asymmetric verification.
type JWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid,omitempty"`
	Alg string `json:"alg,omitempty"`
	Use string `json:"use,omitempty"`
	// OKP (Ed25519)
	Crv string `json:"crv,omitempty"`
	X   string `json:"x,omitempty"`
	// RSA
	N string `json:"n,omitempty"`
	E string `json:"e,omitempty"`
}

// JWKS is a JSON Web Key Set document.
type JWKS struct {
	Keys []JWK `json:"keys"`
}

// PublicKeyEntry binds a parsed asymmetric public key with optional algorithm pinning.
type PublicKeyEntry struct {
	Kid string
	Alg string
	Key crypto.PublicKey
}

// ParseJWK decodes an Ed25519 (OKP/Ed25519) or RSA JWK into a crypto.PublicKey.
func ParseJWK(jwk JWK) (PublicKeyEntry, error) {
	if jwk.Use != "" && jwk.Use != "sig" {
		return PublicKeyEntry{}, errors.Newf("unsupported JWK use %q", jwk.Use)
	}
	switch jwk.Kty {
	case "OKP":
		if jwk.Crv != "Ed25519" {
			return PublicKeyEntry{}, errors.Newf("unsupported OKP curve %q", jwk.Crv)
		}
		raw, err := base64.RawURLEncoding.DecodeString(jwk.X)
		if err != nil {
			return PublicKeyEntry{}, errors.Wrapf(err, "decode Ed25519 x")
		}
		if len(raw) != ed25519.PublicKeySize {
			return PublicKeyEntry{}, errors.Newf("invalid Ed25519 key length %d", len(raw))
		}
		alg := jwk.Alg
		if alg == "" {
			alg = "EdDSA"
		}
		if alg != "EdDSA" {
			return PublicKeyEntry{}, errors.Newf("incompatible alg %q for Ed25519", alg)
		}
		return PublicKeyEntry{Kid: jwk.Kid, Alg: alg, Key: ed25519.PublicKey(raw)}, nil

	case "RSA":
		nBytes, err := base64.RawURLEncoding.DecodeString(jwk.N)
		if err != nil {
			return PublicKeyEntry{}, errors.Wrapf(err, "decode RSA n")
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(jwk.E)
		if err != nil {
			return PublicKeyEntry{}, errors.Wrapf(err, "decode RSA e")
		}
		n := new(big.Int).SetBytes(nBytes)
		e := new(big.Int).SetBytes(eBytes)
		if n.BitLen() < 2048 {
			return PublicKeyEntry{}, errors.Newf("RSA key too small (%d bits < 2048)", n.BitLen())
		}
		if !e.IsInt64() || e.Int64() < 3 {
			return PublicKeyEntry{}, errors.Newf("invalid RSA exponent")
		}
		alg := jwk.Alg
		if alg == "" {
			alg = "RS256"
		}
		if alg != "RS256" {
			return PublicKeyEntry{}, errors.Newf("unsupported RSA alg %q", alg)
		}
		return PublicKeyEntry{
			Kid: jwk.Kid,
			Alg: alg,
			Key: &rsa.PublicKey{N: n, E: int(e.Int64())},
		}, nil

	default:
		return PublicKeyEntry{}, errors.Newf("unsupported JWK kty %q", jwk.Kty)
	}
}

// KeySource resolves a verification key by JWT kid.
type KeySource interface {
	Key(ctx context.Context, kid string) (PublicKeyEntry, error)
}

// StaticKeySource holds an immutable map of kid -> PublicKeyEntry (useful for tests or pinned keys).
type StaticKeySource struct {
	Keys map[string]PublicKeyEntry
}

func (s *StaticKeySource) Key(_ context.Context, kid string) (PublicKeyEntry, error) {
	if s == nil {
		return PublicKeyEntry{}, errors.Newf("nil static key source")
	}
	if entry, ok := s.Keys[kid]; ok {
		return entry, nil
	}
	return PublicKeyEntry{}, errors.Newf("unknown kid %q", kid)
}

// RemoteKeySource fetches and caches a JWKS document over HTTP(S) with
// rate-limited refresh-on-unknown-kid to support zero-downtime key rotation
// without allowing JWKS-flood DoS.
type RemoteKeySource struct {
	URL                string
	Client             *http.Client
	CacheTTL           time.Duration
	MinRefreshInterval time.Duration
	Now                func() time.Time

	mu          sync.RWMutex
	keys        map[string]PublicKeyEntry
	fetchedAt   time.Time
	lastAttempt time.Time
}

func (r *RemoteKeySource) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *RemoteKeySource) cacheTTL() time.Duration {
	if r.CacheTTL > 0 {
		return r.CacheTTL
	}
	return defaultCacheTTL
}

func (r *RemoteKeySource) minRefresh() time.Duration {
	if r.MinRefreshInterval > 0 {
		return r.MinRefreshInterval
	}
	return defaultMinRefreshInterval
}

func (r *RemoteKeySource) Key(ctx context.Context, kid string) (PublicKeyEntry, error) {
	if kid == "" {
		return PublicKeyEntry{}, errors.Newf("missing JWT kid header")
	}

	now := r.now()
	r.mu.RLock()
	if r.keys != nil && now.Sub(r.fetchedAt) < r.cacheTTL() {
		if entry, ok := r.keys[kid]; ok {
			r.mu.RUnlock()
			return entry, nil
		}
	}
	r.mu.RUnlock()

	if err := r.refresh(ctx); err != nil {
		// Fall back to cached key if still present and refresh failed transiently.
		r.mu.RLock()
		entry, ok := r.keys[kid]
		r.mu.RUnlock()
		if ok {
			return entry, nil
		}
		return PublicKeyEntry{}, err
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	if entry, ok := r.keys[kid]; ok {
		return entry, nil
	}
	return PublicKeyEntry{}, errors.Newf("unknown kid %q", kid)
}

func (r *RemoteKeySource) refresh(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	if !r.lastAttempt.IsZero() && now.Sub(r.lastAttempt) < r.minRefresh() && r.keys != nil {
		return nil
	}
	r.lastAttempt = now

	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL, nil)
	if err != nil {
		return errors.Wrapf(err, "build JWKS request")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return errors.Wrapf(err, "fetch JWKS %s", r.URL)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.Newf("fetch JWKS %s: unexpected HTTP %d", r.URL, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBodyBytes))
	if err != nil {
		return errors.Wrapf(err, "read JWKS body")
	}

	var doc JWKS
	if err := json.Unmarshal(body, &doc); err != nil {
		return errors.Wrapf(err, "decode JWKS JSON")
	}

	parsed := make(map[string]PublicKeyEntry, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Kid == "" {
			continue
		}
		entry, err := ParseJWK(k)
		if err != nil {
			continue
		}
		parsed[entry.Kid] = entry
	}
	if len(parsed) == 0 {
		return errors.Newf("JWKS contained no usable Ed25519 or RSA signing keys")
	}

	r.keys = parsed
	r.fetchedAt = r.now()
	return nil
}
