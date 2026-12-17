package provider

import (
	"context"
	"fmt"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/sdk"
	"uuid"
)

// activeTimeout bounds the wait for a new binding to take effect.
const activeTimeout = 5 * time.Minute

const subjectDescription = "user:<OIDC sub>, group:<name> or a workload's SPIFFE ID (spiffe://<trust domain>/<path>)."

// Role bindings cannot be modified: every argument replaces the binding.
func replacing(attribute schema.StringAttribute) schema.StringAttribute {
	attribute.PlanModifiers = append(attribute.PlanModifiers, stringplanmodifier.RequiresReplace())
	return attribute
}

func bindingAttributes(ctx context.Context) map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"id":      computedStable("The binding's ID."),
		"subject": replacing(schema.StringAttribute{Required: true, Description: subjectDescription}),
		"state": schema.StringAttribute{
			Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			Description: "Active once the authorization engine applies the binding. Creating waits for it; after a " +
				"control plane restart it reads Pending until the engine is reconciled.",
		},
		"created_at": computedStable("RFC 3339 time of creation."),
		"timeouts":   timeouts.Attributes(ctx, timeouts.Opts{Create: true}),
	}
}

func newAyatoriProjectRoleBindingResource() resource.Resource {
	return &ayatoriProjectRoleBindingResource{}
}

type ayatoriProjectRoleBindingResource struct{ ayatoriResource }

type ayatoriProjectRoleBindingModel struct {
	ID        types.String   `tfsdk:"id"`
	Project   types.String   `tfsdk:"project"`
	Role      types.String   `tfsdk:"role"`
	Subject   types.String   `tfsdk:"subject"`
	Target    types.String   `tfsdk:"target"`
	State     types.String   `tfsdk:"state"`
	CreatedAt types.String   `tfsdk:"created_at"`
	Timeouts  timeouts.Value `tfsdk:"timeouts"`
}

func (r *ayatoriProjectRoleBindingResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_ayatori_project_role_binding"
}

func (r *ayatoriProjectRoleBindingResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	attributes := bindingAttributes(ctx)
	attributes["project"] = replacing(schema.StringAttribute{Required: true})
	attributes["role"] = replacing(schema.StringAttribute{
		Required: true,
		Description: "view, edit or admin (view ⊂ edit ⊂ admin), or service (workloads only, not with target). " +
			"Bindings cannot be modified: changing any argument replaces the binding.",
	})
	attributes["target"] = replacing(schema.StringAttribute{
		Optional:    true,
		Description: "One object in the project, <collection>/<name> (e.g. loadbalancers/web); omitted, the whole project.",
	})
	resp.Schema = schema.Schema{
		Description: "Grants a predefined role in an Ayatori project, or on one object in it.",
		Attributes:  attributes,
	}
}

func (r *ayatoriProjectRoleBindingResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan ayatoriProjectRoleBindingModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	c := r.client(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	request := &api.CreateProjectRoleBinding{Role: api.Role(plan.Role.ValueString()),
		Subject: api.Subject(plan.Subject.ValueString())}
	if !plan.Target.IsNull() {
		request.Target = api.NewOptTarget(api.Target(plan.Target.ValueString()))
	}
	project := api.Name(plan.Project.ValueString())
	b, err := c.CreateProjectRoleBinding(ctx, request, api.CreateProjectRoleBindingParams{Project: project})
	if err != nil {
		resp.Diagnostics.AddError("Creating a role binding in project "+plan.Project.ValueString(), err.Error())
		return
	}
	plan.setFrom(b)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
	waitForActive(ctx, plan.Timeouts, &plan.State, func(ctx context.Context) (*api.RoleBinding, error) {
		return c.GetProjectRoleBinding(ctx, api.GetProjectRoleBindingParams{Project: project, Binding: b.ID})
	}, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *ayatoriProjectRoleBindingResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state ayatoriProjectRoleBindingModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	c := r.client(ctx, &resp.Diagnostics)
	id := parseBindingID(state.ID.ValueString(), &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	b, err := c.GetProjectRoleBinding(ctx, api.GetProjectRoleBindingParams{Project: api.Name(state.Project.ValueString()),
		Binding: id})
	if sdk.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading role binding "+state.ID.ValueString(), err.Error())
		return
	}
	state.setFrom(b)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

// Update only changes timeouts: every other argument replaces the binding.
func (r *ayatoriProjectRoleBindingResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	resp.Diagnostics.Append(resp.State.Set(ctx, req.Plan.Raw)...)
}

func (r *ayatoriProjectRoleBindingResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state ayatoriProjectRoleBindingModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	c := r.client(ctx, &resp.Diagnostics)
	id := parseBindingID(state.ID.ValueString(), &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	err := c.DeleteProjectRoleBinding(ctx, api.DeleteProjectRoleBindingParams{Project: api.Name(state.Project.ValueString()),
		Binding: id})
	if err != nil && !sdk.IsNotFound(err) {
		resp.Diagnostics.AddError("Deleting role binding "+state.ID.ValueString(), err.Error())
	}
}

// ImportState takes <project>/<binding ID>.
func (r *ayatoriProjectRoleBindingResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	project, id, err := splitProjectScoped(req.ID)
	if err != nil {
		resp.Diagnostics.AddError("Importing a project role binding", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("project"), project)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
}

func (m *ayatoriProjectRoleBindingModel) setFrom(b *api.RoleBinding) {
	m.ID, m.Role, m.Subject = types.StringValue(b.ID.String()), types.StringValue(string(b.Role)),
		types.StringValue(string(b.Subject))
	m.Target = types.StringNull()
	if target, ok := b.Target.Get(); ok {
		m.Target = types.StringValue(string(target))
	}
	m.State, m.CreatedAt = types.StringValue(string(b.State)), types.StringValue(b.CreatedAt.Format(time.RFC3339Nano))
}

func newAyatoriPlatformRoleBindingResource() resource.Resource {
	return &ayatoriPlatformRoleBindingResource{}
}

type ayatoriPlatformRoleBindingResource struct{ ayatoriResource }

type ayatoriPlatformRoleBindingModel struct {
	ID        types.String   `tfsdk:"id"`
	Role      types.String   `tfsdk:"role"`
	Subject   types.String   `tfsdk:"subject"`
	State     types.String   `tfsdk:"state"`
	CreatedAt types.String   `tfsdk:"created_at"`
	Timeouts  timeouts.Value `tfsdk:"timeouts"`
}

func (r *ayatoriPlatformRoleBindingResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_ayatori_platform_role_binding"
}

func (r *ayatoriPlatformRoleBindingResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	attributes := bindingAttributes(ctx)
	attributes["role"] = replacing(schema.StringAttribute{
		Required:    true,
		Description: "admin, the only platform role. Changing any argument replaces the binding.",
	})
	resp.Schema = schema.Schema{
		Description: "Grants a platform role of Ayatori: creating projects and managing everything in them.",
		Attributes:  attributes,
	}
}

func (r *ayatoriPlatformRoleBindingResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan ayatoriPlatformRoleBindingModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	c := r.client(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	b, err := c.CreatePlatformRoleBinding(ctx, &api.CreatePlatformRoleBinding{Role: api.Role(plan.Role.ValueString()),
		Subject: api.Subject(plan.Subject.ValueString())})
	if err != nil {
		resp.Diagnostics.AddError("Creating a platform role binding", err.Error())
		return
	}
	plan.setFrom(b)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
	waitForActive(ctx, plan.Timeouts, &plan.State, func(ctx context.Context) (*api.RoleBinding, error) {
		return c.GetPlatformRoleBinding(ctx, api.GetPlatformRoleBindingParams{Binding: b.ID})
	}, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *ayatoriPlatformRoleBindingResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state ayatoriPlatformRoleBindingModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	c := r.client(ctx, &resp.Diagnostics)
	id := parseBindingID(state.ID.ValueString(), &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	b, err := c.GetPlatformRoleBinding(ctx, api.GetPlatformRoleBindingParams{Binding: id})
	if sdk.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading platform role binding "+state.ID.ValueString(), err.Error())
		return
	}
	state.setFrom(b)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

// Update only changes timeouts: every other argument replaces the binding.
func (r *ayatoriPlatformRoleBindingResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	resp.Diagnostics.Append(resp.State.Set(ctx, req.Plan.Raw)...)
}

func (r *ayatoriPlatformRoleBindingResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state ayatoriPlatformRoleBindingModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	c := r.client(ctx, &resp.Diagnostics)
	id := parseBindingID(state.ID.ValueString(), &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	err := c.DeletePlatformRoleBinding(ctx, api.DeletePlatformRoleBindingParams{Binding: id})
	if err != nil && !sdk.IsNotFound(err) {
		resp.Diagnostics.AddError("Deleting platform role binding "+state.ID.ValueString(), err.Error())
	}
}

func (r *ayatoriPlatformRoleBindingResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

func (m *ayatoriPlatformRoleBindingModel) setFrom(b *api.RoleBinding) {
	m.ID, m.Role, m.Subject = types.StringValue(b.ID.String()), types.StringValue(string(b.Role)),
		types.StringValue(string(b.Subject))
	m.State, m.CreatedAt = types.StringValue(string(b.State)), types.StringValue(b.CreatedAt.Format(time.RFC3339Nano))
}

// waitForActive waits within the create timeout for the binding to take effect and records the state it saw. The
// binding stays in state when the wait fails, so Terraform taints it rather than losing track of it.
func waitForActive(ctx context.Context, t timeouts.Value, state *types.String,
	get func(context.Context) (*api.RoleBinding, error), diags *diag.Diagnostics) {
	timeout, d := t.Create(ctx, activeTimeout)
	diags.Append(d...)
	if d.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	b, err := sdk.WaitForActive(ctx, get)
	if b != nil {
		*state = types.StringValue(string(b.State))
	}
	if err != nil {
		diags.AddError("Waiting for the role binding to take effect", fmt.Sprintf(
			"the binding exists but is not Active after %s: %v. The authorization engine may be behind; see the "+
				"control plane's projection lag.", timeout, err))
	}
}

func parseBindingID(id string, diags *diag.Diagnostics) uuid.UUID {
	parsed, err := uuid.Parse(id)
	if err != nil {
		diags.AddError("Invalid role binding ID", fmt.Sprintf("%q: %v", id, err))
	}
	return parsed
}
