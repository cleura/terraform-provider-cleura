package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/cleura/cleura-client-go/api"
	"github.com/cleura/terraform-provider-cleura/internal/provider/resource_gardener_shoot"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

var _ resource.Resource = (*GardenerShootResource)(nil)

var _ resource.ResourceWithModifyPlan = (*GardenerShootResource)(nil)
var _ resource.ResourceWithImportState = (*GardenerShootResource)(nil)
var _ resource.ResourceWithValidateConfig = (*GardenerShootResource)(nil)

func NewGardenerShootResource() resource.Resource {
	return &GardenerShootResource{}
}

type GardenerShootResource struct {
	config *ProviderConfig
}

func (r *GardenerShootResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.config = fromResource(ctx, req, resp)
}

func (r *GardenerShootResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_gardener_shoot"
}

func (r *GardenerShootResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = withShootDescriptions(resource_gardener_shoot.GardenerShootResourceSchema(ctx))
}

// shootProject resolves the OpenStack project a shoot operation acts on.
//
// Create resolves it from the configuration, falling back to the provider;
// every later operation takes it from state, so that editing the provider's
// project_id does not retarget a cluster that already exists somewhere else.
func (r *GardenerShootResource) shootProject(explicit types.String, diags *diag.Diagnostics) (string, bool) {
	projectID, err := resolveProjectID(r.config, explicit.ValueString())
	if err != nil {
		diags.AddAttributeError(path.Root("project_id"), "Missing Cleura project_id",
			capitalizeFirst(err.Error())+". It is required for Gardener resources.")
		return "", false
	}
	return projectID, true
}

