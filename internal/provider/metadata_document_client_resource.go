package provider

import (
	"context"
	"errors"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/ddupan/terraform-provider-homelab/internal/iamlogin"
)

func newMetadataDocumentClientResource() resource.Resource { return &metadataDocumentClientResource{} }

type metadataDocumentClientResource struct{ api *iamlogin.Client }

type metadataDocumentClientModel struct {
	URL         types.String `tfsdk:"url"`
	Scopes      types.Set    `tfsdk:"scopes"`
	Permissions types.Set    `tfsdk:"permissions"`
	Enabled     types.Bool   `tfsdk:"enabled"`
}

func (r *metadataDocumentClientResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_metadata_document_client"
}

func (r *metadataDocumentClientResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A Client ID Metadata Document iam-login accepts as a client (an MCP client, say): the document at url, " +
			"also the client_id, describes a public client; this registration decides what it may be granted. Unregistered " +
			"or disabled URLs are unknown clients and never fetched.",
		Attributes: map[string]schema.Attribute{
			"url": schema.StringAttribute{
				Required: true,
				Description: "The document's URL, exactly as the client sends it as client_id: https, a path other than /, " +
					"no userinfo, dot segments or fragment, at most 100 characters. Changing it replaces the registration.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"scopes": schema.SetAttribute{
				Optional: true, Computed: true, ElementType: types.StringType,
				Default: setdefault.StaticValue(types.SetValueMust(types.StringType, nil)),
				Description: "Scopes it may be granted, narrowed to those its document asks for. Narrowing applies at the " +
					"next request; tokens already issued keep theirs.",
			},
			"permissions": schema.SetAttribute{
				Optional: true, Computed: true, ElementType: types.StringType,
				Default:     setdefault.StaticValue(types.SetValueMust(types.StringType, nil)),
				Description: "iam-login's own permissions it may be granted, e.g. iam.users.read.",
			},
			"enabled": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(true),
				Description: "false makes it an unknown client at once.",
			},
		},
	}
}

func (r *metadataDocumentClientResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	configured, ok := req.ProviderData.(clients)
	if !ok || configured.iamLogin == nil {
		resp.Diagnostics.AddError("iam_login is not configured", "homelab_metadata_document_client needs the provider's iam_login block.")
		return
	}
	r.api = configured.iamLogin
}

func (r *metadataDocumentClientResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan metadataDocumentClientModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	client := metadataDocumentToAPI(ctx, plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	created, err := r.api.CreateMetadataDocumentClient(ctx, client)
	if err != nil {
		resp.Diagnostics.AddError("Registering metadata document "+client.URL, err.Error())
		return
	}
	metadataDocumentFromAPI(ctx, created, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *metadataDocumentClientResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state metadataDocumentClientModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	current, err := r.api.GetMetadataDocumentClient(ctx, state.URL.ValueString())
	if errors.Is(err, iamlogin.ErrNotFound) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading metadata document "+state.URL.ValueString(), err.Error())
		return
	}
	metadataDocumentFromAPI(ctx, current, &state, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *metadataDocumentClientResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan metadataDocumentClientModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	client := metadataDocumentToAPI(ctx, plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	updated, err := r.api.UpdateMetadataDocumentClient(ctx, client)
	if err != nil {
		resp.Diagnostics.AddError("Updating metadata document "+client.URL, err.Error())
		return
	}
	metadataDocumentFromAPI(ctx, updated, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

// Delete also removes, in iam-login, the fetched document and the client's authorizations and consents.
func (r *metadataDocumentClientResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state metadataDocumentClientModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.api.DeleteMetadataDocumentClient(ctx, state.URL.ValueString()); err != nil && !errors.Is(err, iamlogin.ErrNotFound) {
		resp.Diagnostics.AddError("Deleting metadata document "+state.URL.ValueString(), err.Error())
	}
}

// ImportState adopts a registration by its URL, e.g. one imported from iam-login's deprecated configuration.
func (r *metadataDocumentClientResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("url"), req, resp)
}

func metadataDocumentToAPI(ctx context.Context, m metadataDocumentClientModel, diags *diag.Diagnostics) iamlogin.MetadataDocumentClient {
	client := iamlogin.MetadataDocumentClient{URL: m.URL.ValueString(), Enabled: m.Enabled.ValueBool(),
		Scopes: []string{}, Permissions: []string{}}
	diags.Append(m.Scopes.ElementsAs(ctx, &client.Scopes, false)...)
	diags.Append(m.Permissions.ElementsAs(ctx, &client.Permissions, false)...)
	return client
}

func metadataDocumentFromAPI(ctx context.Context, c iamlogin.MetadataDocumentClient, m *metadataDocumentClientModel, diags *diag.Diagnostics) {
	m.URL = types.StringValue(c.URL)
	m.Enabled = types.BoolValue(c.Enabled)
	var d diag.Diagnostics
	m.Scopes, d = types.SetValueFrom(ctx, types.StringType, nonNil(c.Scopes))
	diags.Append(d...)
	m.Permissions, d = types.SetValueFrom(ctx, types.StringType, nonNil(c.Permissions))
	diags.Append(d...)
}
