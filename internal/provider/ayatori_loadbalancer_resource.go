package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-timetypes/timetypes"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/sdk"
)

const (
	defaultIdleTimeout = "1h"
	// deleteTimeout bounds the wait for a deleted load balancer to disappear (its DNS record removed, VIP released).
	deleteTimeout = 10 * time.Minute
	// requestedAddressKey holds spec.address in private state: the address the load balancer was created with, or
	// empty when it was allocated. Updates must send it unchanged.
	requestedAddressKey = "requested_address"
)

func newAyatoriLoadBalancerResource() resource.Resource { return &ayatoriLoadBalancerResource{} }

type ayatoriLoadBalancerResource struct{ ayatoriResource }

type lbModel struct {
	ID       types.String   `tfsdk:"id"`
	Project  types.String   `tfsdk:"project"`
	Name     types.String   `tfsdk:"name"`
	Address  types.String   `tfsdk:"address"`
	Ports    []lbPortModel  `tfsdk:"ports"`
	Hostname types.String   `tfsdk:"hostname"`
	UID      types.String   `tfsdk:"uid"`
	Timeouts timeouts.Value `tfsdk:"timeouts"`
}

type lbPortModel struct {
	Name        types.String         `tfsdk:"name"`
	Port        types.Int32          `tfsdk:"port"`
	Backend     types.String         `tfsdk:"backend"`
	IdleTimeout timetypes.GoDuration `tfsdk:"idle_timeout"`
}

func (r *ayatoriLoadBalancerResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_ayatori_loadbalancer"
}

func (r *ayatoriLoadBalancerResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "An L4 TCP entry point: a VIP from the pool with ports forwarding to load balancer backends. " +
			"Creating returns once the VIP is allocated, without waiting for the hosts to program it; deleting waits " +
			"until the VIP is released.",
		Attributes: map[string]schema.Attribute{
			"id":      computedStable("<project>/<name>."),
			"project": replacing(schema.StringAttribute{Required: true}),
			"name": replacing(schema.StringAttribute{Required: true,
				Description: "DNS label; the host name is <name>.<project>.<zone>."}),
			"address": schema.StringAttribute{
				Optional: true, Computed: true,
				Description: "The VIP. Set it to request an address from the pool; omitted, one is allocated. The VIP " +
					"stays for the load balancer's life: setting a different address replaces it.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplaceIfConfigured()},
			},
			"ports": schema.ListNestedAttribute{
				Required: true, Description: "TCP ports on the VIP; port numbers are unique.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"name": schema.StringAttribute{Optional: true},
					"port": schema.Int32Attribute{Required: true},
					"backend": schema.StringAttribute{Required: true,
						Description: "Name of a load balancer backend in the project; while it is missing the port refuses " +
							"connections."},
					"idle_timeout": schema.StringAttribute{
						Optional: true, Computed: true, CustomType: timetypes.GoDurationType{},
						Default:     stringdefault.StaticString(defaultIdleTimeout),
						Description: "Idle limit of the client and backend connections, as a Go duration.",
					},
				}},
			},
			"hostname": schema.StringAttribute{
				Computed: true,
				Description: "DNS name confirmed to point at the VIP; null until published or without DNS. Published " +
					"asynchronously, so it may appear on a later refresh.",
			},
			"uid":      computedStable("Distinguishes the load balancer from an earlier one of the same name."),
			"timeouts": timeouts.Attributes(ctx, timeouts.Opts{Delete: true}),
		},
	}
}

func (r *ayatoriLoadBalancerResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan lbModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	c := r.client(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	var requested netip.Addr
	if !plan.Address.IsUnknown() && !plan.Address.IsNull() {
		var err error
		if requested, err = netip.ParseAddr(plan.Address.ValueString()); err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("address"), "Invalid address", err.Error())
			return
		}
	}
	lb, err := c.CreateLoadBalancer(ctx, &api.CreateLoadBalancer{Name: api.Name(plan.Name.ValueString()),
		Spec: plan.spec(requested)}, api.CreateLoadBalancerParams{Project: api.Name(plan.Project.ValueString())})
	if err != nil {
		resp.Diagnostics.AddError("Creating load balancer "+plan.id(), err.Error())
		return
	}
	resp.Diagnostics.Append(r.save(ctx, lb, plan, resp.Private, &resp.State)...)
}

func (r *ayatoriLoadBalancerResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state lbModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	c := r.client(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	lb, err := c.GetLoadBalancer(ctx, state.params())
	if sdk.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading load balancer "+state.id(), err.Error())
		return
	}
	resp.Diagnostics.Append(r.save(ctx, lb, state, resp.Private, &resp.State)...)
}

func (r *ayatoriLoadBalancerResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan lbModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	c := r.client(ctx, &resp.Diagnostics)
	revision := getRevision(ctx, req.Private, &resp.Diagnostics)
	requested := getRequestedAddress(ctx, req.Private, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	params := api.ReplaceLoadBalancerParams{Project: api.Name(plan.Project.ValueString()),
		Name: api.Name(plan.Name.ValueString()), IfMatch: revision}
	lb, err := c.ReplaceLoadBalancer(ctx, &api.ReplaceLoadBalancer{Spec: plan.spec(requested)}, params)
	if err != nil {
		resp.Diagnostics.AddError("Updating load balancer "+plan.id(), conflictHint(err))
		return
	}
	resp.Diagnostics.Append(r.save(ctx, lb, plan, resp.Private, &resp.State)...)
}

func (r *ayatoriLoadBalancerResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state lbModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	c := r.client(ctx, &resp.Diagnostics)
	timeout, d := state.Timeouts.Delete(ctx, deleteTimeout)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	_, err := c.DeleteLoadBalancer(ctx, api.DeleteLoadBalancerParams{Project: api.Name(state.Project.ValueString()),
		Name: api.Name(state.Name.ValueString())})
	if sdk.IsNotFound(err) {
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Deleting load balancer "+state.id(), err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := sdk.WaitForDeleted(ctx, func(ctx context.Context) (*api.LoadBalancer, error) {
		return c.GetLoadBalancer(ctx, state.params())
	}); err != nil {
		resp.Diagnostics.AddError("Waiting for load balancer "+state.id()+" to be deleted", fmt.Sprintf(
			"deletion started but the load balancer still exists after %s (its DNS record or VIP not yet released): %v",
			timeout, err))
	}
}

// ImportState takes <project>/<name>.
func (r *ayatoriLoadBalancerResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importProjectScoped(ctx, req, resp)
}

type stateSetter interface {
	Set(ctx context.Context, val any) diag.Diagnostics
}

// save records lb in state, and its revision and requested address in private state.
func (r *ayatoriLoadBalancerResource) save(ctx context.Context, lb *api.LoadBalancer, prior lbModel,
	private privateState, state stateSetter) diag.Diagnostics {
	var diags diag.Diagnostics
	diags.Append(setRevision(ctx, private, lb.Metadata.Revision)...)
	requested := ""
	if addr, ok := lb.Spec.Address.Get(); ok {
		requested = addr.String()
	}
	data, _ := json.Marshal(requested)
	diags.Append(private.SetKey(ctx, requestedAddressKey, data)...)
	diags.Append(state.Set(ctx, lbFrom(lb, prior))...)
	return diags
}

func getRequestedAddress(ctx context.Context, private privateGetter, diags *diag.Diagnostics) netip.Addr {
	data, d := private.GetKey(ctx, requestedAddressKey)
	diags.Append(d...)
	var requested string
	if len(data) == 0 || json.Unmarshal(data, &requested) != nil || requested == "" {
		return netip.Addr{}
	}
	addr, err := netip.ParseAddr(requested)
	if err != nil {
		diags.AddError("Invalid private state", err.Error())
	}
	return addr
}

func (m lbModel) id() string { return projectScoped(m.Project.ValueString(), m.Name.ValueString()) }

func (m lbModel) params() api.GetLoadBalancerParams {
	return api.GetLoadBalancerParams{Project: api.Name(m.Project.ValueString()), Name: api.Name(m.Name.ValueString())}
}

func (m lbModel) spec(requested netip.Addr) api.LoadBalancerSpec {
	spec := api.LoadBalancerSpec{Ports: make([]api.LoadBalancerPort, len(m.Ports))}
	if requested.IsValid() {
		spec.Address = api.NewOptIPv4(requested)
	}
	for i, p := range m.Ports {
		idle, _ := p.IdleTimeout.ValueGoDuration()
		spec.Ports[i] = api.LoadBalancerPort{Port: api.Port(p.Port.ValueInt32()),
			BackendRef: api.BackendRef{Name: api.Name(p.Backend.ValueString())}, IdleTimeout: api.NewOptDuration(idle)}
		if !p.Name.IsNull() {
			spec.Ports[i].Name = api.NewOptName(api.Name(p.Name.ValueString()))
		}
	}
	return spec
}

// lbFrom is lb as state; prior (the plan or the previous state) supplies the timeouts.
func lbFrom(lb *api.LoadBalancer, prior lbModel) lbModel {
	project := string(lb.Metadata.Project.Or(""))
	m := lbModel{
		ID: types.StringValue(projectScoped(project, string(lb.Metadata.Name))), Project: types.StringValue(project),
		Name: types.StringValue(string(lb.Metadata.Name)), Address: types.StringValue(lb.Status.Address.String()),
		Ports: make([]lbPortModel, len(lb.Spec.Ports)), Hostname: types.StringNull(),
		UID: types.StringValue(lb.Metadata.UID.String()), Timeouts: prior.Timeouts,
	}
	if hostname, ok := lb.Status.Hostname.Get(); ok {
		m.Hostname = types.StringValue(hostname)
	}
	for i, p := range lb.Spec.Ports {
		m.Ports[i] = lbPortModel{Name: types.StringNull(), Port: types.Int32Value(int32(p.Port)),
			Backend: types.StringValue(string(p.BackendRef.Name)), IdleTimeout: goDuration(p.IdleTimeout.Value)}
		if name, ok := p.Name.Get(); ok {
			m.Ports[i].Name = types.StringValue(string(name))
		}
	}
	return m
}
