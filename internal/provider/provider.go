// Package provider is the homelab Terraform provider: one provider for the platform's own APIs, each
// backend configured in its own block and authenticated with the caller's SPIFFE identity.
package provider

import (
	"context"
	"os"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/spiffe/go-spiffe/v2/svid/jwtsvid"
	"github.com/spiffe/go-spiffe/v2/workloadapi"

	"github.com/ddupan/terraform-provider-homelab/internal/iamlogin"
)

// iamLoginAudience is the audience iam-login requires of JWT-SVIDs.
const iamLoginAudience = "iam-login"

func New(version string) func() provider.Provider {
	return func() provider.Provider { return &homelab{version: version} }
}

type homelab struct{ version string }

type providerModel struct {
	SpiffeEndpointSocket types.String   `tfsdk:"spiffe_endpoint_socket"`
	IAMLogin             *iamLoginModel `tfsdk:"iam_login"`
	Ayatori              *ayatoriModel  `tfsdk:"ayatori"`
}

type iamLoginModel struct {
	Endpoint types.String `tfsdk:"endpoint"`
	ClientID types.String `tfsdk:"client_id"`
}

func (p *homelab) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "homelab"
	resp.Version = p.version
}

func (p *homelab) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Homelab platform APIs. Backends are called with a JWT-SVID from the local SPIFFE Workload API " +
			"(Ayatori also takes AYATORI_TOKEN or an ayatori CLI login); the provider holds no credentials.",
		Attributes: map[string]schema.Attribute{
			"spiffe_endpoint_socket": schema.StringAttribute{
				Optional:    true,
				Description: "SPIFFE Workload API address, e.g. unix:///run/spire-agent/agent.sock. Defaults to SPIFFE_ENDPOINT_SOCKET.",
			},
			"ayatori": ayatoriSchema(),
			"iam_login": schema.SingleNestedAttribute{
				Optional:    true,
				Description: "iam-login (OIDC clients). The caller's SPIFFE ID must be in iam-login's iam.clients.spiffe.admin-ids.",
				Attributes: map[string]schema.Attribute{
					"endpoint": schema.StringAttribute{Required: true, Description: "Base URL, e.g. https://sso.ddupan.top."},
					"client_id": schema.StringAttribute{
						Optional: true,
						Description: "Machine client homelab_oidc_subject gets its token as (client_credentials with the JWT-SVID); " +
							"it needs the permission iam.users.read and the audience iam-login. Defaults to the client " +
							"registered under the caller's SPIFFE ID.",
					},
				},
			},
		},
	}
}

// clients is what resources receive from Configure; a nil backend means its block was not configured.
type clients struct {
	iamLogin *iamlogin.Client
	iamUsers *iamlogin.Users
	ayatori  *ayatoriClient
}

func (p *homelab) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var config providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	socket := config.SpiffeEndpointSocket.ValueString()
	if socket == "" {
		socket = os.Getenv("SPIFFE_ENDPOINT_SOCKET")
	}
	var configured clients
	if config.IAMLogin != nil {
		client, err := iamlogin.New(config.IAMLogin.Endpoint.ValueString(), svidSource(socket, iamLoginAudience, iamLoginSVIDEnv), nil)
		if err != nil {
			resp.Diagnostics.AddError("Invalid iam_login configuration", err.Error())
			return
		}
		configured.iamLogin = client
		endpoint := config.IAMLogin.Endpoint.ValueString()
		token := iamlogin.ClientCredentials(endpoint, config.IAMLogin.ClientID.ValueString(), iamlogin.UsersReadScope,
			svidAssertion(socket, iamLoginIssuerSVIDEnv), nil)
		users, err := iamlogin.NewUsers(endpoint, token, nil)
		if err != nil {
			resp.Diagnostics.AddError("Invalid iam_login configuration", err.Error())
			return
		}
		configured.iamUsers = users
	}
	if config.Ayatori != nil {
		client, err := newAyatoriClient(*config.Ayatori, socket, p.version)
		if err != nil {
			resp.Diagnostics.AddError("Invalid ayatori configuration", err.Error())
			return
		}
		configured.ayatori = client
	}
	resp.ResourceData = configured
	resp.DataSourceData = configured
}

// iamLoginSVIDEnv, when set, is the JWT-SVID (audience iam-login) to use instead of the Workload API: CI
// jobs that hold no Workload API socket (GitHub Actions via spire-identity-exchange) obtain one per run.
// It wins over spiffe_endpoint_socket, which configurations set for local runs. The caller keeps the run
// within the SVID's lifetime.
const iamLoginSVIDEnv = "HOMELAB_JWT_SVID_IAM_LOGIN"

// iamLoginIssuerSVIDEnv is like iamLoginSVIDEnv for the token endpoint: a JWT-SVID whose audience is
// iam-login's issuer (e.g. https://sso.ddupan.top), the client assertion for client_credentials.
const iamLoginIssuerSVIDEnv = "HOMELAB_JWT_SVID_IAM_LOGIN_ISSUER"

// svidAssertion fetches a fresh JWT-SVID for the issuer, which iam-login's discovery names.
func svidAssertion(socket, env string) iamlogin.Assertion {
	return func(ctx context.Context, issuer string) (string, error) {
		return svidSource(socket, issuer, env)(ctx)
	}
}

// svidSource fetches a fresh JWT-SVID per call; SVIDs are short-lived and applies can be long.
func svidSource(socket, audience, env string) iamlogin.TokenSource {
	if token := os.Getenv(env); token != "" {
		return func(context.Context) (string, error) { return token, nil }
	}
	return func(ctx context.Context) (string, error) {
		var options []workloadapi.ClientOption
		if socket != "" {
			options = append(options, workloadapi.WithAddr(socket))
		}
		svid, err := workloadapi.FetchJWTSVID(ctx, jwtsvid.Params{Audience: audience}, options...)
		if err != nil {
			return "", err
		}
		return svid.Marshal(), nil
	}
}

func (p *homelab) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{newOIDCClientResource, newMachineClientResource, newAyatoriProjectResource,
		newAyatoriProjectRoleBindingResource, newAyatoriPlatformRoleBindingResource,
		newAyatoriLoadBalancerBackendResource, newAyatoriLoadBalancerResource}
}

func (p *homelab) DataSources(context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{newOIDCSubjectDataSource}
}
