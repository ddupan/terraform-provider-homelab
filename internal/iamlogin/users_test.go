package iamlogin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeIAMLogin speaks the parts of iam-login the lookup uses: RFC 8414 metadata, client_credentials with a
// JWT-SVID assertion (docs/spiffe-client-auth.md) and GET /api/iam/users (docs/client-management.md).
type fakeIAMLogin struct {
	*httptest.Server
	accounts  map[string][]User
	expiresIn int64
	tokens    atomic.Int32
	forms     []url.Values
}

func newFakeIAMLogin(t *testing.T, accounts map[string][]User) *fakeIAMLogin {
	f := &fakeIAMLogin{accounts: accounts, expiresIn: 300}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": f.URL + "/issuer", "token_endpoint": f.URL + "/oauth2/token"})
		case r.Method == http.MethodPost && r.URL.Path == "/oauth2/token":
			_ = r.ParseForm()
			f.forms = append(f.forms, r.PostForm)
			if r.PostForm.Get("client_assertion") != "svid-for-"+f.URL+"/issuer" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
				return
			}
			n := f.tokens.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-" + string(rune('0'+n)), "token_type": "Bearer",
				"expires_in": f.expiresIn})
		case r.Method == http.MethodGet && r.URL.Path == "/api/iam/users":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer at-") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			found := f.accounts[r.URL.Query().Get("username")]
			if found == nil {
				found = []User{}
			}
			_ = json.NewEncoder(w).Encode(found)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func svidFor(_ context.Context, issuer string) (string, error) { return "svid-for-" + issuer, nil }

func (f *fakeIAMLogin) users(t *testing.T, clientID string) *Users {
	users, err := NewUsers(f.URL, ClientCredentials(f.URL, clientID, UsersReadScope, svidFor, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	return users
}

func TestUsersAreLookedUpWithAClientCredentialsToken(t *testing.T) {
	carol := User{Sub: "c0ffee", Username: "carol w", DisplayName: "Carol", Directory: "ddupan.top"}
	f := newFakeIAMLogin(t, map[string][]User{"carol w": {carol}})
	users := f.users(t, "terraform-provider")

	for range 2 {
		got, err := users.ByUsername(t.Context(), "carol w")
		if err != nil || got != carol {
			t.Fatalf("ByUsername = %+v, %v", got, err)
		}
	}
	if n := f.tokens.Load(); n != 1 {
		t.Errorf("token requests = %d, want 1: a token is reused until it expires", n)
	}
	form := f.forms[0]
	for key, want := range map[string]string{
		"grant_type":            "client_credentials",
		"client_assertion_type": "urn:ietf:params:oauth:client-assertion-type:jwt-spiffe",
		"client_id":             "terraform-provider",
		"scope":                 "iam.users.read",
	} {
		if got := form.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestWithoutAClientIDTheSPIFFEIDIsTheClient(t *testing.T) {
	f := newFakeIAMLogin(t, map[string][]User{"carol": {{Sub: "c0ffee"}}})
	if _, err := f.users(t, "").ByUsername(t.Context(), "carol"); err != nil {
		t.Fatal(err)
	}
	if _, sent := f.forms[0]["client_id"]; sent {
		t.Errorf("client_id sent: %v", f.forms[0])
	}
}

func TestAnExpiringTokenIsReplacedWithANewAssertion(t *testing.T) {
	f := newFakeIAMLogin(t, map[string][]User{"carol": {{Sub: "c0ffee"}}})
	f.expiresIn = 10 // within the margin: never reused
	users := f.users(t, "")
	for range 2 {
		if _, err := users.ByUsername(t.Context(), "carol"); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.tokens.Load(); n != 2 {
		t.Errorf("token requests = %d, want 2", n)
	}
}

func TestOnlyOneAccountIsAnAnswer(t *testing.T) {
	f := newFakeIAMLogin(t, map[string][]User{"dup": {{Sub: "a", Directory: "ddupan.top"}, {Sub: "b", Directory: "lab.example"}}})
	users := f.users(t, "")

	_, err := users.ByUsername(t.Context(), "nobody")
	if !errors.Is(err, ErrNoUser) {
		t.Errorf("no account: %v", err)
	}
	_, err = users.ByUsername(t.Context(), "dup")
	if err == nil || !strings.Contains(err.Error(), "ddupan.top, lab.example") {
		t.Errorf("two accounts: %v", err)
	}
	if _, err := users.ByUsername(t.Context(), ""); err == nil {
		t.Error("empty username accepted")
	}
}

func TestARejectedAssertionIsReported(t *testing.T) {
	f := newFakeIAMLogin(t, nil)
	wrong := func(context.Context, string) (string, error) { return "svid-for-elsewhere", nil }
	users, _ := NewUsers(f.URL, ClientCredentials(f.URL, "", UsersReadScope, wrong, nil), nil)
	_, err := users.ByUsername(t.Context(), "carol")
	if err == nil || !strings.Contains(err.Error(), "invalid_client") {
		t.Fatalf("err = %v", err)
	}
}
