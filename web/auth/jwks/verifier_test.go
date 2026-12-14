package jwks

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	testIssuer   = "https://auth.example.com"
	testAudience = "https://api.example.com"
)

func signEdDSA(t *testing.T, kid string, priv ed25519.PrivateKey, claims map[string]any) string {
	t.Helper()
	hdrJSON, err := json.Marshal(map[string]string{"alg": "EdDSA", "typ": "JWT", "kid": kid})
	require.NoError(t, err)
	payJSON, err := json.Marshal(claims)
	require.NoError(t, err)
	input := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(payJSON)
	sig := ed25519.Sign(priv, []byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func signRS256(t *testing.T, kid string, priv *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	hdrJSON, err := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid})
	require.NoError(t, err)
	payJSON, err := json.Marshal(claims)
	require.NoError(t, err)
	input := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(payJSON)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	require.NoError(t, err)
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func ed25519JWK(kid string, pub ed25519.PublicKey) JWK {
	return JWK{
		Kty: "OKP",
		Kid: kid,
		Alg: "EdDSA",
		Use: "sig",
		Crv: "Ed25519",
		X:   base64.RawURLEncoding.EncodeToString(pub),
	}
}

func rsaJWK(kid string, pub *rsa.PublicKey) JWK {
	return JWK{
		Kty: "RSA",
		Kid: kid,
		Alg: "RS256",
		Use: "sig",
		N:   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		E:   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
}

func TestVerifier(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	v, err := NewVerifier(Config{
		Issuer:   testIssuer,
		Audience: testAudience,
		KeySource: &StaticKeySource{
			Keys: map[string]PublicKeyEntry{
				"ed-1":  {Kid: "ed-1", Alg: "EdDSA", Key: edPub},
				"rsa-1": {Kid: "rsa-1", Alg: "RS256", Key: &rsaPriv.PublicKey},
			},
		},
		MaxTTL: 15 * time.Minute,
		Now:    func() time.Time { return now },
	})
	require.NoError(t, err)

	baseClaims := func() map[string]any {
		return map[string]any{
			"iss":       testIssuer,
			"aud":       testAudience,
			"sub":       "principal:123",
			"act":       "user:456",
			"tenant_id": "tenant:abc",
			"scope":     "items:read items:write",
			"resource":  "res-42",
			"iat":       now.Unix(),
			"exp":       now.Add(10 * time.Minute).Unix(),
		}
	}

	t.Run("valid EdDSA token", func(t *testing.T) {
		c, err := v.Verify(context.Background(), signEdDSA(t, "ed-1", edPriv, baseClaims()))
		require.NoError(t, err)
		require.Equal(t, "principal:123", c.Subject)
		require.Equal(t, "user:456", c.Actor)
		require.Equal(t, "tenant:abc", c.TenantID)
		require.Equal(t, "res-42", c.StringClaim("resource"))
		require.True(t, c.HasScope("items:write"))
		require.False(t, c.HasScope("items:delete"))
	})

	t.Run("valid RS256 token", func(t *testing.T) {
		_, err := v.Verify(context.Background(), signRS256(t, "rsa-1", rsaPriv, baseClaims()))
		require.NoError(t, err)
	})

	payBytes, err := json.Marshal(baseClaims())
	require.NoError(t, err)
	payB64 := base64.RawURLEncoding.EncodeToString(payBytes)

	rejectCases := []struct {
		name  string
		token func() string
	}{
		{
			name: "alg none rejected",
			token: func() string {
				hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","kid":"ed-1"}`))
				return hdr + "." + payB64 + "."
			},
		},
		{
			name: "HS256 confusion rejected",
			token: func() string {
				hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","kid":"ed-1"}`))
				return hdr + "." + payB64 + ".sig"
			},
		},
		{
			name: "expired token rejected",
			token: func() string {
				c := baseClaims()
				c["iat"] = now.Add(-20 * time.Minute).Unix()
				c["exp"] = now.Add(-5 * time.Minute).Unix()
				return signEdDSA(t, "ed-1", edPriv, c)
			},
		},
		{
			name: "lifetime exceeding MaxTTL rejected",
			token: func() string {
				c := baseClaims()
				c["exp"] = now.Add(16 * time.Minute).Unix()
				return signEdDSA(t, "ed-1", edPriv, c)
			},
		},
		{
			name: "wrong audience rejected",
			token: func() string {
				c := baseClaims()
				c["aud"] = "https://other.example.com"
				return signEdDSA(t, "ed-1", edPriv, c)
			},
		},
		{
			name: "wrong issuer rejected",
			token: func() string {
				c := baseClaims()
				c["iss"] = "https://evil.example.com"
				return signEdDSA(t, "ed-1", edPriv, c)
			},
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v.Verify(context.Background(), tc.token())
			require.Error(t, err)
		})
	}
}

func TestRemoteKeySourceRotationAndHTTPMiddleware(t *testing.T) {
	curTime := time.Unix(1800000000, 0).UTC()
	pub1, priv1, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pub2, priv2, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	var phase atomic.Int32
	var fetches atomic.Int32
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches.Add(1)
		keys := []JWK{ed25519JWK("k1", pub1), rsaJWK("r1", &rsaPriv.PublicKey)}
		if phase.Load() == 1 {
			keys = append(keys, ed25519JWK("k2", pub2))
		}
		require.NoError(t, json.NewEncoder(w).Encode(JWKS{Keys: keys}))
	}))
	defer jwksSrv.Close()

	v, err := NewVerifier(Config{
		Issuer:   testIssuer,
		Audience: testAudience,
		KeySource: &RemoteKeySource{
			URL:                jwksSrv.URL,
			CacheTTL:           5 * time.Minute,
			MinRefreshInterval: 10 * time.Second,
			Now:                func() time.Time { return curTime },
		},
		Now: func() time.Time { return curTime },
	})
	require.NoError(t, err)

	tok1 := signEdDSA(t, "k1", priv1, map[string]any{
		"iss":   testIssuer,
		"aud":   testAudience,
		"sub":   "user:1",
		"scope": "items:read",
		"iat":   curTime.Unix(),
		"exp":   curTime.Add(5 * time.Minute).Unix(),
	})
	_, err = v.Verify(context.Background(), tok1)
	require.NoError(t, err)
	_, err = v.Verify(context.Background(), tok1)
	require.NoError(t, err)
	require.Equal(t, int32(1), fetches.Load())

	phase.Store(1)
	curTime = curTime.Add(15 * time.Second)
	tok2 := signEdDSA(t, "k2", priv2, map[string]any{
		"iss":   testIssuer,
		"aud":   testAudience,
		"sub":   "user:1",
		"scope": "items:read",
		"iat":   curTime.Unix(),
		"exp":   curTime.Add(5 * time.Minute).Unix(),
	})
	_, err = v.Verify(context.Background(), tok2)
	require.NoError(t, err)
	require.Equal(t, int32(2), fetches.Load())

	metaURL := testAudience + "/.well-known/oauth-protected-resource"
	handler := HTTPMiddleware(v, metaURL, "items:write")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NotNil(t, ClaimsFromContext(r.Context()))
		w.WriteHeader(http.StatusOK)
	}))

	rec401 := httptest.NewRecorder()
	handler.ServeHTTP(rec401, httptest.NewRequest(http.MethodPost, "/protected", nil))
	require.Equal(t, http.StatusUnauthorized, rec401.Code)
	require.Contains(t, rec401.Header().Get("WWW-Authenticate"), metaURL)

	rec403 := httptest.NewRecorder()
	req403 := httptest.NewRequest(http.MethodPost, "/protected", nil)
	req403.Header.Set("Authorization", "Bearer "+tok2)
	handler.ServeHTTP(rec403, req403)
	require.Equal(t, http.StatusForbidden, rec403.Code)

	metaRec := httptest.NewRecorder()
	ProtectedResourceMetadataHandler(ProtectedResourceMetadata{
		Resource:             testAudience,
		AuthorizationServers: []string{testIssuer},
		ScopesSupported:      []string{"items:read", "items:write"},
	}).ServeHTTP(metaRec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", nil))
	require.Equal(t, http.StatusOK, metaRec.Code)
	require.Contains(t, metaRec.Body.String(), testIssuer)
}
