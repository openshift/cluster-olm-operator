package inventory

import (
	"context"
	"time"

	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/management"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"
)

func NewPruneController(name string, inv *Inventory, recorder events.Recorder) factory.Controller {
	c := pruneController{name: name, inv: inv}
	return factory.New().
		WithSync(c.sync).
		WithSyncDegradedOnError(inv.opClient).
		WithInformers(inv.opClient.Informer()).
		ResyncEvery(time.Minute).
		ToController(name, recorder)
}

type pruneController struct {
	name string
	inv  *Inventory
	// operandsDeployed latches true after the first sync that observes every
	// current operand object existing. Until then, pruning is deferred (see
	// sync).
	operandsDeployed bool
}

func (c *pruneController) sync(ctx context.Context, _ factory.SyncContext) error {
	logger := klog.FromContext(ctx).WithName(c.name).V(4)
	logger.Info("sync started")
	defer logger.Info("sync finished")

	opSpec, _, _, err := c.inv.opClient.GetOperatorState()
	if err != nil {
		// If the CR is already gone, the deployment controllers have deleted
		// their Deployments and there is nothing left to prune.
		if apierrors.IsNotFound(err) && management.IsOperatorRemovable() {
			return nil
		}
		return err
	}
	objMeta, err := c.inv.opClient.GetObjectMeta()
	if err != nil {
		return err
	}

	// The operator is "tearing down" while its current operands are being
	// deleted rather than created: either the CR is marked for deletion, or
	// the management state is Removed. These are the same conditions under
	// which the deployment controllers delete their Deployments
	// (syncDeleting), including the removable check.
	tearingDown := management.IsOperatorRemovable() &&
		(objMeta.GetDeletionTimestamp() != nil || opSpec.ManagementState == operatorv1.Removed)

	// Pruning is normally a Managed-state activity: while Unmanaged, the
	// operator is not responsible for these objects. Teardown is the
	// exception, because stale entries must still be cleaned up for the
	// removal to actually remove what the operator deployed.
	if opSpec.ManagementState != operatorv1.Managed && !tearingDown {
		return nil
	}

	// Wait until the current operand generation is fully deployed before
	// pruning anything: pruning sooner could remove objects left over from
	// older generations that the cluster still depends on.
	//
	// While tearing down, skip the wait: the current operands are being
	// deleted, so it can never complete, and the stale deployment-controller
	// finalizers on the CR are only removed by pruning. Without it, they
	// would block the CR's deletion.
	if !c.operandsDeployed && !tearingDown {
		missing, err := c.inv.checkMissingObjects(ctx)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			logger.V(2).Info("deferring prune until current operand objects exist", "missing", missing)
			return nil
		}
		c.operandsDeployed = true
	}

	return c.inv.Prune(ctx)
}
