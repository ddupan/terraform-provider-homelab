package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/compare"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
	"github.com/jackc/pgx/v5"
	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/controlplanetest"
	"go.ddupan.top/ayatori/sdk"
)

// postgresEnv is a PostgreSQL server the acceptance tests may create databases on, e.g.
// postgres://postgres:secret@127.0.0.1:5432/postgres?sslmode=disable.
const postgresEnv = "AYATORI_TEST_POSTGRES"

const (
	alice    = "user:alice"
	workload = "spiffe://" + controlplanetest.TrustDomain + "/ci"
)

var factories = map[string]func() (tfprotov6.ProviderServer, error){
	"homelab": providerserver.NewProtocol6WithError(New("test")()),
}

// ayatoriTest is a control plane of its own, on a database of its own, with alice and the ci workload as admins.
type ayatoriTest struct {
	*controlplanetest.ControlPlane
	caFile string
}

func startAyatori(t *testing.T) ayatoriTest {
	t.Helper()
	if os.Getenv(resource.EnvTfAcc) == "" {
		t.Skipf("acceptance test: set %s=1 and %s", resource.EnvTfAcc, postgresEnv)
	}
	c := controlplanetest.Start(t, controlplanetest.Options{DSN: database(t), Admins: []string{alice, workload}})
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caFile, c.CA, 0o600); err != nil {
		t.Fatal(err)
	}
	return ayatoriTest{ControlPlane: c, caFile: caFile}
}

