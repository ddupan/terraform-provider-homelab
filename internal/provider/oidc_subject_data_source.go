package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/ddupan/terraform-provider-homelab/internal/iamlogin"
)

func newOIDCSubjectDataSource() datasource.DataSource { return &oidcSubjectDataSource{} }

type oidcSubjectDataSource struct{ users *iamlogin.Users }

type oidcSubjectModel struct {
	Username types.String `tfsdk:"username"`
	Sub      types.String `tfsdk:"sub"`
}

func (d *oidcSubjectDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_oidc_subject"
}

func (d *oidcSubjectDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "The OIDC subject iam-login issues for a directory account. Unlike the username it never changes " +
			"or is reused, so it is how Ayatori names a user (user:<sub>).",
		Attributes: map[string]schema.Attribute{
			"username": schema.StringAttribute{
				Required:    true,
				Description: "Directory username (AD sAMAccountName). No account, or one in several directories, is an error.",
			},
			"sub": schema.StringAttribute{Computed: true, Description: "OIDC subject."},
		},
	}
}

func (d *oidcSubjectDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	configured, ok := req.ProviderData.(clients)
	if !ok || configured.iamUsers == nil {
		resp.Diagnostics.AddError("iam_login is not configured", "homelab_oidc_subject needs the provider's iam_login block.")
		return
	}
	d.users = configured.iamUsers
}

func (d *oidcSubjectDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config oidcSubjectModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	user, err := d.users.ByUsername(ctx, config.Username.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Looking up the OIDC subject of "+config.Username.ValueString(), err.Error())
		return
	}
	config.Sub = types.StringValue(user.Sub)
	resp.Diagnostics.Append(resp.State.Set(ctx, config)...)
}
