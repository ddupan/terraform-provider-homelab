package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/sdk"
)

func newAyatoriProjectResource() resource.Resource { return &ayatoriProjectResource{} }

type ayatoriProjectResource struct{ ayatoriResource }

type ayatoriProjectModel struct {
	ID   types.String `tfsdk:"id"`
	Name types.String `tfsdk:"name"`
	UID  types.String `tfsdk:"uid"`
}

func (r *ayatoriProjectResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_ayatori_project"
}

func (r *ayatoriProjectResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "An Ayatori project: the boundary of authorization and the namespace of its resources. Only a " +
			"platform admin creates and deletes projects; deleting one that still has resources fails.",
		Attributes: map[string]schema.Attribute{
			"id": computedStable("The project name."),
			"name": schema.StringAttribute{
				Required: true, Description: "DNS label; part of the resources' host names. Changing it replaces the project.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"uid": computedStable("Distinguishes a project from an earlier one of the same name."),
		},
	}
}

func (r *ayatoriProjectResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan ayatoriProjectModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	c := r.client(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	p, err := c.CreateProject(ctx, &api.CreateProject{Name: api.Name(plan.Name.ValueString())})
	if err != nil {
		resp.Diagnostics.AddError("Creating project "+plan.Name.ValueString(), err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, projectModel(p))...)
}

func (r *ayatoriProjectResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state ayatoriProjectModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	c := r.client(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	p, err := c.GetProject(ctx, api.GetProjectParams{Project: api.Name(state.Name.ValueString())})
	if sdk.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading project "+state.Name.ValueString(), err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, projectModel(p))...)
}

// Update is never called: the only argument forces replacement.
func (r *ayatoriProjectResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	resp.Diagnostics.Append(resp.State.Set(ctx, req.Plan.Raw)...)
}

func (r *ayatoriProjectResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state ayatoriProjectModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	c := r.client(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	err := c.DeleteProject(ctx, api.DeleteProjectParams{Project: api.Name(state.Name.ValueString())})
	if err != nil && !sdk.IsNotFound(err) {
		resp.Diagnostics.AddError("Deleting project "+state.Name.ValueString(), err.Error())
	}
}

func (r *ayatoriProjectResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("name"), req, resp)
}

func projectModel(p *api.Project) ayatoriProjectModel {
	return ayatoriProjectModel{ID: types.StringValue(string(p.Metadata.Name)), Name: types.StringValue(string(p.Metadata.Name)),
		UID: types.StringValue(p.Metadata.UID.String())}
}

// computedStable is a server-assigned value that does not change during the object's life.
func computedStable(description string) schema.StringAttribute {
	return schema.StringAttribute{Computed: true, Description: description,
		PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}}
}

// projectScoped joins and splits the import ID of an object in a project: <project>/<name>.
func projectScoped(project, name string) string { return project + "/" + name }

func splitProjectScoped(id string) (project, name string, err error) {
	project, name, ok := strings.Cut(id, "/")
	if !ok || project == "" || name == "" {
		return "", "", fmt.Errorf("import ID %q: want <project>/<name>", id)
	}
	return project, name, nil
}

// importProjectScoped imports an object in a project by <project>/<name>.
func importProjectScoped(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	project, name, err := splitProjectScoped(req.ID)
	if err != nil {
		resp.Diagnostics.AddError("Invalid import ID", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("project"), project)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), name)...)
}
