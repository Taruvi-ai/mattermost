// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package oauthopenid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/shared/mlog"
	"github.com/mattermost/mattermost/server/public/shared/request"
	"github.com/mattermost/mattermost/server/v8/einterfaces"
)

const (
	discoveryCacheTTL        = time.Hour
	discoveryFailureCacheTTL = 5 * time.Second
	discoveryMaxBodyBytes    = 1 << 20
	discoveryPath            = "/.well-known/openid-configuration"
)

type OpenIDProvider struct {
	httpClient *http.Client

	mu        sync.Mutex
	discovery map[string]*cachedDiscovery
}

type cachedDiscovery struct {
	mu        sync.Mutex
	doc       *discoveryDocument
	err       error
	expiresAt time.Time
}

type discoveryDocument struct {
	oidc.ProviderConfig
	EndSessionEndpoint string `json:"end_session_endpoint"`
	provider           *oidc.Provider
}

type OpenIDUser struct {
	Sub               string `json:"sub"`
	Email             string `json:"email"`
	EmailVerified     bool   `json:"email_verified"`
	PreferredUsername string `json:"preferred_username"`
	GivenName         string `json:"given_name"`
	FamilyName        string `json:"family_name"`
	Name              string `json:"name"`
}

func init() {
	einterfaces.RegisterOAuthProvider(model.ServiceOpenid, newOpenIDProvider(&http.Client{Timeout: 10 * time.Second}))
}

func newOpenIDProvider(httpClient *http.Client) *OpenIDProvider {
	return &OpenIDProvider{
		httpClient: httpClient,
		discovery:  map[string]*cachedDiscovery{},
	}
}

func (u *OpenIDUser) IsValid() error {
	if u.Sub == "" {
		return errors.New("user sub can't be empty")
	}

	if u.Email == "" {
		return errors.New("user e-mail should not be empty")
	}

	return nil
}

func userFromOpenIDUser(logger mlog.LoggerIFace, u *OpenIDUser, settings *model.SSOSettings) *model.User {
	email := strings.ToLower(u.Email)

	username := strings.Split(email, "@")[0]
	if settings != nil && model.SafeDereference(settings.UsePreferredUsername) && u.PreferredUsername != "" {
		username = strings.Split(u.PreferredUsername, "@")[0]
	}

	firstName, lastName := u.GivenName, u.FamilyName
	if firstName == "" && lastName == "" && u.Name != "" {
		parts := strings.SplitN(u.Name, " ", 2)
		firstName = parts[0]
		if len(parts) == 2 {
			lastName = parts[1]
		}
	}

	authData := u.Sub

	return &model.User{
		Username:      model.CleanUsername(logger, username),
		FirstName:     firstName,
		LastName:      lastName,
		Email:         email,
		EmailVerified: u.EmailVerified,
		AuthData:      &authData,
		AuthService:   model.ServiceOpenid,
	}
}

func (p *OpenIDProvider) GetUserFromJSON(rctx request.CTX, data io.Reader, tokenUser *model.User, settings *model.SSOSettings) (*model.User, error) {
	var oidcUser OpenIDUser
	if err := json.NewDecoder(data).Decode(&oidcUser); err != nil {
		return nil, err
	}

	if err := oidcUser.IsValid(); err != nil {
		return nil, err
	}
	if tokenUser == nil || tokenUser.AuthData == nil || *tokenUser.AuthData != oidcUser.Sub {
		return nil, errors.New("OpenID UserInfo subject does not match a verified ID token")
	}

	return userFromOpenIDUser(rctx.Logger(), &oidcUser, settings), nil
}

// GetSSOSettings returns a copy of the service settings with the authorization, token and
// userinfo endpoints filled in from the discovery document, because the System Console only
// stores the discovery endpoint for OpenID Connect.
func (p *OpenIDProvider) GetSSOSettings(_ request.CTX, config *model.Config, service string) (*model.SSOSettings, error) {
	sso := config.GetSSOService(service)
	if sso == nil {
		return nil, fmt.Errorf("no SSO settings for service %q", service)
	}

	settings := *sso

	discoveryURL := strings.TrimSpace(model.SafeDereference(settings.DiscoveryEndpoint))
	if discoveryURL == "" {
		return &settings, nil
	}

	doc, err := p.getDiscovery(discoveryURL)
	if err != nil {
		return nil, err
	}

	settings.AuthEndpoint = model.NewPointer(doc.AuthURL)
	settings.TokenEndpoint = model.NewPointer(doc.TokenURL)
	settings.UserAPIEndpoint = model.NewPointer(doc.UserInfoURL)

	return &settings, nil
}

