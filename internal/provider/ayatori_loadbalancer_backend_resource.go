package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timetypes/timetypes"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int32default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/types"
	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/sdk"
)

func newAyatoriLoadBalancerBackendResource() resource.Resource {
	return &ayatoriLoadBalancerBackendResource{}
}

type ayatoriLoadBalancerBackendResource struct{ ayatoriResource }

type lbBackendModel struct {
	ID            types.String         `tfsdk:"id"`
	Project       types.String         `tfsdk:"project"`
	Name          types.String         `tfsdk:"name"`
	Endpoints     []endpointModel      `tfsdk:"endpoints"`
	ProxyProtocol types.String         `tfsdk:"proxy_protocol"`
	DrainTimeout  timetypes.GoDuration `tfsdk:"drain_timeout"`
	HealthCheck   *healthCheckModel    `tfsdk:"health_check"`
	UID           types.String         `tfsdk:"uid"`
}

type endpointModel struct {
	Address types.String `tfsdk:"address"`
	Port    types.Int32  `tfsdk:"port"`
}

type healthCheckModel struct {
	Type               types.String         `tfsdk:"type"`
	Port               types.Int32          `tfsdk:"port"`
	Path               types.String         `tfsdk:"path"`
	ExpectedStatuses   types.Set            `tfsdk:"expected_statuses"`
	Interval           timetypes.GoDuration `tfsdk:"interval"`
	Timeout            timetypes.GoDuration `tfsdk:"timeout"`
	HealthyThreshold   types.Int32          `tfsdk:"healthy_threshold"`
	UnhealthyThreshold types.Int32          `tfsdk:"unhealthy_threshold"`
}

// The defaults are the API's (openapi.yaml declares them); declaring them here makes removing an argument go back to
// the default instead of keeping the last value. The server always returns these fields.
const (
	defaultProxyProtocol      = "None"
	defaultDrainTimeout       = "30s"
	defaultHealthCheckType    = "TCP"
	defaultInterval           = "5s"
	defaultTimeout            = "3s"
	defaultHealthyThreshold   = 2
	defaultUnhealthyThreshold = 3
)

var (
	endpointType    = types.ObjectType{AttrTypes: map[string]attr.Type{"address": types.StringType, "port": types.Int32Type}}
	healthCheckType = map[string]attr.Type{
		"type": types.StringType, "port": types.Int32Type, "path": types.StringType,
		"expected_statuses": types.SetType{ElemType: types.Int32Type}, "interval": timetypes.GoDurationType{},
		"timeout": timetypes.GoDurationType{}, "healthy_threshold": types.Int32Type, "unhealthy_threshold": types.Int32Type,
	}
)

func (r *ayatoriLoadBalancerBackendResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_ayatori_loadbalancer_backend"
}

func (r *ayatoriLoadBalancerBackendResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A set of endpoints and how to talk to them, referenced by name from the ports of load balancers " +
			"in the same project. Several load balancers and ports may share one.",
		Attributes: map[string]schema.Attribute{
			"id":      computedStable("<project>/<name>."),
			"project": replacing(schema.StringAttribute{Required: true}),
			"name":    replacing(schema.StringAttribute{Required: true, Description: "DNS label."}),
			"endpoints": schema.ListNestedAttribute{
				Optional: true, Computed: true, Default: listdefault.StaticValue(types.ListValueMust(endpointType, nil)),
				Description: "Replaced as a whole. Empty, the ports that reference the backend refuse connections.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"address": schema.StringAttribute{Required: true,
						Description: "IP address or DNS name; the data plane resolves names periodically."},
					"port": schema.Int32Attribute{Required: true},
				}},
			},
			"proxy_protocol": schema.StringAttribute{
				Optional: true, Computed: true, Default: stringdefault.StaticString(defaultProxyProtocol),
				Description: "None, V1 or V2: send a PROXY header carrying the client address (health checks too).",
			},
			"drain_timeout": schema.StringAttribute{
				Optional: true, Computed: true, CustomType: timetypes.GoDurationType{},
				Default:     stringdefault.StaticString(defaultDrainTimeout),
				Description: "How long a removed endpoint keeps its connections, as a Go duration.",
			},
			"health_check": schema.SingleNestedAttribute{
				Optional: true, Computed: true, Default: objectdefault.StaticValue(defaultHealthCheck()),
				Description: "Decides whether an endpoint receives new connections. HTTP checks need path; timeout must " +
					"not exceed interval.",
				Attributes: map[string]schema.Attribute{
					"type": schema.StringAttribute{Optional: true, Computed: true,
						Default: stringdefault.StaticString(defaultHealthCheckType), Description: "TCP or HTTP."},
					"port": schema.Int32Attribute{Optional: true,
						Description: "Probe this port instead of each endpoint's own."},
					"path": schema.StringAttribute{Optional: true, Description: "HTTP only."},
					"expected_statuses": schema.SetAttribute{Optional: true, ElementType: types.Int32Type,
						Description: "HTTP only; omitted, 200."},
					"interval": schema.StringAttribute{Optional: true, Computed: true, CustomType: timetypes.GoDurationType{},
						Default: stringdefault.StaticString(defaultInterval)},
					"timeout": schema.StringAttribute{Optional: true, Computed: true, CustomType: timetypes.GoDurationType{},
						Default: stringdefault.StaticString(defaultTimeout)},
					"healthy_threshold": schema.Int32Attribute{Optional: true, Computed: true,
						Default: int32default.StaticInt32(defaultHealthyThreshold)},
					"unhealthy_threshold": schema.Int32Attribute{Optional: true, Computed: true,
						Default: int32default.StaticInt32(defaultUnhealthyThreshold)},
				},
			},
			"uid": computedStable("Distinguishes the backend from an earlier one of the same name."),
		},
	}
}

