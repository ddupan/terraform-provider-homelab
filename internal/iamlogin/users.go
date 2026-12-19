package iamlogin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// UsersReadScope is the permission iam-login requires to look users up (docs/client-management.md).
const UsersReadScope = "iam.users.read"

// User is one account found by username.
type User struct {
	Sub         string `json:"sub"`
	Username    string `json:"username"`
	DisplayName string `json:"displayName"`
	Directory   string `json:"directory"`
}

// ErrNoUser is returned when no account has the username.
var ErrNoUser = errors.New("no such user")

// Users looks accounts up with an access token iam-login issued to a machine client (client_credentials,
// authenticated by the caller's JWT-SVID), not the SVID itself: iam-login grants the lookup by scope.
type Users struct{ api *Client }

func NewUsers(endpoint string, token TokenSource, httpClient *http.Client) (*Users, error) {
	api, err := New(endpoint, token, httpClient)
	if err != nil {
		return nil, err
	}
	return &Users{api: api}, nil
}

// ByUsername returns the one account with the username. Usernames are unique within a directory, so several
// directories may each have one; that is an error rather than a guess.
func (u *Users) ByUsername(ctx context.Context, username string) (User, error) {
	if username == "" {
		return User{}, errors.New("username is empty")
	}
	var found []User
	if err := u.api.do(ctx, http.MethodGet, "/api/iam/users?username="+url.QueryEscape(username), nil, http.StatusOK, &found); err != nil {
		return User{}, err
	}
	switch len(found) {
	case 0:
		return User{}, fmt.Errorf("%w named %q", ErrNoUser, username)
	case 1:
		return found[0], nil
	}
	directories := make([]string, len(found))
	for i, user := range found {
		directories[i] = user.Directory
	}
	return User{}, fmt.Errorf("%d users named %q, in directories %s", len(found), username, strings.Join(directories, ", "))
}

// Metadata is the part of iam-login's RFC 8414 metadata the token exchange needs.
type Metadata struct {
	Issuer        string `json:"issuer"`
	TokenEndpoint string `json:"token_endpoint"`
}

// Discover reads the authorization server metadata at endpoint.
func Discover(ctx context.Context, endpoint string, httpClient *http.Client) (Metadata, error) {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimSuffix(endpoint, "/")+"/.well-known/oauth-authorization-server", nil)
	if err != nil {
		return Metadata{}, err
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return Metadata{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return Metadata{}, fmt.Errorf("authorization server metadata: HTTP %d", response.StatusCode)
	}
	var metadata Metadata
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&metadata); err != nil {
		return Metadata{}, fmt.Errorf("authorization server metadata: %w", err)
	}
	if metadata.Issuer == "" || metadata.TokenEndpoint == "" {
		return Metadata{}, errors.New("authorization server metadata lacks issuer or token_endpoint")
	}
	return metadata, nil
}

// Assertion returns a JWT-SVID whose only audience is the issuer.
type Assertion func(ctx context.Context, issuer string) (string, error)

// expiryMargin is how long before expires_in a token is replaced, so it does not lapse in flight.
const expiryMargin = 30 * time.Second

// ClientCredentials is a TokenSource of access tokens for scope, from iam-login's token endpoint with a
// JWT-SVID client assertion (draft-ietf-oauth-spiffe-client-auth). clientID is the machine client's ID; empty
// means the client registered under the SVID's SPIFFE ID. A token is reused until shortly before it expires;
// x/oauth2's clientcredentials would send the same assertion for every refresh, and SVIDs expire first.
func ClientCredentials(endpoint, clientID, scope string, assertion Assertion, httpClient *http.Client) TokenSource {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	var (
		mu        sync.Mutex
		metadata  Metadata
		token     string
		expiresAt time.Time
	)
	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if token != "" && time.Now().Before(expiresAt) {
			return token, nil
		}
		if metadata.Issuer == "" {
			discovered, err := Discover(ctx, endpoint, httpClient)
			if err != nil {
				return "", err
			}
			metadata = discovered
		}
		svid, err := assertion(ctx, metadata.Issuer)
		if err != nil {
			return "", fmt.Errorf("JWT-SVID for %s: %w", metadata.Issuer, err)
		}
		form := url.Values{
			"grant_type":            {"client_credentials"},
			"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-spiffe"},
			"client_assertion":      {svid},
			"scope":                 {scope},
		}
		if clientID != "" {
			form.Set("client_id", clientID)
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, metadata.TokenEndpoint, strings.NewReader(form.Encode()))
		if err != nil {
			return "", err
		}
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Accept", "application/json")
		response, err := httpClient.Do(request)
		if err != nil {
			return "", err
		}
		defer response.Body.Close()
		body, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
		if err != nil {
			return "", err
		}
		if response.StatusCode != http.StatusOK {
			// RFC 6749 5.2 error bodies carry no secrets.
			return "", fmt.Errorf("token endpoint: HTTP %d: %s", response.StatusCode, strings.TrimSpace(string(body)))
		}
		var issued struct {
			AccessToken string `json:"access_token"`
			ExpiresIn   int64  `json:"expires_in"`
		}
		if err := json.Unmarshal(body, &issued); err != nil || issued.AccessToken == "" {
			return "", errors.New("token endpoint: no access_token in the response")
		}
		token = issued.AccessToken
		expiresAt = time.Now().Add(time.Duration(issued.ExpiresIn)*time.Second - expiryMargin)
		return token, nil
	}
}
