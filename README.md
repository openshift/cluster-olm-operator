# cluster-olm-operator

Operator that manages the lifecycle of the Operator Lifecycle Manager (OLM) components.

The repo is for a downstream specific component

It exists as a way for us to facilitate two things:

1. To turn off and on the feature flags for olm v1 so we could ship it in the openshift payload without it being turned on by default
2. To handle the `clusterstatus` resource for the v1 components
   
Because OCP has an API that's part of the `cluster-version-operator`, that isn't in plain kubernetes, that tracks the state of all the OCP components, and if you're in the payload you are required to write status to it

## Managed resource inventory and cleanup

The operator records exact rendered resource identities in the
`openshift-cluster-olm-operator/olm-managed-resources` ConfigMap before starting
any operand apply controller. The `current` key points to a `revision-<hash>`
entry containing a canonical JSON list of API group/version/resource, namespace,
and name. The hash covers identities, not Secret contents or full manifests.
API version is excluded when comparing object identities across revisions.

On a new render, previous identities are preserved and compacted into one pending
revision, excluding identities in the current revision. There are at most two
revision entries. This write-ahead record preserves objects from partially
applied revisions across restarts, skipped upgrades and rollbacks. A failed or
incomplete render never replaces the inventory. Concurrent updates use optimistic
concurrency; corrupt inventory causes an error instead of cleanup.

The cleanup controller watches only this ConfigMap and the operator's management
state. It compares previous inventories with the current one, then uses exact
GET/DELETE requests. It needs no ownership labels, operand LIST calls, namespace
allowlist or resource-type allowlist. Existing diagnostic `relatedObjects` remain
separate and are never used as deletion authority. Ordinary API authorization is
still required when adding support for a new resource type.

Cleanup waits until the static, Deployment and catalog controllers successfully
apply the incoming render in this operator process. Controller startup or status
from a previous process cannot release that barrier. Custom resources are removed
before old Deployments, and RBAC is removed last so finalizers retain their
controllers and permissions. Namespaces, CRDs, ClusterExtensions and
ClusterObjectSets are deliberately retained. Supplemental deletion Roles and
RoleBindings follow namespaces discovered from the render and are themselves
inventoried, so retired namespace permissions can also be cleaned up.

Cleanup runs only in Managed state. It uses UID-preconditioned deletion to protect
against replacement between GET and DELETE. It resolves a served API version
through discovery rather than requiring an old stored version to remain served.
A successful DELETE is not confirmation of disappearance: inventory history is
retained through finalizers and API errors, with delayed retries while cleanup is
pending. History is removed only after absence is confirmed (or an explicit
retention policy applies). Background cleanup does not set Progressing; errors
use the standard controller Degraded reporting. An unavailable API retains the
pending inventory and reports an error.

The first inventory bootstraps from the current render. It cannot discover
arbitrary untracked leftovers from older releases. Explicit retirement entries
in the separate legacy-deletion change remain necessary for those objects.
Preserve this ConfigMap during operational recovery: losing it loses historical
cleanup information. No manifest bodies or Secret contents are stored in it.