func defaultHealthCheck() types.Object {
	return types.ObjectValueMust(healthCheckType, map[string]attr.Value{
		"type": types.StringValue(defaultHealthCheckType), "port": types.Int32Null(), "path": types.StringNull(),
		"expected_statuses": types.SetNull(types.Int32Type),
		"interval":          timetypes.NewGoDurationValueFromStringMust(defaultInterval),
		"timeout":           timetypes.NewGoDurationValueFromStringMust(defaultTimeout),
		"healthy_threshold": types.Int32Value(defaultHealthyThreshold), "unhealthy_threshold": types.Int32Value(defaultUnhealthyThreshold),
	})
}

func (r *ayatoriLoadBalancerBackendResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan lbBackendModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	c := r.client(ctx, &resp.Diagnostics)
	spec := plan.spec(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	b, err := c.CreateLoadBalancerBackend(ctx, &api.CreateLoadBalancerBackend{Name: api.Name(plan.Name.ValueString()),
		Spec: spec}, api.CreateLoadBalancerBackendParams{Project: api.Name(plan.Project.ValueString())})
	if err != nil {
		resp.Diagnostics.AddError("Creating load balancer backend "+plan.id(), err.Error())
		return
	}
	resp.Diagnostics.Append(setRevision(ctx, resp.Private, b.Metadata.Revision)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, lbBackendFrom(ctx, b, &resp.Diagnostics))...)
}

func (r *ayatoriLoadBalancerBackendResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state lbBackendModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	c := r.client(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	b, err := c.GetLoadBalancerBackend(ctx, api.GetLoadBalancerBackendParams{Project: api.Name(state.Project.ValueString()),
		Name: api.Name(state.Name.ValueString())})
	if sdk.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading load balancer backend "+state.id(), err.Error())
		return
	}
	resp.Diagnostics.Append(setRevision(ctx, resp.Private, b.Metadata.Revision)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, lbBackendFrom(ctx, b, &resp.Diagnostics))...)
}

func (r *ayatoriLoadBalancerBackendResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan lbBackendModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	c := r.client(ctx, &resp.Diagnostics)
	spec := plan.spec(ctx, &resp.Diagnostics)
	revision := getRevision(ctx, req.Private, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	b, err := c.ReplaceLoadBalancerBackend(ctx, &api.ReplaceLoadBalancerBackend{Spec: spec},
		api.ReplaceLoadBalancerBackendParams{Project: api.Name(plan.Project.ValueString()),
			Name: api.Name(plan.Name.ValueString()), IfMatch: revision})
	if err != nil {
		resp.Diagnostics.AddError("Updating load balancer backend "+plan.id(), conflictHint(err))
		return
	}
	resp.Diagnostics.Append(setRevision(ctx, resp.Private, b.Metadata.Revision)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, lbBackendFrom(ctx, b, &resp.Diagnostics))...)
}

func (r *ayatoriLoadBalancerBackendResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state lbBackendModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	c := r.client(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	err := c.DeleteLoadBalancerBackend(ctx, api.DeleteLoadBalancerBackendParams{Project: api.Name(state.Project.ValueString()),
		Name: api.Name(state.Name.ValueString())})
	if err != nil && !sdk.IsNotFound(err) {
		resp.Diagnostics.AddError("Deleting load balancer backend "+state.id(), err.Error())
	}
}

// ImportState takes <project>/<name>.
func (r *ayatoriLoadBalancerBackendResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importProjectScoped(ctx, req, resp)
}

func (m lbBackendModel) id() string {
	return projectScoped(m.Project.ValueString(), m.Name.ValueString())
}

func (m lbBackendModel) spec(ctx context.Context, diags *diag.Diagnostics) api.LoadBalancerBackendSpec {
	spec := api.LoadBalancerBackendSpec{
		Endpoints: make([]api.Endpoint, len(m.Endpoints)),
		ProxyProtocol: api.NewOptLoadBalancerBackendSpecProxyProtocol(
			api.LoadBalancerBackendSpecProxyProtocol(m.ProxyProtocol.ValueString())),
		DrainTimeout: api.NewOptDuration(duration(m.DrainTimeout, diags)),
	}
	for i, e := range m.Endpoints {
		spec.Endpoints[i] = api.Endpoint{Address: e.Address.ValueString(), Port: api.Port(e.Port.ValueInt32())}
	}
	if hc := m.HealthCheck; hc != nil {
		out := api.HealthCheck{
			Type:               api.NewOptHealthCheckType(api.HealthCheckType(hc.Type.ValueString())),
			Interval:           api.NewOptDuration(duration(hc.Interval, diags)),
			Timeout:            api.NewOptDuration(duration(hc.Timeout, diags)),
			HealthyThreshold:   api.NewOptInt32(hc.HealthyThreshold.ValueInt32()),
			UnhealthyThreshold: api.NewOptInt32(hc.UnhealthyThreshold.ValueInt32()),
		}
		if !hc.Port.IsNull() {
			out.Port = api.NewOptPort(api.Port(hc.Port.ValueInt32()))
		}
		if !hc.Path.IsNull() {
			out.Path = api.NewOptString(hc.Path.ValueString())
		}
		diags.Append(hc.ExpectedStatuses.ElementsAs(ctx, &out.ExpectedStatuses, true)...)
		spec.HealthCheck = api.NewOptHealthCheck(out)
	}
	return spec
}

func lbBackendFrom(ctx context.Context, b *api.LoadBalancerBackend, diags *diag.Diagnostics) lbBackendModel {
	project := b.Metadata.Project.Or("")
	m := lbBackendModel{
		ID: types.StringValue(projectScoped(string(project), string(b.Metadata.Name))), Project: types.StringValue(string(project)),
		Name: types.StringValue(string(b.Metadata.Name)), Endpoints: make([]endpointModel, len(b.Spec.Endpoints)),
		ProxyProtocol: types.StringValue(string(b.Spec.ProxyProtocol.Value)),
		DrainTimeout:  goDuration(b.Spec.DrainTimeout.Value),
		UID:           types.StringValue(b.Metadata.UID.String()),
	}
	for i, e := range b.Spec.Endpoints {
		m.Endpoints[i] = endpointModel{Address: types.StringValue(e.Address), Port: types.Int32Value(int32(e.Port))}
	}
	hc := b.Spec.HealthCheck.Value
	m.HealthCheck = &healthCheckModel{
		Type:               types.StringValue(string(hc.Type.Value)),
		Port:               types.Int32Null(),
		Path:               types.StringNull(),
		ExpectedStatuses:   types.SetNull(types.Int32Type),
		Interval:           goDuration(hc.Interval.Value),
		Timeout:            goDuration(hc.Timeout.Value),
		HealthyThreshold:   types.Int32Value(hc.HealthyThreshold.Value),
		UnhealthyThreshold: types.Int32Value(hc.UnhealthyThreshold.Value),
	}
	if port, ok := hc.Port.Get(); ok {
		m.HealthCheck.Port = types.Int32Value(int32(port))
	}
	if path, ok := hc.Path.Get(); ok {
		m.HealthCheck.Path = types.StringValue(path)
	}
	if len(hc.ExpectedStatuses) > 0 {
		var d diag.Diagnostics
		m.HealthCheck.ExpectedStatuses, d = types.SetValueFrom(ctx, types.Int32Type, hc.ExpectedStatuses)
		diags.Append(d...)
	}
	return m
}

// goDuration is d in the shortest spelling, the way configurations usually write it, so an import matches them.
// Other spellings of the same duration are kept by GoDuration's semantic equality.
func goDuration(d time.Duration) timetypes.GoDuration {
	return timetypes.NewGoDurationValueFromStringMust(shortDuration(d))
}

// shortDuration drops the zero units time.Duration.String writes after hours and minutes: 1h, 1h30m, 1m.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func duration(d timetypes.GoDuration, diags *diag.Diagnostics) time.Duration {
	value, dd := d.ValueGoDuration()
	diags.Append(dd...)
	return value
}

// privateState is the part of resource.CreateResponse etc. that holds provider-private state.
type privateState interface {
	SetKey(ctx context.Context, key string, value []byte) diag.Diagnostics
}

type privateGetter interface {
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
}

// The object's revision is kept in private state: it changes with every write, and showing it would make every
// write look like drift. Updates send it as If-Match.
const revisionKey = "revision"

func setRevision(ctx context.Context, private privateState, revision string) diag.Diagnostics {
	data, err := json.Marshal(revision)
	if err != nil {
		var d diag.Diagnostics
		d.AddError("Saving the revision", err.Error())
		return d
	}
	return private.SetKey(ctx, revisionKey, data)
}

// getRevision returns the If-Match for an update; without a recorded revision the write is unconditional.
func getRevision(ctx context.Context, private privateGetter, diags *diag.Diagnostics) api.OptString {
	data, d := private.GetKey(ctx, revisionKey)
	diags.Append(d...)
	var revision string
	if len(data) == 0 || json.Unmarshal(data, &revision) != nil || revision == "" {
		return api.OptString{}
	}
	return api.NewOptString(revision)
}

// conflictHint explains a 412: someone else wrote the object after the last refresh.
func conflictHint(err error) string {
	if problem, ok := errors.AsType[*api.ProblemStatusCode](err); ok && problem.StatusCode == http.StatusPreconditionFailed {
		return err.Error() + "\n\nThe object changed after Terraform last read it. Run terraform plan again to see " +
			"the change, then apply."
	}
	return err.Error()
}