func (p *OpenIDProvider) getDiscovery(discoveryURL string) (*discoveryDocument, error) {
	p.mu.Lock()
	cached := p.discovery[discoveryURL]
	if cached == nil {
		cached = &cachedDiscovery{}
		p.discovery[discoveryURL] = cached
	}
	p.mu.Unlock()

	// Each endpoint gets one refresh at a time, including refreshes that fail.
	cached.mu.Lock()
	defer cached.mu.Unlock()
	if time.Now().Before(cached.expiresAt) {
		return cached.doc, cached.err
	}

	cached.doc, cached.err = p.fetchDiscovery(discoveryURL)
	ttl := discoveryCacheTTL
	if cached.err != nil {
		ttl = discoveryFailureCacheTTL
	}
	cached.expiresAt = time.Now().Add(ttl)
	return cached.doc, cached.err
}

func (p *OpenIDProvider) fetchDiscovery(discoveryURL string) (*discoveryDocument, error) {
	resp, err := p.httpClient.Get(discoveryURL)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch OpenID discovery document: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OpenID discovery document returned status %d", resp.StatusCode)
	}

	var doc discoveryDocument
	if err := json.NewDecoder(io.LimitReader(resp.Body, discoveryMaxBodyBytes)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("failed to parse OpenID discovery document: %w", err)
	}

	if doc.IssuerURL == "" || doc.JWKSURL == "" || doc.AuthURL == "" || doc.TokenURL == "" || doc.UserInfoURL == "" {
		return nil, errors.New("OpenID discovery document is missing issuer, JWKS or OAuth endpoints")
	}
	if issuer, standardPath := strings.CutSuffix(discoveryURL, discoveryPath); standardPath && strings.TrimSuffix(doc.IssuerURL, "/") != issuer {
		return nil, errors.New("OpenID discovery issuer does not match the configured endpoint")
	}
	// Only public signing keys belong in the discovered JWKS.
	doc.Algorithms = slices.DeleteFunc(doc.Algorithms, func(alg string) bool {
		return alg == "none" || strings.HasPrefix(alg, "HS")
	})
	doc.provider = doc.ProviderConfig.NewProvider(oidc.ClientContext(context.Background(), p.httpClient))
	return &doc, nil
}

func (p *OpenIDProvider) ValidateIDToken(rctx request.CTX, rawIDToken, accessToken string, settings *model.SSOSettings) (*model.User, error) {
	if rawIDToken == "" {
		return nil, errors.New("OpenID token response is missing an ID token")
	}
	if settings == nil {
		return nil, errors.New("OpenID token validation requires service settings")
	}
	discoveryURL := strings.TrimSpace(model.SafeDereference(settings.DiscoveryEndpoint))
	clientID := model.SafeDereference(settings.Id)
	if discoveryURL == "" || clientID == "" {
		return nil, errors.New("OpenID token validation requires a discovery endpoint and client ID")
	}
	doc, err := p.getDiscovery(discoveryURL)
	if err != nil {
		return nil, err
	}

	token, err := doc.provider.Verifier(&oidc.Config{ClientID: clientID}).Verify(rctx.Context(), rawIDToken)
	if err != nil {
		return nil, fmt.Errorf("OpenID ID token verification failed: %w", err)
	}
	if token.Issuer != doc.IssuerURL || token.Subject == "" {
		return nil, errors.New("OpenID ID token has an invalid issuer or subject")
	}
	var claims struct {
		AuthorizedParty string `json:"azp"`
	}
	if err := token.Claims(&claims); err != nil {
		return nil, fmt.Errorf("failed to parse OpenID ID token claims: %w", err)
	}
	if (claims.AuthorizedParty != "" || len(token.Audience) > 1) && claims.AuthorizedParty != clientID {
		return nil, errors.New("OpenID ID token authorized party does not match the client ID")
	}
	if token.AccessTokenHash != "" {
		if err := token.VerifyAccessToken(accessToken); err != nil {
			return nil, fmt.Errorf("OpenID ID token and access token do not match: %w", err)
		}
	}
	return &model.User{AuthData: model.NewPointer(token.Subject), AuthService: model.ServiceOpenid}, nil
}

func (p *OpenIDProvider) GetUserFromIdToken(_ request.CTX, _ string) (*model.User, error) {
	return nil, errors.New("OpenID token validation requires service settings")
}

func (p *OpenIDProvider) IsSameUser(_ request.CTX, dbUser, oauthUser *model.User) bool {
	return dbUser.AuthData != nil && oauthUser.AuthData != nil && *dbUser.AuthData == *oauthUser.AuthData
}

func (p *OpenIDProvider) GetEndSessionEndpoint(config *model.Config, service string) (string, error) {
	sso := config.GetSSOService(service)
	if sso == nil || !model.SafeDereference(sso.Enable) {
		return "", nil
	}

	discoveryURL := strings.TrimSpace(model.SafeDereference(sso.DiscoveryEndpoint))
	if discoveryURL == "" {
		return "", nil
	}

	doc, err := p.getDiscovery(discoveryURL)
	if err != nil {
		return "", err
	}

	return doc.EndSessionEndpoint, nil
}
