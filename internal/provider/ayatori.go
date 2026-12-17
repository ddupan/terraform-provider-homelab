package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"go.ddupan.top/ayatori/sdk"
)

// ayatoriModel selects the Ayatori environment like the kubernetes provider selects a cluster: either an endpoint
// (the rest comes from its discovery document, the token from AYATORI_TOKEN or SPIFFE) or, explicitly, an
// environment saved by the ayatori CLI together with its login. The CLI's configuration is never read implicitly.
type ayatoriModel struct {
	Endpoint      types.String `tfsdk:"endpoint"`
	CAFile        types.String `tfsdk:"ca_file"`
	ConfigPath    types.String `tfsdk:"config_path"`
	ConfigContext types.String `tfsdk:"config_context"`
}

func ayatoriSchema() schema.Attribute {
	return schema.SingleNestedAttribute{
		Optional: true,
		Description: "Ayatori control plane. Set endpoint (token from AYATORI_TOKEN, otherwise the SPIFFE Workload API), " +
			"or config_path to use an environment and login saved by the ayatori CLI.",
		Attributes: map[string]schema.Attribute{
			"endpoint": schema.StringAttribute{
				Optional: true,
				Description: "HTTPS address, e.g. https://ayatori.lab.ddupan.top. The client ID and issuer come from its " +
					"discovery document.",
			},
			"ca_file": schema.StringAttribute{
				Optional: true,
				Description: "PEM file of the CA the endpoint must present. Without it the server certificate must chain " +
					"to the system roots.",
			},
			"config_path": schema.StringAttribute{
				Optional:    true,
				Description: "The ayatori CLI's configuration directory, e.g. ~/.ayatori. Conflicts with endpoint.",
			},
			"config_context": schema.StringAttribute{
				Optional:    true,
				Description: "Environment (CLI profile) in config_path; defaults to the CLI's current environment.",
			},
		},
	}
}

// ayatoriClient builds the SDK client on first use, so plans without Ayatori resources do not depend on the control
// plane being reachable. A failed build is retried by the next caller.
type ayatoriClient struct {
	mu     sync.Mutex
	client *sdk.Client
	build  func(context.Context) (*sdk.Client, error)
}

func (c *ayatoriClient) get(ctx context.Context) (*sdk.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client != nil {
		return c.client, nil
	}
	client, err := c.build(ctx)
	if err != nil {
		return nil, fmt.Errorf("ayatori: %w", err)
	}
	c.client = client
	return client, nil
}

// newAyatoriClient validates the block now and connects later.
func newAyatoriClient(m ayatoriModel, socket, version string) (*ayatoriClient, error) {
	endpoint, configPath := m.Endpoint.ValueString(), m.ConfigPath.ValueString()
	switch {
	case (endpoint == "") == (configPath == ""):
		return nil, errors.New("set exactly one of endpoint and config_path")
	case endpoint != "" && m.ConfigContext.ValueString() != "":
		return nil, errors.New("config_context is only valid with config_path")
	case configPath != "" && m.CAFile.ValueString() != "":
		return nil, errors.New("ca_file is only valid with endpoint; the CLI environment carries its CA")
	}
	agent := sdk.WithUserAgent("terraform-provider-homelab/" + version)
	if configPath != "" {
		return &ayatoriClient{build: func(context.Context) (*sdk.Client, error) {
			return fromCLI(configPath, m.ConfigContext.ValueString(), agent)
		}}, nil
	}
	caFile := m.CAFile.ValueString()
	return &ayatoriClient{build: func(ctx context.Context) (*sdk.Client, error) {
		trust := refuseClaimedCA
		if caFile != "" {
			pinned, err := os.ReadFile(expandHome(caFile))
			if err != nil {
				return nil, err
			}
			if trust, err = sdk.TrustCA(pinned); err != nil {
				return nil, fmt.Errorf("ca_file %s: %w", caFile, err)
			}
		}
		env, err := sdk.Discover(ctx, endpoint, trust)
		if err != nil {
			return nil, err
		}
		credentials := sdk.SPIFFE(socket)
		if token := os.Getenv("AYATORI_TOKEN"); token != "" {
			credentials = sdk.Token(token)
		}
		return sdk.New(env, sdk.WithCredentials(credentials), agent)
	}}, nil
}

// refuseClaimedCA: without ca_file only the system roots are trusted; a CA the server publishes about itself is not.
func refuseClaimedCA(ca sdk.CA) error {
	return fmt.Errorf("the endpoint presents its own CA (%s, %s); set ca_file to that CA to trust it",
		ca.Subject, ca.Fingerprint)
}

func fromCLI(dir, context string, agent sdk.Option) (*sdk.Client, error) {
	store := sdk.Store{Dir: expandHome(dir)}
	config, err := store.Load()
	if err != nil {
		return nil, fmt.Errorf("config_path %s: %w", dir, err)
	}
	name, p, err := config.Profile(context)
	if err != nil {
		return nil, fmt.Errorf("config_path %s: %w", dir, err)
	}
	env := sdk.Environment{Endpoint: p.Server, CA: []byte(p.CertificateAuthority), Issuer: p.Issuer,
		ClientID: p.ClientID}
	return sdk.New(env, sdk.WithCredentials(store.Profile(name)), agent)
}

func expandHome(path string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return path
}

// ayatoriResource is embedded by the Ayatori resources: it takes the client from the provider.
type ayatoriResource struct{ ayatori *ayatoriClient }

func (r *ayatoriResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	configured, ok := req.ProviderData.(clients)
	if !ok || configured.ayatori == nil {
		resp.Diagnostics.AddError("ayatori is not configured", "Ayatori resources need the provider's ayatori block.")
		return
	}
	r.ayatori = configured.ayatori
}

// client returns the SDK client, reporting a failure to connect as a diagnostic.
func (r *ayatoriResource) client(ctx context.Context, diags *diag.Diagnostics) *sdk.Client {
	c, err := r.ayatori.get(ctx)
	if err != nil {
		diags.AddError("Connecting to Ayatori", err.Error())
	}
	return c
}
