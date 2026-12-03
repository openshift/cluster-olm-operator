package controller

import (
	"context"
	"sync"

	operatorv1 "github.com/openshift/api/operator/v1"
	applyoperatorv1 "github.com/openshift/client-go/operator/applyconfigurations/operator/v1"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
)

// ApplyBarrier belongs to one process/render, so persisted status from a previous
// run can never authorize pruning before the incoming manifests are applied.
type ApplyBarrier struct {
	mu      sync.Mutex
	pending map[string]bool
}

func (b *ApplyBarrier) Ready() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range b.pending {
		if p {
			return false
		}
	}
	return true
}
func (b *ApplyBarrier) track(key string) func() {
	b.mu.Lock()
	if b.pending == nil {
		b.pending = map[string]bool{}
	}
	b.pending[key] = true
	b.mu.Unlock()
	return func() { b.mu.Lock(); b.pending[key] = false; b.mu.Unlock() }
}

type applyTrackingClient struct {
	v1helpers.OperatorClientWithFinalizers
	completed func()
	applied   func(*applyoperatorv1.OperatorStatusApplyConfiguration) bool
}

func (c *applyTrackingClient) ApplyOperatorStatus(ctx context.Context, manager string, status *applyoperatorv1.OperatorStatusApplyConfiguration) error {
	if err := c.OperatorClientWithFinalizers.ApplyOperatorStatus(ctx, manager, status); err != nil {
		return err
	}
	if c.applied(status) {
		spec, _, _, err := c.GetOperatorState()
		if err != nil {
			return err
		}
		if spec.ManagementState == operatorv1.Managed {
			c.completed()
		}
	}
	return nil
}
func (b *ApplyBarrier) deploymentClient(client v1helpers.OperatorClientWithFinalizers, namespace, name string) v1helpers.OperatorClientWithFinalizers {
	return &applyTrackingClient{OperatorClientWithFinalizers: client, completed: b.track("deployment/" + namespace + "/" + name), applied: func(status *applyoperatorv1.OperatorStatusApplyConfiguration) bool {
		for _, g := range status.Generations {
			if g.Group != nil && *g.Group == "apps" && g.Resource != nil && *g.Resource == "deployments" && g.Namespace != nil && *g.Namespace == namespace && g.Name != nil && *g.Name == name && g.LastGeneration != nil {
				return true
			}
		}
		return false
	}}
}
func (b *ApplyBarrier) staticClient(client v1helpers.OperatorClientWithFinalizers, name string) v1helpers.OperatorClientWithFinalizers {
	return &applyTrackingClient{OperatorClientWithFinalizers: client, completed: b.track("static/" + name), applied: func(status *applyoperatorv1.OperatorStatusApplyConfiguration) bool {
		for _, c := range status.Conditions {
			if c.Type != nil && *c.Type == name+"Degraded" && c.Status != nil && *c.Status == operatorv1.ConditionFalse && c.Reason != nil && *c.Reason == "AsExpected" {
				return true
			}
		}
		return false
	}}
}
