// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package oauthopenid

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/shared/request"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func userInfoJSON(t *testing.T, u OpenIDUser) *bytes.Reader {
	t.Helper()
	b, err := json.Marshal(u)
	require.NoError(t, err)
	return bytes.NewReader(b)
}

func TestGetUserFromJSON(t *testing.T) {
	rctx := request.TestContext(t)
	provider := newOpenIDProvider(http.DefaultClient)

	keycloakUser := OpenIDUser{
		Sub:               "48a9e2f5-2968-400e-bf3a-610f5716dcda",
		Email:             "PrajwalDivate@EOXVantage.com",
		EmailVerified:     true,
		PreferredUsername: "prajwals",
		GivenName:         "Prajwal K",
		FamilyName:        "Divate",
	}
	tokenUser := &model.User{AuthData: model.NewPointer(keycloakUser.Sub)}

	t.Run("maps standard claims", func(t *testing.T) {
		user, err := provider.GetUserFromJSON(rctx, userInfoJSON(t, keycloakUser), tokenUser, nil)
		require.NoError(t, err)

		assert.Equal(t, keycloakUser.Sub, *user.AuthData)
		assert.Equal(t, model.ServiceOpenid, user.AuthService)
		assert.Equal(t, "prajwaldivate@eoxvantage.com", user.Email)
		assert.True(t, user.EmailVerified)
		assert.Equal(t, "Prajwal K", user.FirstName)
		assert.Equal(t, "Divate", user.LastName)
		assert.Equal(t, "prajwaldivate", user.Username)
	})

	t.Run("uses preferred_username when enabled", func(t *testing.T) {
		settings := &model.SSOSettings{UsePreferredUsername: model.NewPointer(true)}
		user, err := provider.GetUserFromJSON(rctx, userInfoJSON(t, keycloakUser), tokenUser, settings)
		require.NoError(t, err)
		assert.Equal(t, "prajwals", user.Username)
	})

	t.Run("falls back to email when preferred_username is empty", func(t *testing.T) {
		u := keycloakUser
		u.PreferredUsername = ""
		settings := &model.SSOSettings{UsePreferredUsername: model.NewPointer(true)}
		user, err := provider.GetUserFromJSON(rctx, userInfoJSON(t, u), tokenUser, settings)
		require.NoError(t, err)
		assert.Equal(t, "prajwaldivate", user.Username)
	})

	t.Run("splits name when given and family names are missing", func(t *testing.T) {
		u := OpenIDUser{Sub: keycloakUser.Sub, Email: "anuj@example.com", Name: "Anuj K Vadecha"}
		user, err := provider.GetUserFromJSON(rctx, userInfoJSON(t, u), tokenUser, nil)
		require.NoError(t, err)
		assert.Equal(t, "Anuj", user.FirstName)
		assert.Equal(t, "K Vadecha", user.LastName)
		assert.False(t, user.EmailVerified)
	})

	t.Run("rejects missing sub", func(t *testing.T) {
		u := keycloakUser
		u.Sub = ""
		_, err := provider.GetUserFromJSON(rctx, userInfoJSON(t, u), tokenUser, nil)
		require.Error(t, err)
	})

	t.Run("rejects missing email", func(t *testing.T) {
		u := keycloakUser
		u.Email = ""
		_, err := provider.GetUserFromJSON(rctx, userInfoJSON(t, u), tokenUser, nil)
		require.Error(t, err)
	})

	t.Run("rejects invalid json", func(t *testing.T) {
		_, err := provider.GetUserFromJSON(rctx, strings.NewReader("not json"), tokenUser, nil)
		require.Error(t, err)
	})

	t.Run("rejects UserInfo with a different subject", func(t *testing.T) {
		u := keycloakUser
		u.Sub = "other-subject"
		_, err := provider.GetUserFromJSON(rctx, userInfoJSON(t, u), tokenUser, nil)
		require.Error(t, err)
	})

	t.Run("requires an identity from a validated token", func(t *testing.T) {
		_, err := provider.GetUserFromJSON(rctx, userInfoJSON(t, keycloakUser), nil, nil)
		require.Error(t, err)
	})
}

func TestGetSSOSettings(t *testing.T) {
	rctx := request.TestContext(t)

	newConfig := func(discoveryURL string) *model.Config {
		cfg := &model.Config{}
		cfg.SetDefaults()
		cfg.OpenIdSettings.DiscoveryEndpoint = model.NewPointer(discoveryURL)
		return cfg
	}

	t.Run("fills endpoints from the discovery document and caches it", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"issuer":"https://kc.example",
				"authorization_endpoint":"https://kc.example/auth",
				"token_endpoint":"https://kc.example/token",
				"userinfo_endpoint":"https://kc.example/userinfo",
				"jwks_uri":"https://kc.example/jwks"
			}`))
		}))
		defer server.Close()

		provider := newOpenIDProvider(server.Client())
		cfg := newConfig(server.URL)

		settings, err := provider.GetSSOSettings(rctx, cfg, model.ServiceOpenid)
		require.NoError(t, err)
		assert.Equal(t, "https://kc.example/auth", *settings.AuthEndpoint)
		assert.Equal(t, "https://kc.example/token", *settings.TokenEndpoint)
		assert.Equal(t, "https://kc.example/userinfo", *settings.UserAPIEndpoint)
		assert.Empty(t, *cfg.OpenIdSettings.AuthEndpoint, "the stored config must not be modified")

		_, err = provider.GetSSOSettings(rctx, cfg, model.ServiceOpenid)
		require.NoError(t, err)
		assert.Equal(t, int32(1), hits.Load())

		_, err = provider.GetSSOSettings(rctx, newConfig(server.URL+"/.well-known/openid-configuration"), model.ServiceOpenid)
		require.Error(t, err, "standard discovery must advertise the configured issuer")
	})

	t.Run("returns the configured settings when there is no discovery endpoint", func(t *testing.T) {
		provider := newOpenIDProvider(http.DefaultClient)
		cfg := newConfig("")
		cfg.OpenIdSettings.AuthEndpoint = model.NewPointer("https://manual.example/auth")

		settings, err := provider.GetSSOSettings(rctx, cfg, model.ServiceOpenid)
		require.NoError(t, err)
		assert.Equal(t, "https://manual.example/auth", *settings.AuthEndpoint)
	})

	t.Run("errors when the discovery document lacks endpoints", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"issuer":"https://kc.example"}`))
		}))
		defer server.Close()

		provider := newOpenIDProvider(server.Client())
		_, err := provider.GetSSOSettings(rctx, newConfig(server.URL), model.ServiceOpenid)
		require.Error(t, err)
	})

	t.Run("errors when the discovery endpoint does not return 200", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()

		provider := newOpenIDProvider(server.Client())
		_, err := provider.GetSSOSettings(rctx, newConfig(server.URL), model.ServiceOpenid)
		require.Error(t, err)
	})

	t.Run("shares failures during an outage", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer server.Close()

		provider := newOpenIDProvider(server.Client())
		cfg := newConfig(server.URL)
		var callers sync.WaitGroup
		for range 8 {
			callers.Go(func() {
				_, err := provider.GetSSOSettings(rctx, cfg, model.ServiceOpenid)
				assert.Error(t, err)
			})
		}
		callers.Wait()
		assert.Equal(t, int32(1), hits.Load())
	})
}

