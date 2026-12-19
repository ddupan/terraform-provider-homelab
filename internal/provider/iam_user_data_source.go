package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/ddupan/terraform-provider-homelab/internal/iamlogin"
)

func newIAMUserDataSource() datasource.DataSource { return &iamUserDataSource{} }

type iamUserDataSource struct{ users *iamlogin.Users }

type iamUserModel struct {
	Username    types.String `tfsdk:"username"`
	Sub         types.String `tfsdk:"sub"`
	DisplayName types.String `tfsdk:"display_name"`
	Directory   types.String `tfsdk:"directory"`
}

func (d *iamUserDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_iam_user"
}

func (d *iamUserDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "An iam-login account by username. Its sub identifies the user to Ayatori (subject user:<sub>) " +
			"and never changes or is reused, unlike the username.",
		Attributes: map[string]schema.Attribute{
			"username": schema.StringAttribute{
				Required:    true,
				Description: "Directory username (AD sAMAccountName). No account, or one in several directories, is an error.",
			},
			"sub":          schema.StringAttribute{Computed: true, Description: "OIDC subject."},
			"display_name": schema.StringAttribute{Computed: true},
			"directory":    schema.StringAttribute{Computed: true, Description: "Directory the account is in."},
		},
	}
}

func (d *iamUserDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	configured, ok := req.ProviderData.(clients)
	if !ok || configured.iamUsers == nil {
		resp.Diagnostics.AddError("iam_login is not configured", "homelab_iam_user needs the provider's iam_login block.")
		return
	}
	d.users = configured.iamUsers
}

func (d *iamUserDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config iamUserModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	user, err := d.users.ByUsername(ctx, config.Username.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Looking up iam-login user "+config.Username.ValueString(), err.Error())
		return
	}
	config.Sub = types.StringValue(user.Sub)
	config.DisplayName = types.StringValue(user.DisplayName)
	config.Directory = types.StringValue(user.Directory)
	resp.Diagnostics.Append(resp.State.Set(ctx, config)...)
}