// database creates an empty database on postgresEnv (a URL) and drops it after the test.
func database(t *testing.T) string {
	t.Helper()
	server := os.Getenv(postgresEnv)
	if server == "" {
		t.Fatalf("%s is not set", postgresEnv)
	}
	suffix := make([]byte, 6)
	_, _ = rand.Read(suffix)
	name := "tfacc_" + hex.EncodeToString(suffix)
	exec := func(ctx context.Context, sql string) {
		conn, err := pgx.Connect(ctx, server)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(t.Context(), "CREATE DATABASE "+name)
	t.Cleanup(func() { exec(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)") })
	u, err := url.Parse(server)
	if err != nil {
		t.Fatalf("%s: %v", postgresEnv, err)
	}
	u.Path = "/" + name
	return u.String()
}

// asAlice is the provider block for alice: endpoint, pinned CA, token from AYATORI_TOKEN.
func (a ayatoriTest) asAlice(t *testing.T) string {
	t.Setenv("AYATORI_TOKEN", a.UserToken(t, "alice"))
	return fmt.Sprintf(`
provider "homelab" {
  ayatori = {
    endpoint = %q
    ca_file  = %q
  }
}
`, a.URL, a.caFile)
}

// client is an SDK client for checking what the provider did.
func (a ayatoriTest) client(t *testing.T) *sdk.Client {
	t.Helper()
	c, err := sdk.New(sdk.Environment{Endpoint: a.URL, CA: a.CA, ClientID: controlplanetest.Audience},
		sdk.WithCredentials(sdk.Token(a.UserToken(t, "alice"))))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAccAyatoriLoadBalancer(t *testing.T) {
	a := startAyatori(t)
	provider := a.asAlice(t)
	client := a.client(t)
	address := statecheck.CompareValue(compare.ValuesSame())
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(*terraform.State) error {
			if _, err := client.GetProject(context.Background(), api.GetProjectParams{Project: "web"}); !sdk.IsNotFound(err) {
				return fmt.Errorf("project web after destroy: %v", err)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				// Defaults come from the schema and match what the server stores: no diff after apply.
				Config: provider + `
resource "homelab_ayatori_project" "web" { name = "web" }

resource "homelab_ayatori_loadbalancer_backend" "pg" {
  project   = homelab_ayatori_project.web.name
  name      = "pg"
  endpoints = [{ address = "192.0.2.10", port = 5432 }]
  health_check = { type = "HTTP", path = "/healthz", expected_statuses = [200, 204] }
}

resource "homelab_ayatori_loadbalancer" "pg" {
  project = homelab_ayatori_project.web.name
  name    = "pg"
  ports   = [{ port = 5432, backend = homelab_ayatori_loadbalancer_backend.pg.name }]
}

resource "homelab_ayatori_loadbalancer" "fixed" {
  project = homelab_ayatori_project.web.name
  name    = "fixed"
  address = "10.62.0.200"
  ports   = [{ port = 443, backend = "missing" }]
}
`,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("homelab_ayatori_loadbalancer_backend.pg", tfjsonpath.New("drain_timeout"),
						knownvalue.StringExact("30s")),
					statecheck.ExpectKnownValue("homelab_ayatori_loadbalancer_backend.pg", tfjsonpath.New("proxy_protocol"),
						knownvalue.StringExact("None")),
					statecheck.ExpectKnownValue("homelab_ayatori_loadbalancer_backend.pg",
						tfjsonpath.New("health_check").AtMapKey("interval"), knownvalue.StringExact("5s")),
					statecheck.ExpectKnownValue("homelab_ayatori_loadbalancer.pg",
						tfjsonpath.New("ports").AtSliceIndex(0).AtMapKey("idle_timeout"), knownvalue.StringExact("1h")),
					statecheck.ExpectKnownValue("homelab_ayatori_loadbalancer.fixed", tfjsonpath.New("address"),
						knownvalue.StringExact("10.62.0.200")),
					statecheck.ExpectKnownValue("homelab_ayatori_loadbalancer.pg", tfjsonpath.New("address"),
						inPool{}),
					address.AddStateValue("homelab_ayatori_loadbalancer.pg", tfjsonpath.New("address")),
				},
			},
			{
				// Someone else changes the backend; the refresh before this step must pick up its revision, or the
				// update's If-Match fails. Durations keep their spelling (the server returns 90m as 1h30m0s);
				// removing health_check returns to the defaults; the allocated VIP stays, and the requested one is sent
				// unchanged.
				PreConfig: func() {
					replaceEndpoints(t, client, "192.0.2.99")
				},
				Config: provider + `
resource "homelab_ayatori_project" "web" { name = "web" }

resource "homelab_ayatori_loadbalancer_backend" "pg" {
  project       = homelab_ayatori_project.web.name
  name          = "pg"
  endpoints     = [{ address = "192.0.2.10", port = 5432 }, { address = "db.example.test", port = 5432 }]
  drain_timeout = "1m"
}

resource "homelab_ayatori_loadbalancer" "pg" {
  project = homelab_ayatori_project.web.name
  name    = "pg"
  ports = [
    { port = 5432, backend = homelab_ayatori_loadbalancer_backend.pg.name, idle_timeout = "30m" },
    { name = "replica", port = 5433, backend = homelab_ayatori_loadbalancer_backend.pg.name },
  ]
}

resource "homelab_ayatori_loadbalancer" "fixed" {
  project = homelab_ayatori_project.web.name
  name    = "fixed"
  address = "10.62.0.200"
  ports   = [{ port = 8443, backend = "missing", idle_timeout = "90m" }]
}
`,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("homelab_ayatori_loadbalancer_backend.pg",
						tfjsonpath.New("health_check").AtMapKey("type"), knownvalue.StringExact("TCP")),
					statecheck.ExpectKnownValue("homelab_ayatori_loadbalancer_backend.pg",
						tfjsonpath.New("endpoints").AtSliceIndex(1).AtMapKey("address"), knownvalue.StringExact("db.example.test")),
					address.AddStateValue("homelab_ayatori_loadbalancer.pg", tfjsonpath.New("address")),
				},
				Check: func(*terraform.State) error {
					b, err := client.GetLoadBalancerBackend(context.Background(),
						api.GetLoadBalancerBackendParams{Project: "web", Name: "pg"})
					if err != nil {
						return err
					}
					if got := b.Spec.DrainTimeout.Value.String(); got != "1m0s" || len(b.Spec.Endpoints) != 2 {
						return fmt.Errorf("server has drainTimeout %s and %d endpoints, want 1m0s and 2", got,
							len(b.Spec.Endpoints))
					}
					return nil
				},
			},
			{ResourceName: "homelab_ayatori_project.web", ImportState: true, ImportStateVerify: true,
				ImportStateId: "web", ImportStateVerifyIdentifierAttribute: "name"},
			{ResourceName: "homelab_ayatori_loadbalancer_backend.pg", ImportState: true, ImportStateVerify: true,
				ImportStateId: "web/pg", ImportStateVerifyIdentifierAttribute: "id"},
			{ResourceName: "homelab_ayatori_loadbalancer.pg", ImportState: true, ImportStateVerify: true,
				ImportStateId: "web/pg", ImportStateVerifyIdentifierAttribute: "id",
				ImportStateVerifyIgnore: []string{"timeouts"}},
		},
	})
}

