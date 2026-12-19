package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/controlplanetest"
	"go.ddupan.top/ayatori/sdk"
)

// carolSub is carol's subject; her username is carol.w, which Ayatori never sees.
const carolSub = "5f1c0b9e-carol"

// fakeIAMLogin answers the user lookup as iam-login does, for a token got with the issuer-audience SVID.
func fakeIAMLogin(t *testing.T) string {
	t.Helper()
	const svid, token = "svid-for-issuer", "access-token"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issuer := "http://" + r.Host
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer, "token_endpoint": issuer + "/oauth2/token"})
		case "/oauth2/token":
			if r.PostFormValue("client_assertion") != svid || r.PostFormValue("scope") != "iam.users.read" ||
				r.PostFormValue("client_id") != "terraform" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": token, "token_type": "Bearer", "expires_in": 300})
		case "/api/iam/users":
			if r.Header.Get("Authorization") != "Bearer "+token {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			found := map[string][]map[string]string{
				"carol.w": {{"sub": carolSub, "username": "carol.w", "displayName": "Carol", "directory": "ddupan.top"}},
				"dup": {{"sub": "a", "username": "dup", "directory": "ddupan.top"},
					{"sub": "b", "username": "dup", "directory": "lab.example"}},
			}[r.URL.Query().Get("username")]
			if found == nil {
				found = []map[string]string{}
			}
			_ = json.NewEncoder(w).Encode(found)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv(iamLoginIssuerSVIDEnv, svid)
	return server.URL
}

// TestAccIAMUserRoleBinding: a role binding names the user by username, and the user, signing in to Ayatori with
// that sub, gets the role.
func TestAccIAMUserRoleBinding(t *testing.T) {
	a := startAyatori(t)
	t.Setenv("AYATORI_TOKEN", a.UserToken(t, "alice"))
	provider := fmt.Sprintf(`
provider "homelab" {
  ayatori   = { endpoint = %q, ca_file = %q }
  iam_login = { endpoint = %q, client_id = "terraform" }
}
`, a.URL, a.caFile, fakeIAMLogin(t))
	as := func(sub string) *sdk.Client {
		c, err := sdk.New(sdk.Environment{Endpoint: a.URL, CA: a.CA, ClientID: controlplanetest.Audience},
			sdk.WithCredentials(sdk.Token(a.UserToken(t, sub))))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: provider + `
data "homelab_iam_user" "carol" {
  username = "carol.w"
}

resource "homelab_ayatori_project" "web" { name = "web" }

resource "homelab_ayatori_project_role_binding" "carol" {
  project = homelab_ayatori_project.web.name
  role    = "view"
  subject = "user:${data.homelab_iam_user.carol.sub}"
}
`,
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue("data.homelab_iam_user.carol", tfjsonpath.New("sub"), knownvalue.StringExact(carolSub)),
				statecheck.ExpectKnownValue("data.homelab_iam_user.carol", tfjsonpath.New("directory"), knownvalue.StringExact("ddupan.top")),
				statecheck.ExpectKnownValue("homelab_ayatori_project_role_binding.carol", tfjsonpath.New("subject"),
					knownvalue.StringExact("user:"+carolSub)),
			},
			Check: func(*terraform.State) error {
				if _, err := as(carolSub).GetProject(context.Background(), api.GetProjectParams{Project: "web"}); err != nil {
					return fmt.Errorf("carol, bound by username, reads the project: %w", err)
				}
				if _, err := as("carol.w").GetProject(context.Background(), api.GetProjectParams{Project: "web"}); err == nil {
					return fmt.Errorf("the username itself was granted the project")
				}
				return nil
			},
		}, {
			Config: provider + `
data "homelab_iam_user" "nobody" {
  username = "nobody"
}
`,
			ExpectError: regexp.MustCompile(`no such user named "nobody"`),
		}, {
			Config: provider + `
data "homelab_iam_user" "dup" {
  username = "dup"
}
`,
			ExpectError: regexp.MustCompile(`2 users named "dup", in directories ddupan.top, lab.example`),
		}},
	})
}
