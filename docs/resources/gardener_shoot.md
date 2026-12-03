---
page_title: "cleura_gardener_shoot Resource - cleura"
subcategory: "Gardener"
description: |-
  Manages a Gardener-based managed Kubernetes cluster ("shoot") on Cleura Cloud, including its worker groups, networking (Calico/Cilium), maintenance window, and hibernation schedules.
---

# cleura_gardener_shoot (Resource)

Manages a **Gardener "shoot"** — a full, managed Kubernetes cluster on [Cleura Cloud](https://cleura.com/). A single `cleura_gardener_shoot` resource owns the whole cluster: its control plane, worker groups, CNI networking, maintenance window, hibernation schedules, and the CIDRs allowed to reach the Kubernetes API.

`cloud` and `region` come from the [provider configuration](../index.md) and have no attributes here. `project_id` defaults to the provider's, but **can be set on the resource** — a shoot is always created inside one Cleura project, and this is how you place it in a project created by the same configuration (see [Creating the project and the cluster together](#creating-the-project-and-the-cluster-together)). Note that `region` is a **case-sensitive** Cleura tag such as `Sto2`, `Fra1`, or `Kna1` — it must match the API's capitalization exactly.

The project a cluster was created in is recorded in state, so pointing the provider at a different `project_id` later does not move or recreate an existing cluster. Changing the resource's own `project_id` does force a new cluster: a shoot cannot move between projects.

Credentials (username, token), the target `cloud`, and the API `url` are resolved automatically from the `cleura` CLI after `cleura login`, or from explicit provider config / `CLEURA_*` environment variables; `region` and `project_id` are never taken from the CLI. See the [provider authentication guide](../index.md#authentication) for the full precedence rules (installing the latest `cleura` CLI is recommended).

~> **Creating a shoot prepares the project for Gardener.** A Cleura project must be bootstrapped before it can hold a shoot, so creating one does that first — no separate step is needed for a project created by [`cleura_openstack_project`](./openstack_project.md) in the same configuration. Preparing a project provisions supporting resources in it and is **permanent**: destroying the shoot does not reverse it. The step runs on every create; on a project that is already prepared, repeating it has been seen to change nothing.

~> **Reconciliation takes time.** Creating a shoot, and most updates (worker-group changes, version upgrades, HA changes), trigger a Gardener reconcile that runs for **several minutes**. Terraform blocks until the cluster reports ready, so applies against this resource are expected to be slow. If a create times out or fails mid-reconcile, the cluster is still tracked in state (tainted) so a later `terraform destroy` or re-apply can clean it up rather than orphaning it.

To retrieve an admin kubeconfig for the cluster once it exists, use the companion [`cleura_gardener_shoot_kubeconfig`](./gardener_shoot_kubeconfig.md) resource.

## Example Usage

```terraform
# A Gardener Kubernetes cluster ("shoot") on Cleura public cloud.
resource "cleura_gardener_shoot" "example" {
  name               = "example-cluster"
  kubernetes_version = "1.35.8"

  # Restrict Kubernetes API server access (optional).
  allowed_cidrs = ["192.168.0.0/16"]

  # Highly available control plane. Note: it cannot be disabled in place once
  # enabled — doing so forces the cluster to be recreated.
  enable_ha_control_plane = true

  # Cluster networking. `type` is immutable (changing it recreates the cluster);
  # `cilium_provider_config` only applies when type = "cilium".
  networking = {
    type = "cilium"
    cilium_provider_config = {
      hubble_enabled = true
      tunnel         = "geneve"
    }
  }

  # Automatic maintenance window (times are UTC, cron-style).
  maintenance = {
    auto_update = {
      kubernetes_version    = true
      machine_image_version = true
    }
    time_window = {
      begin = "020000+0000"
      end   = "060000+0000"
    }
  }

  # Optional hibernation schedules (cron expressions, UTC). Use commas or ranges
  # for multiple weekdays, e.g. "0 20 * * 1-5".
  hibernation_schedules = [
    {
      start = "0 20 * * 1-5" # hibernate on weekday evenings
      end   = "0 8 * * 1-5"  # wake on weekday mornings
    },
  ]

  shoot_provider = {
    load_balancer_provider = "amphora"

    infrastructure_config = {
      floating_pool_name = "ext-net"
      # Attach to an existing network instead of letting Cleura create one:
      # network_id           = "00000000-0000-0000-0000-000000000001"
      # router_id            = "00000000-0000-0000-0000-000000000002"
      # workers_network_cidr = "10.250.0.0/16"
    }

    # Worker groups are matched by name; keep their order stable in config.
    workers = [
      {
        name = "default"
        machine = {
          image_name    = "gardenlinux"
          image_version = "1877.24.0"
          type          = "b.2c4gb"
        }
        minimum     = 2
        maximum     = 4
        max_surge   = 1
        volume_size = "50Gi"
        zones       = ["nova"]

        labels = [
          { key = "workload", value = "general" },
        ]

        # Optional node taints:
        # taints = [
        #   { key = "dedicated", value = "api", effect = "NoSchedule" },
        # ]
      },
    ]
  }
}
```

<!-- schema generated by tfplugindocs -->
## Schema

### Required

- `kubernetes_version` (String) Required. Target Kubernetes version (numeric, dot-separated), e.g. "1.35.6". Applied IN PLACE on change (sent in the edit request) — NOT a replacement. Downgrades are rejected by the API.
- `name` (String) Required. Cluster (shoot) name: 1–15 characters of letters, digits, and hyphens. Also the import ID, alone or as `<project_id>/<name>`. Changing it forces the cluster to be recreated.
- `shoot_provider` (Attributes) Required. OpenStack provider configuration: infrastructure, load-balancer provider, and worker groups. Its infrastructure and load-balancer settings are fixed at creation (see nested attributes); only `workers` are edited in place. (see [below for nested schema](#nestedatt--shoot_provider))

### Optional

- `allowed_cidrs` (List of String) List of CIDR blocks permitted to reach the cluster's Kubernetes API server. Optional and Computed: if omitted, the API's current allowlist is read back into state. Applied in place (no replacement).
- `authentication_configuration_name` (String) Name of a `cleura_gardener_authentication_configuration` whose OIDC issuers the cluster accepts tokens from. Setting, changing or removing it updates the cluster in place.
- `enable_ha_control_plane` (Boolean) Bool. Whether the Kubernetes control plane runs in high-availability mode. Optional and Computed (the API sets it when omitted). Enabling it is applied in place; disabling it (true → false) forces the cluster to be recreated.
- `hibernation_schedules` (Attributes List) Optional and Computed list of automated hibernation windows that scale the cluster down and back up on a schedule. Omit to leave hibernation unmanaged (current schedules are read back into state). Applied in place. (see [below for nested schema](#nestedatt--hibernation_schedules))
- `maintenance` (Attributes) Optional and Computed maintenance settings (auto-update behavior and the daily maintenance time window). If omitted, Gardener assigns defaults that are read back into state. Applied in place. (see [below for nested schema](#nestedatt--maintenance))
- `networking` (Attributes) Optional and Computed cluster networking configuration (CNI type, Cilium options, and the computed node CIDR). If omitted, the API's networking is read back into state. `type` is immutable; only `cilium_provider_config` is editable in place. (see [below for nested schema](#nestedatt--networking))
- `project_id` (String) OpenStack project the cluster is created in. Defaults to the provider's `project_id`. Set it explicitly to place the cluster in a project created in the same configuration — the provider's `project_id` must be known before the run starts, so it cannot refer to a `cleura_openstack_project` this provider manages. Recorded in state, so changing the provider's `project_id` later does not move an existing cluster. Changing it forces a new cluster.

### Read-Only

- `cloud_profile_name` (String) Read-only (Computed). Name of the Gardener CloudProfile the cluster was created against; assigned by the API and written back to state.
- `id` (String) Read-only. Identifier of the cluster, in the form `<project_id>/<name>`. Can also be used as the import ID.

<a id="nestedatt--shoot_provider"></a>
### Nested Schema for `shoot_provider`

Required:

- `infrastructure_config` (Attributes) Required. OpenStack network infrastructure for the cluster. `floating_pool_name` is fixed at creation; `network_id`/`router_id`/`workers_network_cidr` are auto-created and read back when omitted. (see [below for nested schema](#nestedatt--shoot_provider--infrastructure_config))
- `load_balancer_provider` (String) Required. OpenStack load-balancer provider, e.g. "amphora". Fixed at creation — changing it forces the cluster to be recreated.
- `workers` (Attributes List) Required. One or more worker node groups. Groups are matched by `name` across plan and state and reconciled per group (updated, added, or removed) in place — this does not recreate the cluster. (see [below for nested schema](#nestedatt--shoot_provider--workers))

<a id="nestedatt--shoot_provider--infrastructure_config"></a>
### Nested Schema for `shoot_provider.infrastructure_config`

Required:

- `floating_pool_name` (String) Required. Name of the external floating-IP pool, e.g. "ext-net". Fixed at creation — changing it forces the cluster to be recreated.

Optional:

- `network_id` (String) OpenStack network UUID. Optional and Computed: omit to let Cleura create a network and write its ID back to state (no replacement). Setting an explicit, different UUID forces the cluster to be recreated.
- `router_id` (String) OpenStack router UUID. Optional and Computed: omit to let Cleura create a router and write its ID back to state (no replacement). Setting an explicit, different UUID forces the cluster to be recreated.
- `workers_network_cidr` (String) CIDR for the worker node subnet, e.g. "10.250.0.0/16". Optional and Computed: omit to let Cleura assign one and write it back (no replacement). Setting an explicit, different value forces the cluster to be recreated.


<a id="nestedatt--shoot_provider--workers"></a>
### Nested Schema for `shoot_provider.workers`

Required:

- `machine` (Attributes) Required. Machine (node) specification for the group: flavor and OS image. (see [below for nested schema](#nestedatt--shoot_provider--workers--machine))
- `volume_size` (String) Required. Root disk size for each node in the group, e.g. "50Gi".

Optional:

- `annotations` (Attributes List) Optional and Computed list of Kubernetes node annotations (key/value) applied to the group. Managed exclusively by Terraform: omitting the block clears all annotations server-side. Applied in place. (see [below for nested schema](#nestedatt--shoot_provider--workers--annotations))
- `labels` (Attributes List) Optional and Computed list of Kubernetes node labels (key/value) applied to the group. Managed exclusively by Terraform: omitting the block clears all labels server-side. Applied in place. (see [below for nested schema](#nestedatt--shoot_provider--workers--labels))
- `max_surge` (Number) Int64, Optional and Computed. Number of extra nodes that may be added above `maximum` during a rolling update. Pinned from state when omitted on update.
- `maximum` (Number) Int64, Optional and Computed. Maximum node count (cluster-autoscaler upper bound). On update the current value is pinned from state when omitted.
- `minimum` (Number) Int64, Optional and Computed. Minimum node count (cluster-autoscaler lower bound). On update the current value is pinned from state when omitted.
- `name` (String) Worker-group name (letters, digits, underscores, hyphens). Optional and Computed (assigned by the API if omitted). Serves as the group's identity: renaming it deletes the old group and creates a new one (node churn for that group), rather than replacing the whole cluster.
- `taints` (Attributes List) Optional and Computed list of Kubernetes node taints applied to the group. Managed exclusively by Terraform: omitting the block removes all taints server-side. Applied in place. (see [below for nested schema](#nestedatt--shoot_provider--workers--taints))
- `zones` (List of String) List of strings, Optional and Computed. OpenStack availability zones the group's nodes are spread across, e.g. ["nova"]. Pinned from state when omitted on update.

Read-Only:

- `max_unavailable` (Number) Int64, read-only (Computed). Number of nodes allowed to be unavailable during a rolling update; defaults to 0 and is not user-configurable (the API value is read back into state).

<a id="nestedatt--shoot_provider--workers--machine"></a>
### Nested Schema for `shoot_provider.workers.machine`

Optional:

- `image_name` (String) String, Optional and Computed. Node OS image name, e.g. "gardenlinux". API default read back if omitted.
- `image_version` (String) String, Optional and Computed. Node OS image version (numeric, dot-separated), e.g. "1877.19.0". API default read back if omitted.
- `type` (String) String, Optional and Computed. OpenStack flavor / instance type for the nodes, e.g. "b.2c4gb". API default read back if omitted.


<a id="nestedatt--shoot_provider--workers--annotations"></a>
### Nested Schema for `shoot_provider.workers.annotations`

Required:

- `key` (String) Required. Annotation key.
- `value` (String) Required. Annotation value.


<a id="nestedatt--shoot_provider--workers--labels"></a>
### Nested Schema for `shoot_provider.workers.labels`

Required:

- `key` (String) Required. Label key.
- `value` (String) Required. Label value.


<a id="nestedatt--shoot_provider--workers--taints"></a>
### Nested Schema for `shoot_provider.workers.taints`

Required:

- `effect` (String) Required. Taint effect; one of "NoSchedule", "NoExecute", or "PreferNoSchedule".
- `key` (String) Required. Taint key.
- `value` (String) Required. Taint value.




<a id="nestedatt--hibernation_schedules"></a>
### Nested Schema for `hibernation_schedules`

Required:

- `end` (String) Required. Cron expression (UTC) for when the cluster wakes from hibernation, e.g. "0 8 * * 1-5". Same cron syntax as start.
- `start` (String) Required. Cron expression (UTC) for when the cluster hibernates, e.g. "0 20 * * 1-5". Standard 5–7 field cron; @-shortcuts (@daily, @every 1h, ...) are also accepted. NOTE: cron format, unlike the HHMMSS+ZZZZ used by maintenance.time_window.


<a id="nestedatt--maintenance"></a>
### Nested Schema for `maintenance`

Optional:

- `auto_update` (Attributes) Optional and Computed. Controls whether Gardener automatically applies patch updates during the maintenance window. (see [below for nested schema](#nestedatt--maintenance--auto_update))
- `time_window` (Attributes) Optional and Computed. Daily window during which automatic maintenance runs. (see [below for nested schema](#nestedatt--maintenance--time_window))

<a id="nestedatt--maintenance--auto_update"></a>
### Nested Schema for `maintenance.auto_update`

Optional:

- `kubernetes_version` (Boolean) Bool, Optional and Computed. When true, Kubernetes patch versions are auto-updated during the maintenance window.
- `machine_image_version` (Boolean) Bool, Optional and Computed. When true, worker node machine-image versions are auto-updated during the maintenance window.


<a id="nestedatt--maintenance--time_window"></a>
### Nested Schema for `maintenance.time_window`

Required:

- `begin` (String) Required. Window start as HHMMSS+ZZZZ — six-digit 24-hour time plus a four-digit UTC offset, e.g. "020000+0000" (02:00:00 UTC). This format differs from the cron used by hibernation_schedules.
- `end` (String) Required. Window end in the same HHMMSS+ZZZZ format, e.g. "060000+0000".



<a id="nestedatt--networking"></a>
### Nested Schema for `networking`

Optional:

- `cilium_provider_config` (Attributes) Optional and Computed Cilium CNI tuning. Only valid when networking.type = "cilium" (rejected at plan time otherwise). Applied in place. (see [below for nested schema](#nestedatt--networking--cilium_provider_config))
- `type` (String) CNI plugin: one of "calico" or "cilium". Optional and Computed (API default read back if omitted). Immutable — changing it forces the cluster to be recreated.

Read-Only:

- `nodes` (String) Read-only (Computed). Node network CIDR assigned by the API and written back to state.

<a id="nestedatt--networking--cilium_provider_config"></a>
### Nested Schema for `networking.cilium_provider_config`

Optional:

- `debug` (Boolean) Bool, Optional and Computed. Enables Cilium debug logging.
- `encryption_enabled` (Boolean) Bool, Optional and Computed. Enables Cilium transparent encryption.
- `encryption_mode` (String) String, Optional and Computed. Encryption backend; only "wireguard" is allowed.
- `encryption_node_to_node_enabled` (Boolean) Bool, Optional and Computed. Enables node-to-node encryption.
- `encryption_strict_mode_enabled` (Boolean) Bool, Optional and Computed. Enables strict-mode encryption (drops unencrypted traffic).
- `hubble_enabled` (Boolean) Bool, Optional and Computed. Enables the Hubble network observability layer.
- `policy_audit_mode` (Boolean) Bool, Optional and Computed. Runs network policies in audit-only mode (log, don't enforce).
- `tunnel` (String) String, Optional and Computed. Datapath tunneling mode; one of "vxlan", "geneve", or "disabled".

## Notes

### Immutable attributes (force destroy + recreate)

The Cleura edit API cannot change the following after creation. Changing any of them in your configuration forces Terraform to **destroy and recreate the entire cluster** — every worker node, workload, and its data is lost, and the API endpoint changes. Terraform emits a plan-time warning for each, except `project_id`. Make sure the downtime is acceptable before applying.

- **`name`** — the cluster name is fixed. It is also the resource's identity (see [Import](#import)) and must be 1–15 characters of letters, digits, or hyphens.
- **`project_id`** — a cluster can't move between projects (see above).
- **`networking.type`** — the CNI plugin (`calico` or `cilium`) is set only at creation. Switching between them (in either direction) recreates the cluster.
- **`enable_ha_control_plane`, only when going `true` → `false`.** Enabling control-plane high availability (`false` → `true`) is applied in place, but **disabling** it once enabled cannot be done in place and forces a recreate. (Re-sending an unchanged `true` is intentionally suppressed to avoid an API 409.)
- **`shoot_provider.load_balancer_provider`** — fixed at creation.
- **`shoot_provider.infrastructure_config` fields** — `floating_pool_name` is always immutable. `network_id`, `router_id`, and `workers_network_cidr` are `Optional + Computed`: if you omit them, Cleura creates and manages the network/router/CIDR and Terraform pins the assigned values (so omitting them never causes a perpetual replace). If you instead set one explicitly to attach to an existing network, later changing that explicit value forces a recreate.

Terraform treats an unknown `shoot_provider.infrastructure_config.floating_pool_name` or `shoot_provider.load_balancer_provider` as a change, because the value may differ from the current one. If either is taken from a resource that is created or replaced in the same run, Terraform therefore plans to recreate the cluster. To prevent this, apply that resource first (for example with `-target`), or set `lifecycle { prevent_destroy = true }` on the cluster so that Terraform rejects the plan.

Worker groups, by contrast, are reconciled **in place**: they are matched by their (immutable) `name`, so groups added, removed, or edited in `shoot_provider.workers` are created, deleted, or updated on the running cluster without recreating it. Keep each worker group's `name` stable — renaming a group reads as deleting the old one and adding a new one. A change in the number of worker groups emits a warning about possible temporary downtime or over-provisioning; renaming a group keeps the number the same, so it gives no warning.

### Worker machine image

`shoot_provider.workers[*].machine.image_name` is **read-only in practice**: only
`image_version` is applied, and the image name is read back from Cleura. The public cloud profile offers a single
image (`gardenlinux`), so nothing is currently unreachable — but set `image_version` to
pin a version, and treat `image_name` as something you read back rather than choose.

A taint needs only a key and an effect. For a taint without a value, set `value = ""`;
that is also how such a taint reads back.

### Calico vs. Cilium

`networking.type` accepts `calico` or `cilium`. The `networking.cilium_provider_config` block (Hubble, encryption, tunnel mode, etc.) **applies only to Cilium**. Setting `cilium_provider_config` while `type` is anything other than `"cilium"` (including Calico) is rejected at plan time — remove the block or set `type = "cilium"`. Because `type` is immutable, choose the CNI up front: moving an existing Calico cluster to Cilium (or vice-versa) requires a recreate.

On create, `networking.type` and `cilium_provider_config` are both settable. On update, only `cilium_provider_config` can change in place; `type` is immutable as described above. Within `cilium_provider_config`, `tunnel` is one of `vxlan`, `geneve`, or `disabled`, and `encryption_mode` is `wireguard`.

## Creating the project and the cluster together

A project and a cluster inside it can be created in one configuration, because `project_id` is set on the resource rather than the provider. The provider's own `project_id` must be resolvable before the run starts, so it can never refer to a project this provider creates.

```terraform
provider "cleura" {
  cloud  = "public"
  region = "Sto2"
  # No project_id: each Gardener resource names its own.
}

resource "cleura_openstack_project" "tenant" {
  name        = "tenant-acme"
  description = "Project for the ACME tenant"
}

resource "cleura_gardener_shoot" "tenant" {
  project_id         = cleura_openstack_project.tenant.id
  name               = "acme"
  kubernetes_version = "1.35.8"
  # ... workers and the rest as above
}

resource "cleura_gardener_shoot_kubeconfig" "tenant" {
  project_id         = cleura_gardener_shoot.tenant.project_id
  shoot_name         = cleura_gardener_shoot.tenant.name
  expiration_seconds = 3600
}
```

The shoot prepares its project for Gardener as part of create, so no separate bootstrap step is needed. That preparation **cannot be undone** — see the note above.

## Import

A shoot is imported by its `id`, `<project_id>/<name>`, or by its name alone. `cloud` and `region` are taken from the provider configuration. With a bare name the project is the provider's `project_id`; with an `id` it is the project named there, so a cluster in another project can be imported too — the provider's credentials need access to that project.

```shell
# A shoot is imported by its id, <project_id>/<name>, or by its name alone.
# cloud and region come from the provider configuration. A bare name uses the
# provider's project_id; an id may name any project the credentials can access.
terraform import cleura_gardener_shoot.example 0f3c1e2a4b5d6e7f8091a2b3c4d5e6f7/my-cluster-name
terraform import cleura_gardener_shoot.example my-cluster-name
```
