package provider

import (
	"context"
	"testing"

	"github.com/cleura/cleura-client-go/cleura"
	"github.com/hashicorp/terraform-plugin-framework/path"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// These tests run ModifyPlan on the real schema with shoot_provider, or a block
// inside it, unknown or null. Terraform plans such a value when the
// configuration builds it from something known only after apply, and
// Crossplane (Upjet) sends a null shoot_provider for a read-only Shoot because
// it calls PlanResourceChange without core's required-attribute check.

// shootPlanTypes holds the tftypes of the shoot schema and its shoot_provider parts.
type shootPlanTypes struct {
	root, shootProvider, infra, worker, machine tftypes.Object
	workers                                     tftypes.List
}

func newShootPlanTypes(t *testing.T) shootPlanTypes {
	t.Helper()
	ctx := context.Background()
	root := shootSchema(t).Schema.Type().TerraformType(ctx).(tftypes.Object)
	sp := root.AttributeTypes["shoot_provider"].(tftypes.Object)
	workers := sp.AttributeTypes["workers"].(tftypes.List)
	worker := workers.ElementType.(tftypes.Object)
	return shootPlanTypes{
		root:          root,
		shootProvider: sp,
		infra:         sp.AttributeTypes["infrastructure_config"].(tftypes.Object),
		workers:       workers,
		worker:        worker,
		machine:       worker.AttributeTypes["machine"].(tftypes.Object),
	}
}

// shootObject builds a value of ty with the given attributes set and every other attribute null.
func shootObject(ty tftypes.Object, set map[string]tftypes.Value) tftypes.Value {
	vals := make(map[string]tftypes.Value, len(ty.AttributeTypes))
	for name, at := range ty.AttributeTypes {
		vals[name] = tftypes.NewValue(at, nil)
	}
	for name, v := range set {
		vals[name] = v
	}
	return tftypes.NewValue(ty, vals)
}

func shootStr(s string) tftypes.Value { return tftypes.NewValue(tftypes.String, s) }

func (ty shootPlanTypes) infraValue(set map[string]tftypes.Value) tftypes.Value {
	return shootObject(ty.infra, set)
}

func (ty shootPlanTypes) workersValue() tftypes.Value {
	worker := shootObject(ty.worker, map[string]tftypes.Value{
		"name": shootStr("default"),
		"machine": shootObject(ty.machine, map[string]tftypes.Value{
			"type": shootStr("b.2c4gb"), "image_name": shootStr("gardenlinux"), "image_version": shootStr("1877.28.0"),
		}),
		"volume_size": shootStr("50Gi"),
		"minimum":     tftypes.NewValue(tftypes.Number, 1),
		"maximum":     tftypes.NewValue(tftypes.Number, 1),
	})
	return tftypes.NewValue(ty.workers, []tftypes.Value{worker})
}

func (ty shootPlanTypes) shootProviderValue(infra, workers tftypes.Value) tftypes.Value {
	return shootObject(ty.shootProvider, map[string]tftypes.Value{
		"infrastructure_config":  infra,
		"load_balancer_provider": shootStr("amphora"),
		"workers":                workers,
	})
}

func (ty shootPlanTypes) shoot(name string, shootProvider tftypes.Value) tftypes.Value {
	return shootObject(ty.root, map[string]tftypes.Value{
		"name":               shootStr(name),
		"kubernetes_version": shootStr("1.35.10"),
		"shoot_provider":     shootProvider,
	})
}

// existingShoot is the prior state of a created cluster.
func (ty shootPlanTypes) existingShoot() tftypes.Value {
	return ty.shoot("plan-probe", ty.shootProviderValue(
		ty.infraValue(map[string]tftypes.Value{
			"floating_pool_name":   shootStr("ext-net"),
			"network_id":           shootStr("net-1"),
			"router_id":            shootStr("router-1"),
			"workers_network_cidr": shootStr("10.250.0.0/16"),
		}),
		ty.workersValue(),
	))
}

func runShootModifyPlan(t *testing.T, state, plan tftypes.Value) *fwresource.ModifyPlanResponse {
	t.Helper()
	sch := shootSchema(t).Schema
	r := &GardenerShootResource{config: &ProviderConfig{Client: &cleura.Client{}}}
	req := fwresource.ModifyPlanRequest{
		Config: tfsdk.Config{Raw: plan, Schema: sch},
		Plan:   tfsdk.Plan{Raw: plan, Schema: sch},
		State:  tfsdk.State{Raw: state, Schema: sch},
	}
	resp := &fwresource.ModifyPlanResponse{Plan: req.Plan}
	r.ModifyPlan(context.Background(), req, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("ModifyPlan errored: %v", resp.Diagnostics)
	}
	return resp
}

// shootAt walks v down the named object attributes, failing the test at an unknown or null step.
func shootAt(t *testing.T, v tftypes.Value, names ...string) tftypes.Value {
	t.Helper()
	for _, name := range names {
		if !v.IsKnown() || v.IsNull() {
			t.Fatalf("cannot read %q: parent is unknown or null", name)
		}
		var m map[string]tftypes.Value
		if err := v.As(&m); err != nil {
			t.Fatalf("reading %q: %v", name, err)
		}
		v = m[name]
	}
	return v
}

func hasReplace(resp *fwresource.ModifyPlanResponse, p path.Path) bool {
	for _, rp := range resp.RequiresReplace {
		if rp.Equal(p) {
			return true
		}
	}
	return false
}

var (
	replaceFloatingPool = path.Root("shoot_provider").AtName("infrastructure_config").AtName("floating_pool_name")
	replaceLoadBalancer = path.Root("shoot_provider").AtName("load_balancer_provider")
)

func TestShootModifyPlanCreateUnknownShootProvider(t *testing.T) {
	ty := newShootPlanTypes(t)
	plan := ty.shoot("plan-probe", tftypes.NewValue(ty.shootProvider, tftypes.UnknownValue))

	resp := runShootModifyPlan(t, tftypes.NewValue(ty.root, nil), plan)

	if sp := shootAt(t, resp.Plan.Raw, "shoot_provider"); sp.IsKnown() {
		t.Errorf("planned shoot_provider = %v, want it left unknown", sp)
	}
}

func TestShootModifyPlanCreateUnknownInfrastructureConfig(t *testing.T) {
	ty := newShootPlanTypes(t)
	plan := ty.shoot("plan-probe", ty.shootProviderValue(
		tftypes.NewValue(ty.infra, tftypes.UnknownValue),
		ty.workersValue(),
	))

	resp := runShootModifyPlan(t, tftypes.NewValue(ty.root, nil), plan)

	if infra := shootAt(t, resp.Plan.Raw, "shoot_provider", "infrastructure_config"); infra.IsKnown() {
		t.Errorf("planned infrastructure_config = %v, want it left unknown", infra)
	}
	// workers are known, so their pinning still runs: zones is left unknown on create.
	var workers []tftypes.Value
	if err := shootAt(t, resp.Plan.Raw, "shoot_provider", "workers").As(&workers); err != nil || len(workers) != 1 {
		t.Fatalf("planned workers = %v (err %v), want one known worker", workers, err)
	}
	if zones := shootAt(t, workers[0], "zones"); zones.IsKnown() {
		t.Errorf("planned worker zones = %v, want unknown on create", zones)
	}
}

func TestShootModifyPlanCreateUnknownWorkers(t *testing.T) {
	ty := newShootPlanTypes(t)
	plan := ty.shoot("plan-probe", ty.shootProviderValue(
		ty.infraValue(map[string]tftypes.Value{"floating_pool_name": shootStr("ext-net")}),
		tftypes.NewValue(ty.workers, tftypes.UnknownValue),
	))

	resp := runShootModifyPlan(t, tftypes.NewValue(ty.root, nil), plan)

	if workers := shootAt(t, resp.Plan.Raw, "shoot_provider", "workers"); workers.IsKnown() {
		t.Errorf("planned workers = %v, want them left unknown", workers)
	}
	// infrastructure_config is known, so its pinning still runs.
	if id := shootAt(t, resp.Plan.Raw, "shoot_provider", "infrastructure_config", "network_id"); id.IsKnown() {
		t.Errorf("planned network_id = %v, want unknown on create", id)
	}
}

func TestShootModifyPlanUpdateUnknownShootProvider(t *testing.T) {
	ty := newShootPlanTypes(t)
	unknownSP := tftypes.NewValue(ty.shootProvider, tftypes.UnknownValue)

	t.Run("name change still replaces", func(t *testing.T) {
		resp := runShootModifyPlan(t, ty.existingShoot(), ty.shoot("renamed", unknownSP))
		if !hasReplace(resp, path.Root("name")) {
			t.Errorf("RequiresReplace = %v, want it to include name", resp.RequiresReplace)
		}
	})

	t.Run("unknown immutable fields count as changed", func(t *testing.T) {
		resp := runShootModifyPlan(t, ty.existingShoot(), ty.shoot("plan-probe", unknownSP))
		for _, p := range []path.Path{replaceFloatingPool, replaceLoadBalancer} {
			if !hasReplace(resp, p) {
				t.Errorf("RequiresReplace = %v, want it to include %s", resp.RequiresReplace, p)
			}
		}
	})
}

func TestShootModifyPlanUpdateUnknownInfrastructureConfig(t *testing.T) {
	ty := newShootPlanTypes(t)
	plan := ty.shoot("plan-probe", ty.shootProviderValue(
		tftypes.NewValue(ty.infra, tftypes.UnknownValue),
		ty.workersValue(),
	))

	resp := runShootModifyPlan(t, ty.existingShoot(), plan)

	if !hasReplace(resp, replaceFloatingPool) {
		t.Errorf("RequiresReplace = %v, want it to include floating_pool_name", resp.RequiresReplace)
	}
	// load_balancer_provider is known and unchanged.
	if hasReplace(resp, replaceLoadBalancer) {
		t.Errorf("RequiresReplace = %v, want no load_balancer_provider replace", resp.RequiresReplace)
	}
}

func TestShootModifyPlanNullShootProvider(t *testing.T) {
	ty := newShootPlanTypes(t)
	plan := ty.shoot("plan-probe", tftypes.NewValue(ty.shootProvider, nil))

	t.Run("create", func(t *testing.T) {
		runShootModifyPlan(t, tftypes.NewValue(ty.root, nil), plan)
	})

	t.Run("update", func(t *testing.T) {
		resp := runShootModifyPlan(t, ty.existingShoot(), plan)
		if len(resp.RequiresReplace) != 0 {
			t.Errorf("RequiresReplace = %v, want none: a null shoot_provider has nothing to compare", resp.RequiresReplace)
		}
	})
}

// TestShootModifyPlanUpdateKnownUnchanged guards the ordinary path: a known,
// unchanged shoot_provider plans no replace and pins the computed ids from state.
func TestShootModifyPlanUpdateKnownUnchanged(t *testing.T) {
	ty := newShootPlanTypes(t)
	plan := ty.shoot("plan-probe", ty.shootProviderValue(
		ty.infraValue(map[string]tftypes.Value{
			"floating_pool_name": shootStr("ext-net"),
			"network_id":         tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
			"router_id":          tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
		}),
		ty.workersValue(),
	))

	resp := runShootModifyPlan(t, ty.existingShoot(), plan)

	if len(resp.RequiresReplace) != 0 {
		t.Errorf("RequiresReplace = %v, want none", resp.RequiresReplace)
	}
	if got := shootAt(t, resp.Plan.Raw, "shoot_provider", "infrastructure_config", "network_id"); !got.Equal(shootStr("net-1")) {
		t.Errorf("planned network_id = %v, want net-1 pinned from state", got)
	}
}