// TestAccAyatoriRoleBindings: a workload granted edit can use the permission as soon as the apply that creates the
// binding returns, because creating it waits for the binding to take effect.
func TestAccAyatoriRoleBindings(t *testing.T) {
	a := startAyatori(t)
	provider := a.asAlice(t)
	const ci = "spiffe://" + controlplanetest.TrustDomain + "/deploy"
	a.Attest(ci)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: provider + fmt.Sprintf(`
resource "homelab_ayatori_project" "web" { name = "web" }

resource "homelab_ayatori_project_role_binding" "ci" {
  project = homelab_ayatori_project.web.name
  role    = "edit"
  subject = %q
}

resource "homelab_ayatori_loadbalancer" "web" {
  project = homelab_ayatori_project.web.name
  name    = "web"
  ports   = [{ port = 443, backend = "web" }]
}

resource "homelab_ayatori_project_role_binding" "viewer" {
  project = homelab_ayatori_project.web.name
  role    = "view"
  subject = "user:carol"
  target  = "loadbalancers/${homelab_ayatori_loadbalancer.web.name}"
}

resource "homelab_ayatori_platform_role_binding" "ops" {
  role    = "admin"
  subject = "group:ops"
}
`, ci),
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue("homelab_ayatori_project_role_binding.ci", tfjsonpath.New("state"),
					knownvalue.StringExact("Active")),
				statecheck.ExpectKnownValue("homelab_ayatori_platform_role_binding.ops", tfjsonpath.New("state"),
					knownvalue.StringExact("Active")),
				statecheck.ExpectKnownValue("homelab_ayatori_project_role_binding.viewer", tfjsonpath.New("target"),
					knownvalue.StringExact("loadbalancers/web")),
			},
			Check: func(*terraform.State) error {
				workload, err := sdk.New(sdk.Environment{Endpoint: a.URL, CA: a.CA, ClientID: controlplanetest.Audience},
					sdk.WithCredentials(sdk.SPIFFE(a.SPIFFESocket())))
				if err != nil {
					return err
				}
				_, err = workload.CreateLoadBalancerBackend(context.Background(), &api.CreateLoadBalancerBackend{Name: "web"},
					api.CreateLoadBalancerBackendParams{Project: "web"})
				if err != nil {
					return fmt.Errorf("the workload granted edit creates a backend right after the apply: %w", err)
				}
				return workload.DeleteLoadBalancerBackend(context.Background(),
					api.DeleteLoadBalancerBackendParams{Project: "web", Name: "web"})
			},
		}, {
			ResourceName: "homelab_ayatori_project_role_binding.viewer", ImportState: true, ImportStateVerify: true,
			ImportStateIdFunc: func(s *terraform.State) (string, error) {
				return "web/" + s.RootModule().Resources["homelab_ayatori_project_role_binding.viewer"].Primary.ID, nil
			},
			ImportStateVerifyIgnore: []string{"timeouts"},
		}, {
			ResourceName: "homelab_ayatori_platform_role_binding.ops", ImportState: true, ImportStateVerify: true,
			ImportStateVerifyIgnore: []string{"timeouts"},
		}},
	})
}

