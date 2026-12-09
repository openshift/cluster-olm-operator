package controller

import (
	"context"
	"fmt"
	"testing"

	operatorv1 "github.com/openshift/api/operator/v1"
	applyoperatorv1 "github.com/openshift/client-go/operator/applyconfigurations/operator/v1"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type trackingTestClient struct {
	v1helpers.OperatorClientWithFinalizers
	err   error
	state operatorv1.ManagementState
}

func (c *trackingTestClient) GetOperatorState() (*operatorv1.OperatorSpec, *operatorv1.OperatorStatus, string, error) {
	return &operatorv1.OperatorSpec{ManagementState: c.state}, &operatorv1.OperatorStatus{}, "", nil
}

func (c *trackingTestClient) ApplyOperatorStatus(context.Context, string, *applyoperatorv1.OperatorStatusApplyConfiguration) error {
	return c.err
}

func TestApplyBarrierRequiresEveryControllerInThisRun(t *testing.T) {
	ctx := context.Background()
	barrier := &ApplyBarrier{}
	delegate := &trackingTestClient{state: operatorv1.Managed}
	deployment := barrier.deploymentClient(delegate, "ns", "replacement")
	static := barrier.staticClient(delegate, "CatalogdStaticResources")
	catalog := barrier.track("catalog")
	staticStatus := func(reason string, status operatorv1.ConditionStatus) *applyoperatorv1.OperatorStatusApplyConfiguration {
		return applyoperatorv1.OperatorStatus().WithConditions(applyoperatorv1.OperatorCondition().WithType("CatalogdStaticResourcesDegraded").WithStatus(status).WithReason(reason))
	}
	require.False(t, barrier.Ready())
	require.NoError(t, static.ApplyOperatorStatus(ctx, "static", staticStatus("SyncError", operatorv1.ConditionFalse)))
	require.NoError(t, static.ApplyOperatorStatus(ctx, "static", staticStatus("AsExpected", operatorv1.ConditionTrue)))
	deployed := applyoperatorv1.OperatorStatus().WithGenerations(applyoperatorv1.GenerationStatus().WithGroup("apps").WithResource("deployments").WithNamespace("ns").WithName("replacement").WithLastGeneration(1))
	delegate.err = fmt.Errorf("status error")
	require.Error(t, deployment.ApplyOperatorStatus(ctx, "deployment", deployed))
	delegate.err = nil
	require.NoError(t, deployment.ApplyOperatorStatus(ctx, "deployment", deployed))
	catalog()
	require.False(t, barrier.Ready(), "failed static apply must still block cleanup")
	delegate.state = operatorv1.Removed
	require.NoError(t, static.ApplyOperatorStatus(ctx, "static", staticStatus("AsExpected", operatorv1.ConditionFalse)))
	require.False(t, barrier.Ready())
	delegate.state = operatorv1.Managed
	require.NoError(t, static.ApplyOperatorStatus(ctx, "static", staticStatus("AsExpected", operatorv1.ConditionFalse)))
	require.True(t, barrier.Ready())
	restarted := &ApplyBarrier{}
	restarted.track("deployment")
	require.False(t, restarted.Ready(), "persisted status from a previous run cannot release the new barrier")
}

func TestCatalogApplyCompletion(t *testing.T) {
	for _, update := range []bool{false, true} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("update=%t failure=%t", update, fail), func(t *testing.T) {
				completed := false
				c := dynamicRequiredManifestController{name: "test", onApplied: func() { completed = true }, managedFunc: func() (bool, error) { return true, nil }, objectGetFunc: func(types.NamespacedName) (runtime.Object, error) { return nil, nil }, shouldUpdateFunc: func([]byte, runtime.Object) (bool, error) { return update, nil }, applyFunc: func(context.Context, types.NamespacedName, string, bool, schema.GroupVersionResource, []byte) error {
					if fail {
						return fmt.Errorf("apply failed")
					}
					return nil
				}}
				err := c.sync(context.Background(), nil)
				if update && fail {
					require.Error(t, err)
					require.False(t, completed)
				} else {
					require.NoError(t, err)
					require.True(t, completed)
				}
			})
		}
	}
}