func TestIsSameUser(t *testing.T) {
	rctx := request.TestContext(t)
	provider := newOpenIDProvider(http.DefaultClient)

	dbUser := &model.User{AuthData: model.NewPointer("sub-1")}

	assert.True(t, provider.IsSameUser(rctx, dbUser, &model.User{AuthData: model.NewPointer("sub-1")}))
	assert.False(t, provider.IsSameUser(rctx, dbUser, &model.User{AuthData: model.NewPointer("sub-2")}))
	assert.False(t, provider.IsSameUser(rctx, dbUser, &model.User{}))
}

func TestGetEndSessionEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{
			"issuer":"https://kc.example",
			"authorization_endpoint":"https://kc.example/auth",
			"token_endpoint":"https://kc.example/token",
			"userinfo_endpoint":"https://kc.example/userinfo",
			"jwks_uri":"https://kc.example/jwks",
			"end_session_endpoint":"https://kc.example/logout"
		}`))
	}))
	defer server.Close()

	provider := newOpenIDProvider(server.Client())
	cfg := &model.Config{}
	cfg.SetDefaults()
	cfg.OpenIdSettings.Enable = model.NewPointer(true)
	cfg.OpenIdSettings.DiscoveryEndpoint = model.NewPointer(server.URL)

	endpoint, err := provider.GetEndSessionEndpoint(cfg, model.ServiceOpenid)
	require.NoError(t, err)
	assert.Equal(t, "https://kc.example/logout", endpoint)
}

func TestValidateIDToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		issuer := "http://" + r.Host
		switch r.URL.Path {
		case "/configured-discovery":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                                issuer,
				"authorization_endpoint":                issuer + "/auth",
				"token_endpoint":                        issuer + "/token",
				"userinfo_endpoint":                     issuer + "/userinfo",
				"jwks_uri":                              issuer + "/keys",
				"id_token_signing_alg_values_supported": []string{"RS256"},
			})
		case "/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
				"kty": "RSA",
				"alg": "RS256",
				"use": "sig",
				"n":   base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
			}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	provider := newOpenIDProvider(server.Client())
	settings := &model.SSOSettings{
		DiscoveryEndpoint: model.NewPointer(server.URL + "/configured-discovery"),
		Id:                model.NewPointer("chat-client"),
	}
	rctx := request.TestContext(t)
	accessToken := "test-access-token"
	tokenHash := sha256.Sum256([]byte(accessToken))
	for _, tt := range []struct {
		name   string
		claims map[string]any
		key    *rsa.PrivateKey
	}{
		{name: "accepts a valid token"},
		{name: "rejects a token signed with a different key", key: otherKey},
		{name: "rejects the wrong issuer", claims: map[string]any{"iss": "https://issuer.example"}},
		{name: "rejects the wrong audience", claims: map[string]any{"aud": "other-client"}},
		{name: "rejects an expired token", claims: map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}},
		{name: "rejects a missing subject", claims: map[string]any{"sub": ""}},
		{name: "rejects a different authorized party", claims: map[string]any{"azp": "other-client"}},
		{name: "rejects an access token hash mismatch", claims: map[string]any{"at_hash": "unrelated-access-token-hash"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			claims := jwt.MapClaims{
				"iss":     server.URL,
				"sub":     "local-test-subject",
				"aud":     "chat-client",
				"exp":     time.Now().Add(time.Hour).Unix(),
				"at_hash": base64.RawURLEncoding.EncodeToString(tokenHash[:len(tokenHash)/2]),
			}
			for name, value := range tt.claims {
				claims[name] = value
			}
			signingKey := key
			if tt.key != nil {
				signingKey = tt.key
			}
			rawToken, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(signingKey)
			require.NoError(t, err)

			user, err := provider.ValidateIDToken(rctx, rawToken, accessToken, settings)
			if tt.claims != nil || tt.key != nil {
				require.Error(t, err)
				assert.Nil(t, user)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, user.AuthData)
			assert.Equal(t, "local-test-subject", *user.AuthData)
		})
	}

	_, err = provider.ValidateIDToken(rctx, "", accessToken, settings)
	require.Error(t, err)
}