// TestAccAyatoriCLIEnvironment: config_path uses an environment saved by the ayatori CLI, here one that
// authenticates with SPIFFE, and the Workload API from SPIFFE_ENDPOINT_SOCKET.
func TestAccAyatoriCLIEnvironment(t *testing.T) {
	a := startAyatori(t)
	a.Attest(workload)
	t.Setenv("AYATORI_TOKEN", "")
	t.Setenv("SPIFFE_ENDPOINT_SOCKET", a.SPIFFESocket())
	dir := t.TempDir()
	config := sdk.Config{Current: "other", Profiles: map[string]sdk.Profile{
		"lab": {Server: a.URL, CertificateAuthority: string(a.CA), Issuer: a.Issuer, ClientID: controlplanetest.Audience,
			Auth: sdk.AuthSPIFFE},
		"other": {Server: "https://other.example.test", ClientID: "other"},
	}}
	if err := (sdk.Store{Dir: dir}).Save(config); err != nil {
		t.Fatal(err)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
provider "homelab" {
  ayatori = { config_path = %q, config_context = "lab" }
}

resource "homelab_ayatori_project" "cli" { name = "cli" }
`, dir),
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue("homelab_ayatori_project.cli", tfjsonpath.New("id"), knownvalue.StringExact("cli")),
			},
		}},
	})
}

// TestAccAyatoriConfiguration: the provider authenticates with the Workload API given by spiffe_endpoint_socket,
// trusts only the pinned CA, and rejects ambiguous blocks.
func TestAccAyatoriConfiguration(t *testing.T) {
	a := startAyatori(t)
	a.Attest(workload)
	t.Setenv("AYATORI_TOKEN", "")
	project := `
resource "homelab_ayatori_project" "spiffe" { name = "spiffe" }
`
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: fmt.Sprintf(`
provider "homelab" {
  spiffe_endpoint_socket = %q
  ayatori                = { endpoint = %q }
}
`, a.SPIFFESocket(), a.URL) + project,
				ExpectError: regexp.MustCompile(`set\s+ca_file\s+to\s+that\s+CA`),
			},
			{
				Config: fmt.Sprintf(`
provider "homelab" {
  ayatori = { endpoint = %q, config_path = "/nonexistent" }
}
`, a.URL) + project,
				ExpectError: regexp.MustCompile(`set\s+exactly\s+one\s+of\s+endpoint\s+and\s+config_path`),
			},
			{
				Config: fmt.Sprintf(`
provider "homelab" {
  spiffe_endpoint_socket = %q
  ayatori                = { endpoint = %q, ca_file = %q }
}
`, a.SPIFFESocket(), a.URL, a.caFile) + project,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("homelab_ayatori_project.spiffe", tfjsonpath.New("id"),
						knownvalue.StringExact("spiffe")),
				},
			},
		},
	})
}

// replaceEndpoints writes the backend web/pg outside Terraform.
func replaceEndpoints(t *testing.T, c *sdk.Client, address string) {
	t.Helper()
	b, err := c.GetLoadBalancerBackend(t.Context(), api.GetLoadBalancerBackendParams{Project: "web", Name: "pg"})
	if err != nil {
		t.Fatal(err)
	}
	b.Spec.Endpoints = []api.Endpoint{{Address: address, Port: 5432}}
	if _, err := c.ReplaceLoadBalancerBackend(t.Context(), &api.ReplaceLoadBalancerBackend{Spec: b.Spec},
		api.ReplaceLoadBalancerBackendParams{Project: "web", Name: "pg"}); err != nil {
		t.Fatal(err)
	}
}

// inPool checks that a value is an address in controlplanetest.VIPPool.
type inPool struct{}

func (inPool) CheckValue(v any) error {
	s, ok := v.(string)
	if !ok {
		return fmt.Errorf("got %T, want a string", v)
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return err
	}
	if !netip.MustParsePrefix(controlplanetest.VIPPool).Contains(addr) {
		return fmt.Errorf("%s is not in %s", addr, controlplanetest.VIPPool)
	}
	return nil
}

func (inPool) String() string { return "an address in " + controlplanetest.VIPPool }