func (r *GardenerShootResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if !require(r.config, &resp.Diagnostics, false) {
		return
	}

	var data shootModel

	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	projectID, ok := r.shootProject(data.ProjectID, &resp.Diagnostics)
	if !ok {
		return
	}
	// Record the resolved project so every later read, update and delete uses
	// this one rather than whatever the provider is pointed at by then.
	data.ProjectID = types.StringValue(projectID)

	var workers []api.GardenerCreateShootWorker

	var workersList []resource_gardener_shoot.WorkersValue
	resp.Diagnostics.Append(data.ShootProvider.Workers.ElementsAs(ctx, &workersList, false)...)
	if resp.Diagnostics.HasError() {
		return
	}

	for _, worker := range workersList {
		workerGroup, ok := workerToCreateWorker(ctx, worker, &resp.Diagnostics)
		if !ok {
			return
		}
		workers = append(workers, workerGroup)
	}

	infraConfigValuable, diags := resource_gardener_shoot.InfrastructureConfigType{}.ValueFromObject(ctx, data.ShootProvider.InfrastructureConfig)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	infraConfig := infraConfigValuable.(resource_gardener_shoot.InfrastructureConfigValue)

	allowedCidrs := []string{}
	if !data.AllowedCidrs.IsNull() && !data.AllowedCidrs.IsUnknown() {
		resp.Diagnostics.Append(data.AllowedCidrs.ElementsAs(ctx, &allowedCidrs, false)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	var hibernationSchedulesList []resource_gardener_shoot.HibernationSchedulesValue
	if !data.HibernationSchedules.IsNull() && !data.HibernationSchedules.IsUnknown() {
		resp.Diagnostics.Append(data.HibernationSchedules.ElementsAs(ctx, &hibernationSchedulesList, false)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	var maintenanceAutoUpdate resource_gardener_shoot.AutoUpdateValue
	hasAutoUpdate := !data.Maintenance.AutoUpdate.IsNull() && !data.Maintenance.AutoUpdate.IsUnknown()
	if hasAutoUpdate {
		maintenanceAutoUpdateValuable, diags := resource_gardener_shoot.AutoUpdateType{}.ValueFromObject(ctx, data.Maintenance.AutoUpdate)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		maintenanceAutoUpdate = maintenanceAutoUpdateValuable.(resource_gardener_shoot.AutoUpdateValue)
	}
	var maintenanceTimeWindow resource_gardener_shoot.TimeWindowValue
	hasTimeWindow := !data.Maintenance.TimeWindow.IsNull() && !data.Maintenance.TimeWindow.IsUnknown()
	if hasTimeWindow {
		maintenanceTimeWindowValuable, diags := resource_gardener_shoot.TimeWindowType{}.ValueFromObject(ctx, data.Maintenance.TimeWindow)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		maintenanceTimeWindow = maintenanceTimeWindowValuable.(resource_gardener_shoot.TimeWindowValue)
	}

	var hibernationSchedules []api.GardenerCreateShootHibernationSchedule
	for _, hs := range hibernationSchedulesList {
		hibernationSchedules = append(hibernationSchedules, api.GardenerCreateShootHibernationSchedule{
			Start: hs.Start.ValueString(),
			End:   hs.End.ValueString(),
		})
	}

	var hibernationSchedulesPtr *[]api.GardenerCreateShootHibernationSchedule
	if len(hibernationSchedules) > 0 {
		hibernationSchedulesPtr = &hibernationSchedules
	}

	var maintenancePtr *api.GardenerCreateShootMaintenance
	if hasAutoUpdate || hasTimeWindow {
		m := &api.GardenerCreateShootMaintenance{}
		if hasAutoUpdate {
			m.AutoUpdate = &api.GardenerCreateShootAutoUpdate{
				KubernetesVersion:   maintenanceAutoUpdate.KubernetesVersion.ValueBoolPointer(),
				MachineImageVersion: maintenanceAutoUpdate.MachineImageVersion.ValueBoolPointer(),
			}
		}
		if hasTimeWindow {
			m.TimeWindow = &api.GardenerTimeWindow{
				Begin: maintenanceTimeWindow.Begin.ValueString(),
				End:   maintenanceTimeWindow.End.ValueString(),
			}
		}
		maintenancePtr = m
	}

	// Networking (optional). `type` is settable only on create (immutable
	// thereafter); `cilium_provider_config` is settable on create and edit.
	var networkingPtr *api.GardenerCreateShootNetworking
	if !data.Networking.IsNull() && !data.Networking.IsUnknown() {
		n := &api.GardenerCreateShootNetworking{}
		if !data.Networking.NetworkingType.IsNull() && !data.Networking.NetworkingType.IsUnknown() {
			t := api.GardenerShootNetworkingType(data.Networking.NetworkingType.ValueString())
			n.Type = &t
		}
		if !data.Networking.CiliumProviderConfig.IsNull() && !data.Networking.CiliumProviderConfig.IsUnknown() {
			cpcValuable, d := resource_gardener_shoot.CiliumProviderConfigType{}.ValueFromObject(ctx, data.Networking.CiliumProviderConfig)
			resp.Diagnostics.Append(d...)
			if resp.Diagnostics.HasError() {
				return
			}
			cpc := cpcValuable.(resource_gardener_shoot.CiliumProviderConfigValue)
			cilium := &api.GardenerCreateShootCiliumProviderConfig{
				Debug:                       cpc.Debug.ValueBoolPointer(),
				EncryptionEnabled:           cpc.EncryptionEnabled.ValueBoolPointer(),
				EncryptionNodeToNodeEnabled: cpc.EncryptionNodeToNodeEnabled.ValueBoolPointer(),
				EncryptionStrictModeEnabled: cpc.EncryptionStrictModeEnabled.ValueBoolPointer(),
				HubbleEnabled:               cpc.HubbleEnabled.ValueBoolPointer(),
				PolicyAuditMode:             cpc.PolicyAuditMode.ValueBoolPointer(),
			}
			if !cpc.EncryptionMode.IsNull() && !cpc.EncryptionMode.IsUnknown() {
				em := api.GardenerShootEncryptionMode(cpc.EncryptionMode.ValueString())
				cilium.EncryptionMode = &em
			}
			if !cpc.Tunnel.IsNull() && !cpc.Tunnel.IsUnknown() {
				tn := api.GardenerShootTunnel(cpc.Tunnel.ValueString())
				cilium.Tunnel = &tn
			}
			n.CiliumProviderConfig = cilium
		}
		networkingPtr = n
	}

	reqBody := api.GardenerCreateShootShoot{
		AllowedCidrs:         &allowedCidrs,
		Name:                 data.Name.ValueString(),
		EnableHaControlPlane: data.EnableHaControlPlane.ValueBoolPointer(),
		KubernetesVersion:    data.KubernetesVersion.ValueString(),
		ShootProvider: api.GardenerCreateShootProvider{
			InfrastructureConfig: api.GardenerCreateShootInfrastructure{
				FloatingPoolName:   infraConfig.FloatingPoolName.ValueString(),
				NetworkId:          stringPtrOrNil(infraConfig.NetworkId),
				RouterId:           stringPtrOrNil(infraConfig.RouterId),
				WorkersNetworkCidr: stringPtrOrNil(infraConfig.WorkersNetworkCidr),
			},
			LoadBalancerProvider: data.ShootProvider.LoadBalancerProvider.ValueString(),
			Workers:              workers,
		},
		HibernationSchedules: hibernationSchedulesPtr,
		Maintenance:          maintenancePtr,
		Networking:           networkingPtr,

		AuthenticationConfigurationName: data.AuthenticationConfigurationName.ValueStringPointer(),
	}
	// A project must be prepared for Gardener before it can hold a shoot, and
	// the API cannot report whether it already is, so this runs on every
	// create. See ensureBootstrapped.
	resp.Diagnostics.Append(ensureBootstrapped(ctx, r.config, projectID)...)
	if resp.Diagnostics.HasError() {
		return
	}

	response, err := r.config.Client.GardenerCreateShoot(ctx, r.config.Cloud, r.config.Region, projectID, reqBody)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create Gardener cluster", err.Error())
		return
	}
	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read response body", err.Error())
		return
	}

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		resp.Diagnostics.AddError(fmt.Sprintf("API error %d", response.StatusCode), string(body))
		return
	}

	var shootCluster api.GardenerShootShoot
	if err := json.Unmarshal(body, &shootCluster); err != nil {
		resp.Diagnostics.AddError("Failed to unmarshal response", err.Error())
		return
	}

	setShootState(ctx, r.config, projectID, &shootCluster, &data, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	// The cluster now exists remotely. Persist state before waiting for
	// reconciliation so that a reconcile failure or timeout leaves a tracked
	// (tainted) resource that `terraform destroy`/re-apply can clean up,
	// instead of an orphaned cluster missing from state.
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(WaitForShootReconcile(ctx, r.config.Client, r.config.Cloud, r.config.Region, projectID, data.Name.ValueString(), false)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Refresh state from API so it reflects the applied changes (e.g. hibernation, computed fields)
	setShootState(ctx, r.config, projectID, nil, &data, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (r *GardenerShootResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	if !require(r.config, &resp.Diagnostics, false) {
		return
	}

	var data shootModel

	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// State written before project_id existed carries none; the fallback fills
	// it from the provider, and writing it back is a silent state upgrade
	// because the attribute is Computed.
	projectID, ok := r.shootProject(data.ProjectID, &resp.Diagnostics)
	if !ok {
		return
	}
	data.ProjectID = types.StringValue(projectID)

	cluster, found, err := fetchShoot(ctx, r.config, projectID, data.Name.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to get Gardener cluster", err.Error())
		return
	}
	if !found {
		// Deleted outside Terraform (console, kubeconfig expiry, ...). Drop it from
		// state so a later plan recreates it instead of failing on every refresh.
		resp.State.RemoveResource(ctx)
		return
	}

	setShootState(ctx, r.config, projectID, cluster, &data, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
}

func (r *GardenerShootResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	if !require(r.config, &resp.Diagnostics, false) {
		return
	}

	var data shootModel
	var state shootModel

	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// From state, not the plan: project_id forces replacement, so an update
	// always acts on the project the cluster was created in.
	projectID, ok := r.shootProject(state.ProjectID, &resp.Diagnostics)
	if !ok {
		return
	}
	data.ProjectID = types.StringValue(projectID)

	allowedCidrs := []string{}
	if !data.AllowedCidrs.IsNull() && !data.AllowedCidrs.IsUnknown() {
		resp.Diagnostics.Append(data.AllowedCidrs.ElementsAs(ctx, &allowedCidrs, false)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	var hibernationSchedulesList []resource_gardener_shoot.HibernationSchedulesValue
	if !data.HibernationSchedules.IsNull() && !data.HibernationSchedules.IsUnknown() {
		resp.Diagnostics.Append(data.HibernationSchedules.ElementsAs(ctx, &hibernationSchedulesList, false)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	var maintenanceAutoUpdate resource_gardener_shoot.AutoUpdateValue
	hasAutoUpdate := !data.Maintenance.AutoUpdate.IsNull() && !data.Maintenance.AutoUpdate.IsUnknown()
	if hasAutoUpdate {
		maintenanceAutoUpdateValuable, diags := resource_gardener_shoot.AutoUpdateType{}.ValueFromObject(ctx, data.Maintenance.AutoUpdate)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		maintenanceAutoUpdate = maintenanceAutoUpdateValuable.(resource_gardener_shoot.AutoUpdateValue)
	}

	var maintenanceTimeWindow resource_gardener_shoot.TimeWindowValue
	hasTimeWindow := !data.Maintenance.TimeWindow.IsNull() && !data.Maintenance.TimeWindow.IsUnknown()
	if hasTimeWindow {
		maintenanceTimeWindowValuable, diags := resource_gardener_shoot.TimeWindowType{}.ValueFromObject(ctx, data.Maintenance.TimeWindow)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		maintenanceTimeWindow = maintenanceTimeWindowValuable.(resource_gardener_shoot.TimeWindowValue)
	}

	// The edit maintenance fields are now optional pointers (matching create), so
	// mirror Create: include only the sub-blocks the user set and omit absent ones,
	// which the PATCH leaves untouched. Fixes the silent reset (#9) without a
	// state read-back workaround.
	var maintenancePtr *api.GardenerEditShootMaintenance
	if hasAutoUpdate || hasTimeWindow {
		m := &api.GardenerEditShootMaintenance{}
		if hasAutoUpdate {
			m.AutoUpdate = &api.GardenerEditShootAutoUpdate{
				KubernetesVersion:   maintenanceAutoUpdate.KubernetesVersion.ValueBoolPointer(),
				MachineImageVersion: maintenanceAutoUpdate.MachineImageVersion.ValueBoolPointer(),
			}
		}
		if hasTimeWindow {
			m.TimeWindow = &api.GardenerTimeWindow{
				Begin: maintenanceTimeWindow.Begin.ValueString(),
				End:   maintenanceTimeWindow.End.ValueString(),
			}
		}
		maintenancePtr = m
	}

	var hibernationSchedules []api.GardenerEditShootHibernationSchedule
	for _, hs := range hibernationSchedulesList {
		hibernationSchedules = append(hibernationSchedules, api.GardenerEditShootHibernationSchedule{
			Start: hs.Start.ValueStringPointer(),
			End:   hs.End.ValueStringPointer(),
		})
	}

	var hibernationSchedulesPtr *[]api.GardenerEditShootHibernationSchedule
	if len(hibernationSchedules) > 0 {
		hibernationSchedulesPtr = &hibernationSchedules
	}

	// API WORKAROUND: only send enable_ha_control_plane when it actually changes.
	// The API returns 409 if asked to enable HA on a shoot where it is already enabled, and
	// disabling HA is handled as a replacement in ModifyPlan — so re-sending the
	// unchanged value on an in-place update would always fail once HA is on.
	var enableHaControlPlane *bool
	if !data.EnableHaControlPlane.Equal(state.EnableHaControlPlane) {
		enableHaControlPlane = data.EnableHaControlPlane.ValueBoolPointer()
	}

	// Networking: only cilium_provider_config is editable (type is immutable and
	// handled via RequiresReplace in ModifyPlan). Omit when unset.
	var networkingPtr *api.GardenerEditShootNetworking
	if !data.Networking.IsNull() && !data.Networking.IsUnknown() &&
		!data.Networking.CiliumProviderConfig.IsNull() && !data.Networking.CiliumProviderConfig.IsUnknown() {
		cpcValuable, d := resource_gardener_shoot.CiliumProviderConfigType{}.ValueFromObject(ctx, data.Networking.CiliumProviderConfig)
		resp.Diagnostics.Append(d...)
		if resp.Diagnostics.HasError() {
			return
		}
		cpc := cpcValuable.(resource_gardener_shoot.CiliumProviderConfigValue)
		cilium := &api.GardenerEditShootCiliumProviderConfig{
			Debug:                       cpc.Debug.ValueBoolPointer(),
			EncryptionEnabled:           cpc.EncryptionEnabled.ValueBoolPointer(),
			EncryptionNodeToNodeEnabled: cpc.EncryptionNodeToNodeEnabled.ValueBoolPointer(),
			EncryptionStrictModeEnabled: cpc.EncryptionStrictModeEnabled.ValueBoolPointer(),
			HubbleEnabled:               cpc.HubbleEnabled.ValueBoolPointer(),
			PolicyAuditMode:             cpc.PolicyAuditMode.ValueBoolPointer(),
		}
		if !cpc.EncryptionMode.IsNull() && !cpc.EncryptionMode.IsUnknown() {
			em := api.GardenerShootEncryptionMode(cpc.EncryptionMode.ValueString())
			cilium.EncryptionMode = &em
		}
		if !cpc.Tunnel.IsNull() && !cpc.Tunnel.IsUnknown() {
			tn := api.GardenerShootTunnel(cpc.Tunnel.ValueString())
			cilium.Tunnel = &tn
		}
		networkingPtr = &api.GardenerEditShootNetworking{CiliumProviderConfig: cilium}
	}

	reqBody := api.GardenerEditShootJSONRequestBody{
		AllowedCidrs:         &allowedCidrs,
		EnableHaControlPlane: enableHaControlPlane,
		HibernationSchedules: hibernationSchedulesPtr,
		Kubernetes:           data.KubernetesVersion.ValueStringPointer(),
		Maintenance:          maintenancePtr,
		Networking:           networkingPtr,
	}

	// The authentication configuration is sent only when it changes: left out,
	// the API keeps the current one. Removing it needs an explicit null.
	detachAuthentication := false
	if !data.AuthenticationConfigurationName.Equal(state.AuthenticationConfigurationName) {
		if data.AuthenticationConfigurationName.IsNull() {
			detachAuthentication = true
		} else {
			reqBody.AuthenticationConfigurationName = data.AuthenticationConfigurationName.ValueStringPointer()
		}
	}
	editBody, err := editShootRequestBody(reqBody, detachAuthentication)
	if err != nil {
		resp.Diagnostics.AddError("Failed to build the cluster update request", err.Error())
		return
	}
	response, err := r.config.Client.GardenerEditShootWithBody(ctx, r.config.Cloud, r.config.Region, projectID, data.Name.ValueString(), "application/json", bytes.NewReader(editBody))
	if err != nil {
		resp.Diagnostics.AddError("Failed to update Gardener cluster", err.Error())
		return
	}
	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read response body", err.Error())
		return
	}

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		resp.Diagnostics.AddError(fmt.Sprintf("API error %d", response.StatusCode), string(body))
		return
	}

	// The shoot edit above and the worker operations below all mutate the cluster
	// remotely. Refresh from the API and persist state on every exit path (success
	// or failure) so a mid-sequence error doesn't leave Terraform state out of sync
	// with the changes already applied.
	defer func() {
		var refreshDiags diag.Diagnostics
		setShootState(ctx, r.config, projectID, nil, &data, &refreshDiags)
		if refreshDiags.HasError() {
			// Couldn't read the cluster back; leave existing state untouched rather
			// than overwrite it with unverified values.
			resp.Diagnostics.Append(refreshDiags...)
			return
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
	}()

	resp.Diagnostics.Append(WaitForShootReconcile(ctx, r.config.Client, r.config.Cloud, r.config.Region, projectID, data.Name.ValueString(), false)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Reconcile worker groups after the shoot-level update. A worker group is
	// identified by its (immutable) name, so match plan↔state by name: update
	// changed groups, delete groups removed from config, create new ones. Matching
	// by name (not list position) keeps the right group targeted when groups are
	// reordered or one is removed from the middle.

	var workersListPlan []resource_gardener_shoot.WorkersValue
	resp.Diagnostics.Append(data.ShootProvider.Workers.ElementsAs(ctx, &workersListPlan, false)...)
	if resp.Diagnostics.HasError() {
		return
	}

	var workersListState []resource_gardener_shoot.WorkersValue
	if !state.ShootProvider.Workers.IsNull() && !state.ShootProvider.Workers.IsUnknown() {
		resp.Diagnostics.Append(state.ShootProvider.Workers.ElementsAs(ctx, &workersListState, false)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	stateWorkersByName := WorkersListToMap(workersListState)
	planWorkerNames := make(map[string]struct{}, len(workersListPlan))
	for _, w := range workersListPlan {
		planWorkerNames[w.Name.ValueString()] = struct{}{}
	}

	// 1. Update worker groups present in both plan and state that have changed.
	for _, planWorker := range workersListPlan {
		name := planWorker.Name.ValueString()
		stateWorker, exists := stateWorkersByName[name]
		if !exists || planWorker.Equal(stateWorker) {
			continue
		}
		updateBody, ok := workerToEditWorker(ctx, planWorker, &resp.Diagnostics)
		if !ok {
			return
		}
		bodyBytes, err := workerUpdateBodyWithExplicitEmptyArrays(updateBody)
		if err != nil {
			resp.Diagnostics.AddError("Failed to build worker update request", err.Error())
			return
		}
		updateResp, err := r.config.Client.GardenerUpdateWorkerWithBody(ctx, r.config.Cloud, r.config.Region, projectID, data.Name.ValueString(), name, "application/json", bytes.NewReader(bodyBytes))
		if err != nil {
			resp.Diagnostics.AddError("Failed to update worker group", fmt.Sprintf("worker %q: %s", name, err.Error()))
			return
		}
		if updateResp.StatusCode < 200 || updateResp.StatusCode >= 300 {
			body, _ := io.ReadAll(updateResp.Body)
			updateResp.Body.Close()
			resp.Diagnostics.AddError("Failed to update worker group", fmt.Sprintf("worker %q: HTTP %d: %s", name, updateResp.StatusCode, string(body)))
			return
		}
		updateResp.Body.Close()
		resp.Diagnostics.Append(WaitForShootReconcile(ctx, r.config.Client, r.config.Cloud, r.config.Region, projectID, data.Name.ValueString(), false)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	// 2. Delete worker groups present in state but no longer in the plan.
	for _, stateWorker := range workersListState {
		name := stateWorker.Name.ValueString()
		if _, kept := planWorkerNames[name]; kept {
			continue
		}
		delResp, err := r.config.Client.GardenerDeleteWorker(ctx, r.config.Cloud, r.config.Region, projectID, data.Name.ValueString(), name)
		if err != nil {
			resp.Diagnostics.AddError("Failed to delete worker group", fmt.Sprintf("worker %q: %s", name, err.Error()))
			return
		}
		if delResp.StatusCode < 200 || delResp.StatusCode >= 300 {
			body, _ := io.ReadAll(delResp.Body)
			delResp.Body.Close()
			resp.Diagnostics.AddError("Failed to delete worker group", fmt.Sprintf("worker %q: HTTP %d: %s", name, delResp.StatusCode, string(body)))
			return
		}
		delResp.Body.Close()
		resp.Diagnostics.Append(WaitForShootReconcile(ctx, r.config.Client, r.config.Cloud, r.config.Region, projectID, data.Name.ValueString(), false)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	// 3. Create worker groups present in the plan but not yet in state.
	for _, planWorker := range workersListPlan {
		name := planWorker.Name.ValueString()
		if _, exists := stateWorkersByName[name]; exists {
			continue
		}
		createBody, ok := workerToCreateWorker(ctx, planWorker, &resp.Diagnostics)
		if !ok {
			return
		}
		createResp, err := r.config.Client.GardenerCreateWorker(ctx, r.config.Cloud, r.config.Region, projectID, data.Name.ValueString(), createBody)
		if err != nil {
			resp.Diagnostics.AddError("Failed to create worker group", fmt.Sprintf("worker %q: %s", name, err.Error()))
			return
		}
		if createResp.StatusCode < 200 || createResp.StatusCode >= 300 {
			body, _ := io.ReadAll(createResp.Body)
			createResp.Body.Close()
			resp.Diagnostics.AddError("Failed to create worker group", fmt.Sprintf("worker %q: HTTP %d: %s", name, createResp.StatusCode, string(body)))
			return
		}
		createResp.Body.Close()
		resp.Diagnostics.Append(WaitForShootReconcile(ctx, r.config.Client, r.config.Cloud, r.config.Region, projectID, data.Name.ValueString(), false)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	resp.Diagnostics.Append(WaitForShootReconcile(ctx, r.config.Client, r.config.Cloud, r.config.Region, projectID, data.Name.ValueString(), false)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// State is refreshed from the API and persisted by the deferred refresh above
	// (covering both this success path and every early-return error path).
}

func (r *GardenerShootResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !require(r.config, &resp.Diagnostics, false) {
		return
	}

	projectID, shootName, err := parseShootImportID(req.ID)
	if err != nil {
		resp.Diagnostics.AddError("Unexpected Import Identifier", capitalizeFirst(err.Error())+".")
		return
	}

	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), shootName)...)
	// Left unset for the bare-name form, so Read fills it from the provider.
	if projectID != "" {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("project_id"), projectID)...)
	}
}

func (r *GardenerShootResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	if !require(r.config, &resp.Diagnostics, false) {
		return
	}

	var data shootModel

	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	projectID, ok := r.shootProject(data.ProjectID, &resp.Diagnostics)
	if !ok {
		return
	}

	response, err := r.config.Client.GardenerDeleteShoot(ctx, r.config.Cloud, r.config.Region, projectID, data.Name.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to delete Gardener cluster", err.Error())
		return
	}
	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read response body", err.Error())
		return
	}

	if response.StatusCode == http.StatusNotFound {
		// Already gone (e.g. deleted out of band) — the delete goal is satisfied,
		// nothing left to wait for.
		return
	}

	if response.StatusCode == http.StatusConflict {
		// A shoot that is already being deleted answers a repeated DELETE with
		// 409 "Shoot is already marked for deletion": a destroy retried after an
		// interrupted one, or Crossplane retrying a delete. The delete goal is
		// already in progress, so wait for it like any other delete.
		gone, deleting := r.shootDeletionInProgress(ctx, projectID, data.Name.ValueString(), body)
		if gone {
			return
		}
		if !deleting {
			resp.Diagnostics.AddError(fmt.Sprintf("API error %d", response.StatusCode), string(body))
			return
		}
	} else if response.StatusCode < 200 || response.StatusCode >= 300 {
		resp.Diagnostics.AddError(fmt.Sprintf("API error %d", response.StatusCode), string(body))
		return
	}

	resp.Diagnostics.Append(WaitForShootReconcile(ctx, r.config.Client, r.config.Cloud, r.config.Region, projectID, data.Name.ValueString(), true)...)
	if resp.Diagnostics.HasError() {
		return
	}
}

// shootDeletionInProgress tells, after a DELETE answered 409, whether the shoot
// is already gone or already being deleted. The API exposes no deletion
// timestamp, so the shoot's state is read first: a 404, or a last operation of
// type Delete. Right after a DELETE the last operation can still be the
// previous one, so the 409's own message ("already marked for deletion") is
// the fallback.
func (r *GardenerShootResource) shootDeletionInProgress(ctx context.Context, projectID, shootName string, conflictBody []byte) (gone, deleting bool) {
	shoot, err := r.config.Client.GardenerGetShootWithResponse(ctx, r.config.Cloud, r.config.Region, projectID, shootName)
	if err == nil && shoot != nil {
		if shoot.StatusCode() == http.StatusNotFound {
			return true, false
		}
		if shoot.JSON200 != nil && shoot.JSON200.LastOperation != nil && shoot.JSON200.LastOperation.Type == api.Delete {
			return false, true
		}
	}
	return false, strings.Contains(strings.ToLower(string(conflictBody)), "marked for deletion")
}

// ValidateConfig rejects invalid networking combinations at plan time, before any
// apply. Without this, setting cilium_provider_config alongside a non-Cilium type
// is only caught by the API (HTTP 409) during apply — and on a type change that
// means the cluster is destroyed before the failed recreate.
func (r *GardenerShootResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var data shootModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if data.Networking.IsNull() || data.Networking.IsUnknown() {
		return
	}

	// cilium_provider_config only applies to the Cilium CNI. Reject it for any other
	// type rather than letting the API fail the apply.
	ciliumSet := !data.Networking.CiliumProviderConfig.IsNull() && !data.Networking.CiliumProviderConfig.IsUnknown()
	typeKnown := !data.Networking.NetworkingType.IsNull() && !data.Networking.NetworkingType.IsUnknown()
	if ciliumSet && typeKnown && data.Networking.NetworkingType.ValueString() != "cilium" {
		resp.Diagnostics.AddAttributeError(
			path.Root("networking").AtName("cilium_provider_config"),
			"Invalid networking configuration",
			fmt.Sprintf("cilium_provider_config can only be set when networking.type is \"cilium\", but type is %q. "+
				"Remove the cilium_provider_config block or set networking.type = \"cilium\".",
				data.Networking.NetworkingType.ValueString()),
		)
	}
}

func (r *GardenerShootResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !require(r.config, &resp.Diagnostics, false) {
		return
	}

	// Destroy: plan is null, nothing to modify
	if req.Plan.Raw.IsNull() {
		return
	}

	var plan shootModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	var state shootModel

	// `replacing` is decided up front so the computed-field pinning below can leave
	// fields unknown on a replace. A replace destroys and recreates the cluster, so
	// pinning read-only / auto-assigned values from the OLD cluster (networking
	// `nodes`, an auto-created `network_id`/`router_id`, `workers_network_cidr`, a
	// Gardener-randomized maintenance window, ...) would mismatch the fresh cluster
	// and trip "Provider produced inconsistent result after apply".
	replacing := false

	// shoot_provider, or a block inside it, can be unknown at plan time (built
	// from a value known only after apply) or null (Crossplane/Upjet calls
	// PlanResourceChange without Terraform core's required-attribute check).
	// The parent is checked first: when shoot_provider is unknown or null, the
	// generated value's nested fields are zero values that report null, so they
	// alone cannot tell an unknown parent from a null one.
	spUnknown := plan.ShootProvider.IsUnknown()
	spNull := plan.ShootProvider.IsNull()
	spKnown := !spUnknown && !spNull
	infraKnown := spKnown &&
		!plan.ShootProvider.InfrastructureConfig.IsNull() && !plan.ShootProvider.InfrastructureConfig.IsUnknown()
	workersKnown := spKnown &&
		!plan.ShootProvider.Workers.IsNull() && !plan.ShootProvider.Workers.IsUnknown()

	// Plan-side InfrastructureConfig — needed both for the immutable-field replace
	// decision here and for the network_id/router_id/workers_network_cidr pinning
	// further down. Read only when known; it stays null (and unused) otherwise.
	infraConfigPlan := resource_gardener_shoot.NewInfrastructureConfigValueNull()
	if infraKnown {
		infraConfigValuable, diags := resource_gardener_shoot.InfrastructureConfigType{}.ValueFromObject(ctx, plan.ShootProvider.InfrastructureConfig)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		infraConfigPlan = infraConfigValuable.(resource_gardener_shoot.InfrastructureConfigValue)
	}
	infraConfigState := resource_gardener_shoot.NewInfrastructureConfigValueNull()

	// Consistent wording for every change that forces a destroy + recreate.
	const recreateTitle = "Cluster will be recreated"
	const recreateConsequence = "Terraform will destroy and recreate the entire Gardener cluster — " +
		"all worker nodes, workloads, and data will be lost. Make sure this downtime is acceptable before applying."

	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if resp.Diagnostics.HasError() {
			return
		}

		if !state.ShootProvider.IsNull() && !state.ShootProvider.IsUnknown() &&
			!state.ShootProvider.InfrastructureConfig.IsNull() && !state.ShootProvider.InfrastructureConfig.IsUnknown() {
			infraConfigValuable, diags := resource_gardener_shoot.InfrastructureConfigType{}.ValueFromObject(ctx, state.ShootProvider.InfrastructureConfig)
			resp.Diagnostics.Append(diags...)
			if resp.Diagnostics.HasError() {
				return
			}
			infraConfigState = infraConfigValuable.(resource_gardener_shoot.InfrastructureConfigValue)
		}

		// UPDATE: Name change requires replacement
		if !plan.Name.Equal(state.Name) {
			resp.RequiresReplace = append(resp.RequiresReplace, path.Root("name"))
			replacing = true
			resp.Diagnostics.AddWarning(recreateTitle, "Changing the cluster name cannot be applied in place. "+recreateConsequence)
		}

		if state.EnableHaControlPlane.Equal(types.BoolValue(true)) && plan.EnableHaControlPlane.Equal(types.BoolValue(false)) {
			resp.RequiresReplace = append(resp.RequiresReplace, path.Root("enable_ha_control_plane"))
			replacing = true
			resp.Diagnostics.AddWarning(recreateTitle, "Disabling control-plane high-availability cannot be applied in place. "+recreateConsequence)
		}

		// networking.type is immutable on edit: a change forces a recreate.
		if !plan.Networking.IsNull() && !plan.Networking.IsUnknown() &&
			!plan.Networking.NetworkingType.IsUnknown() && !plan.Networking.NetworkingType.IsNull() &&
			!state.Networking.IsNull() && !state.Networking.IsUnknown() &&
			!state.Networking.NetworkingType.IsUnknown() &&
			!plan.Networking.NetworkingType.Equal(state.Networking.NetworkingType) {
			resp.RequiresReplace = append(resp.RequiresReplace, path.Root("networking").AtName("type"))
			replacing = true
			resp.Diagnostics.AddWarning(
				recreateTitle,
				fmt.Sprintf("Changing networking.type (%s → %s) cannot be applied in place. ",
					state.Networking.NetworkingType.ValueString(), plan.Networking.NetworkingType.ValueString())+recreateConsequence,
			)
		}

		// shoot_provider infrastructure and load-balancer settings are fixed at
		// cluster creation: the Cleura edit API accepts no shoot_provider fields, so
		// an in-place change would silently no-op and trip "inconsistent result
		// after apply". Force a replace instead (mirroring name / HA above).
		//
		// A value not yet known counts as changed, as the framework's own
		// RequiresReplace treats it. A null shoot_provider (only reachable when
		// core validation is skipped) gives nothing to compare, so skip it; a null
		// infrastructure_config likewise skips floating_pool_name.
		var immutableChanged []string
		if !spNull {
			// unknown when the whole shoot_provider or its infrastructure_config is
			floatingPoolPlan := basetypes.NewStringUnknown()
			compareFloatingPool := true
			if infraKnown {
				floatingPoolPlan = infraConfigPlan.FloatingPoolName
			} else if !spUnknown && plan.ShootProvider.InfrastructureConfig.IsNull() {
				compareFloatingPool = false
			}
			if compareFloatingPool && !floatingPoolPlan.Equal(infraConfigState.FloatingPoolName) {
				resp.RequiresReplace = append(resp.RequiresReplace, path.Root("shoot_provider").AtName("infrastructure_config").AtName("floating_pool_name"))
				immutableChanged = append(immutableChanged, "floating_pool_name")
			}

			loadBalancerPlan := basetypes.NewStringUnknown()
			if spKnown {
				loadBalancerPlan = plan.ShootProvider.LoadBalancerProvider
			}
			if !loadBalancerPlan.Equal(state.ShootProvider.LoadBalancerProvider) {
				resp.RequiresReplace = append(resp.RequiresReplace, path.Root("shoot_provider").AtName("load_balancer_provider"))
				immutableChanged = append(immutableChanged, "load_balancer_provider")
			}
		}
		// network_id / router_id / workers_network_cidr are Optional+Computed: only
		// an explicit, different known value is a real change (an omitted field is
		// pinned from state below, so ignore those to avoid a perpetual replace).
		for _, f := range []struct {
			plan, state basetypes.StringValue
			name        string
		}{
			{infraConfigPlan.NetworkId, infraConfigState.NetworkId, "network_id"},
			{infraConfigPlan.RouterId, infraConfigState.RouterId, "router_id"},
			{infraConfigPlan.WorkersNetworkCidr, infraConfigState.WorkersNetworkCidr, "workers_network_cidr"},
		} {
			if !f.plan.IsUnknown() && !f.plan.IsNull() && !f.plan.Equal(f.state) {
				resp.RequiresReplace = append(resp.RequiresReplace, path.Root("shoot_provider").AtName("infrastructure_config").AtName(f.name))
				immutableChanged = append(immutableChanged, f.name)
			}
		}
		if len(immutableChanged) > 0 {
			replacing = true
			resp.Diagnostics.AddWarning(
				recreateTitle,
				fmt.Sprintf("Changing %s cannot be applied in place. ",
					strings.Join(immutableChanged, ", "))+recreateConsequence,
			)
		}
	}

	// ----- Pin computed fields. On a replace, skip the pin and leave them unknown
	// so the recreated cluster's fresh values are accepted (see `replacing` above). -----

	// Handle CloudProfileName: Computed-only — copy from state to avoid perpetual drift.
	if plan.CloudProfileName.IsUnknown() || plan.CloudProfileName.IsNull() {
		if !req.State.Raw.IsNull() && !replacing && !state.CloudProfileName.IsUnknown() {
			plan.CloudProfileName = state.CloudProfileName
		}
	}

	// Handle EnableHaControlPlane: Optional+Computed without schema default
	if plan.EnableHaControlPlane.IsUnknown() || plan.EnableHaControlPlane.IsNull() {
		if req.State.Raw.IsNull() || replacing {
			// CREATE / REPLACE: leave unknown so the (re)created cluster sets it
			plan.EnableHaControlPlane = basetypes.NewBoolUnknown()
		} else if !state.EnableHaControlPlane.IsUnknown() {
			// UPDATE: UseStateForUnknown - copy from state to avoid "known after apply"
			plan.EnableHaControlPlane = state.EnableHaControlPlane
		}
	}

	// Handle Maintenance: Optional+Computed without schema default
	if plan.Maintenance.IsUnknown() || plan.Maintenance.IsNull() {
		if req.State.Raw.IsNull() || replacing {
			// CREATE / REPLACE: leave unknown (Gardener may assign a window)
			plan.Maintenance = resource_gardener_shoot.NewMaintenanceValueUnknown()
		} else if !state.Maintenance.IsUnknown() {
			// UPDATE: UseStateForUnknown - copy from state to avoid "known after apply"
			plan.Maintenance = state.Maintenance
		}
	}

	// Handle HibernationSchedules: Optional+Computed without schema default
	if plan.HibernationSchedules.IsUnknown() || plan.HibernationSchedules.IsNull() {
		if req.State.Raw.IsNull() || replacing {
			// CREATE / REPLACE: leave unknown so the API's hibernation shape (null vs.
			// an empty-schedules object) is accepted either way — matches the other
			// computed fields and avoids an empty-list-vs-null inconsistent result.
			plan.HibernationSchedules = basetypes.NewListUnknown(resource_gardener_shoot.NewHibernationSchedulesValueNull().Type(ctx))
		} else if !state.HibernationSchedules.IsUnknown() {
			// UPDATE: UseStateForUnknown - copy from state to avoid "known after apply"
			plan.HibernationSchedules = state.HibernationSchedules
		}
	}

	// Handle AllowedCidrs: Optional+Computed without schema default
	if plan.AllowedCidrs.IsUnknown() || plan.AllowedCidrs.IsNull() {
		if req.State.Raw.IsNull() || replacing {
			// CREATE / REPLACE: leave unknown so the (re)created cluster sets it
			plan.AllowedCidrs = basetypes.NewListUnknown(types.StringType)
		} else if !state.AllowedCidrs.IsUnknown() {
			// UPDATE: UseStateForUnknown - copy from state to avoid "known after apply"
			plan.AllowedCidrs = state.AllowedCidrs
		}
	}

	// Handle Networking: Optional+Computed. `nodes` is read-only and `type` is
	// immutable on edit (a change forces replace, decided above). Pin the computed
	// parts on an in-place edit to avoid "known after apply" churn, but on a replace
	// leave them unknown so the recreated cluster's fresh values match the plan.
	if plan.Networking.IsUnknown() || plan.Networking.IsNull() {
		if req.State.Raw.IsNull() || replacing || state.Networking.IsUnknown() || state.Networking.IsNull() {
			plan.Networking = resource_gardener_shoot.NewNetworkingValueUnknown()
		} else {
			plan.Networking = state.Networking
		}
	} else if !req.State.Raw.IsNull() && !state.Networking.IsUnknown() && !state.Networking.IsNull() {
		// networking block is set on update. Start from the plan (keeps the user's
		// configured `type` and `cilium_provider_config`, which Create reads back).
		pinned := plan.Networking
		if replacing {
			// recreate: `nodes` is regenerated and an omitted cilium block must not
			// inherit the old cluster's config (it would mismatch the new one), so
			// leave both unknown for the fresh cluster to populate.
			pinned.Nodes = basetypes.NewStringUnknown()
			if plan.Networking.CiliumProviderConfig.IsUnknown() || plan.Networking.CiliumProviderConfig.IsNull() {
				pinned.CiliumProviderConfig = basetypes.NewObjectUnknown(resource_gardener_shoot.CiliumProviderConfigValue{}.AttributeTypes(ctx))
			}
		} else {
			// in-place edit: keep read-only `nodes` and any omitted type/cilium.
			pinned.Nodes = state.Networking.Nodes
			if plan.Networking.NetworkingType.IsUnknown() {
				pinned.NetworkingType = state.Networking.NetworkingType
			}
			if plan.Networking.CiliumProviderConfig.IsUnknown() {
				pinned.CiliumProviderConfig = state.Networking.CiliumProviderConfig
			}
		}
		plan.Networking = pinned
	}

	// network_id / router_id / workers_network_cidr are pinned only when
	// infrastructure_config is known; an unknown or null block is left as planned.
	if infraKnown {
		// Handle NetworkId: Optional+Computed without schema default
		if infraConfigPlan.NetworkId.IsUnknown() || infraConfigPlan.NetworkId.IsNull() {
			if req.State.Raw.IsNull() || replacing {
				// CREATE / REPLACE: leave unknown so the (re)created network's id is read back
				infraConfigPlan.NetworkId = basetypes.NewStringUnknown()
			} else if !infraConfigState.NetworkId.IsUnknown() {
				infraConfigPlan.NetworkId = infraConfigState.NetworkId
			}
		}

		// Handle RouterId: Optional+Computed without schema default
		if infraConfigPlan.RouterId.IsUnknown() || infraConfigPlan.RouterId.IsNull() {
			if req.State.Raw.IsNull() || replacing {
				// CREATE / REPLACE: leave unknown so the (re)created router's id is read back
				infraConfigPlan.RouterId = basetypes.NewStringUnknown()
			} else if !infraConfigState.RouterId.IsUnknown() {
				infraConfigPlan.RouterId = infraConfigState.RouterId
			}
		}

		// Handle WorkersNetworkCidr: Optional+Computed without schema default
		if infraConfigPlan.WorkersNetworkCidr.IsUnknown() || infraConfigPlan.WorkersNetworkCidr.IsNull() {
			if req.State.Raw.IsNull() || replacing {
				// CREATE / REPLACE: leave unknown so the (re)created cidr is read back
				infraConfigPlan.WorkersNetworkCidr = basetypes.NewStringUnknown()
			} else if !infraConfigState.WorkersNetworkCidr.IsUnknown() {
				infraConfigPlan.WorkersNetworkCidr = infraConfigState.WorkersNetworkCidr
			}
		}

		// Convert the potentially updated InfrastructureConfig back into basetypes.ObjectValue, and update the plan
		infraConfigObject, diags := infraConfigPlan.ToObjectValue(ctx)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		plan.ShootProvider.InfrastructureConfig = infraConfigObject
	}

	// Workers are pinned only when the list is known; an unknown or null list
	// is left as planned.
	if workersKnown {
		// Handle Workers: Optional+Computed without schema default
		var workersListPlan []resource_gardener_shoot.WorkersValue
		resp.Diagnostics.Append(plan.ShootProvider.Workers.ElementsAs(ctx, &workersListPlan, false)...)
		if resp.Diagnostics.HasError() {
			return
		}

		var workersListState []resource_gardener_shoot.WorkersValue
		if !state.ShootProvider.Workers.IsNull() && !state.ShootProvider.Workers.IsUnknown() {
			resp.Diagnostics.Append(state.ShootProvider.Workers.ElementsAs(ctx, &workersListState, false)...)
			if resp.Diagnostics.HasError() {
				return
			}
		}

		if !req.State.Raw.IsNull() && len(workersListPlan) != len(workersListState) {
			resp.Diagnostics.AddWarning(
				"Changing number of worker groups",
				"Adding or removing worker groups may cause temporary downtime or over-provisioning. Consider keeping the same number of groups and updating config in place.",
			)
		}

		workersMapState := WorkersListToMap(workersListState)

		for i, workerPlan := range workersListPlan {
			// A known list can hold an unknown element (workers = [local.obj]); leave it as planned.
			if workerPlan.IsUnknown() || workerPlan.IsNull() {
				continue
			}
			workerState, exists := workersMapState[workerPlan.Name.ValueString()]

			if workerPlan.Maximum.IsUnknown() || workerPlan.Maximum.IsNull() {
				if req.State.Raw.IsNull() || replacing {
					workersListPlan[i].Maximum = basetypes.NewInt64Unknown()
				} else if exists && !workerState.Maximum.IsUnknown() {
					workersListPlan[i].Maximum = workerState.Maximum
				}
			}

			if workerPlan.Minimum.IsUnknown() || workerPlan.Minimum.IsNull() {
				if req.State.Raw.IsNull() || replacing {
					workersListPlan[i].Minimum = basetypes.NewInt64Unknown()
				} else if exists && !workerState.Minimum.IsUnknown() {
					workersListPlan[i].Minimum = workerState.Minimum
				}
			}

			if workerPlan.MaxSurge.IsUnknown() || workerPlan.MaxSurge.IsNull() {
				if req.State.Raw.IsNull() || replacing {
					workersListPlan[i].MaxSurge = basetypes.NewInt64Unknown()
				} else if exists && !workerState.MaxSurge.IsUnknown() {
					workersListPlan[i].MaxSurge = workerState.MaxSurge
				}
			}

			if workerPlan.Taints.IsUnknown() || workerPlan.Taints.IsNull() {
				// Not managed by Terraform: send empty array to remove server-side values
				emptyTaints, d := basetypes.NewListValueFrom(ctx, resource_gardener_shoot.TaintsValue{}.Type(ctx), []resource_gardener_shoot.TaintsValue{})
				resp.Diagnostics.Append(d...)
				if !resp.Diagnostics.HasError() {
					workersListPlan[i].Taints = emptyTaints
				}
			}

			if workerPlan.Zones.IsUnknown() || workerPlan.Zones.IsNull() {
				if req.State.Raw.IsNull() || replacing {
					workersListPlan[i].Zones = basetypes.NewListUnknown(basetypes.StringType{})
				} else if exists && !workerState.Zones.IsUnknown() {
					workersListPlan[i].Zones = workerState.Zones
				}
			}

			if workerPlan.Annotations.IsUnknown() || workerPlan.Annotations.IsNull() {
				// Not managed by Terraform: send empty array to remove server-side values
				emptyAnnotations, d := basetypes.NewListValueFrom(ctx, resource_gardener_shoot.AnnotationsValue{}.Type(ctx), []resource_gardener_shoot.AnnotationsValue{})
				resp.Diagnostics.Append(d...)
				if !resp.Diagnostics.HasError() {
					workersListPlan[i].Annotations = emptyAnnotations
				}
			}

			if workerPlan.Labels.IsUnknown() || workerPlan.Labels.IsNull() {
				// Not managed by Terraform: send empty array to remove server-side values
				emptyLabels, d := basetypes.NewListValueFrom(ctx, resource_gardener_shoot.LabelsValue{}.Type(ctx), []resource_gardener_shoot.LabelsValue{})
				resp.Diagnostics.Append(d...)
				if !resp.Diagnostics.HasError() {
					workersListPlan[i].Labels = emptyLabels
				}
			}
		}

		workersListValue, diags := basetypes.NewListValueFrom(ctx, resource_gardener_shoot.WorkersValue{}.Type(ctx), workersListPlan)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		plan.ShootProvider.Workers = workersListValue
	}

	resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
}

// parseShootImportID accepts "<name>", taking the project from the provider
// configuration, or "<project_id>/<name>" to name it explicitly — needed for a
// cluster in a project the provider is not pointed at.
func parseShootImportID(id string) (projectID, shootName string, err error) {
	parts := strings.Split(strings.TrimSpace(id), "/")
	for i, part := range parts {
		parts[i] = strings.TrimSpace(part)
	}

	switch len(parts) {
	case 1:
		shootName = parts[0]
	case 2:
		projectID, shootName = parts[0], parts[1]
	default:
		return "", "", fmt.Errorf("expected the shoot name, or <project_id>/<name>, got %q", id)
	}

	if shootName == "" || (len(parts) == 2 && projectID == "") {
		return "", "", fmt.Errorf("expected the shoot name, or <project_id>/<name>, got %q", id)
	}
	return projectID, shootName, nil
}
