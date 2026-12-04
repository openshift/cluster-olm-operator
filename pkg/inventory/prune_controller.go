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
	name             string
	inv              *Inventory
	operandsDeployed bool
}

func (c *pruneController) sync(ctx context.Context, _ factory.SyncContext) error {
	logger := klog.FromContext(ctx).WithName(c.name).V(4)
	logger.Info("sync started")
	defer logger.Info("sync finished")

	opSpec, _, _, err := c.inv.opClient.GetOperatorState()
	if err != nil {
		// The olms CR is going away; the deployment controllers run their own
		// teardown (syncDeleting) and there is no CR left to gate on.
		if apierrors.IsNotFound(err) && management.IsOperatorRemovable() {
			return nil
		}
		return err
	}
	if opSpec.ManagementState != operatorv1.Managed {
		return nil
	}

	if !c.operandsDeployed {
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
