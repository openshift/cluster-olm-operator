package controller

import (
	"context"
	"fmt"
	"sort"
	"time"

	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/cluster-olm-operator/pkg/clients"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"
)

func NewInventoryController(name, revision string, operatorClient *clients.OperatorClient, configMaps coreclient.ConfigMapInterface, client dynamic.Interface, mapper meta.RESTMapper, informer cache.SharedIndexInformer, applies *ApplyBarrier, recorder events.Recorder) factory.Controller {
	c := &inventoryController{revision: revision, configMaps: configMaps, client: client, mapper: mapper, ready: applies.Ready, managed: func() (bool, error) {
		spec, _, _, err := operatorClient.GetOperatorState()
		if err != nil {
			return false, err
		}
		return spec.ManagementState == operatorv1.Managed, nil
	}}
	return factory.New().WithSync(c.sync).WithSyncDegradedOnError(operatorClient).WithInformers(operatorClient.Informer(), informer).ToController(name, recorder)
}

type inventoryController struct {
	revision   string
	configMaps coreclient.ConfigMapInterface
	client     dynamic.Interface
	mapper     meta.RESTMapper
	ready      func() bool
	managed    managedFunc
}

func (c *inventoryController) sync(ctx context.Context, sc factory.SyncContext) error {
	managed, err := c.managed()
	if err != nil {
		return err
	}
	if !managed {
		return nil
	}
	pending, err := c.reconcile(ctx)
	if err != nil {
		return err
	}
	if pending {
		sc.Queue().AddAfter(sc.QueueKey(), 5*time.Second)
	}
	return nil
}

func (c *inventoryController) reconcile(ctx context.Context) (bool, error) {
	cm, err := c.configMaps.Get(ctx, InventoryName, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	current, revisions, err := decodeInventory(cm)
	if err != nil {
		return false, err
	}
	if current != c.revision {
		return false, fmt.Errorf("inventory revision changed; refusing cleanup from stale render")
	}
	if !c.ready() {
		return true, nil
	}
	desired := map[inventoryIdentity]bool{}
	for _, r := range revisions[current] {
		desired[r.identity()] = true
	}
	staleSet := map[inventoryIdentity]InventoryResource{}
	for key, resources := range revisions {
		if key == current {
			continue
		}
		for _, r := range resources {
			if !desired[r.identity()] {
				staleSet[r.identity()] = r
			}
		}
	}
	stale := make([]InventoryResource, 0, len(staleSet))
	for _, r := range staleSet {
		stale = append(stale, r)
	}
	sort.Slice(stale, func(i, j int) bool {
		if deletionOrder(stale[i]) != deletionOrder(stale[j]) {
			return deletionOrder(stale[i]) < deletionOrder(stale[j])
		}
		a, b := stale[i], stale[j]
		return fmt.Sprintf("%s/%s/%s/%s", a.Resource.Group, a.Resource.Resource, a.Namespace, a.Name) < fmt.Sprintf("%s/%s/%s/%s", b.Resource.Group, b.Resource.Resource, b.Namespace, b.Name)
	})
	pendingOrder := -1
	for _, r := range stale {
		if retainInventoryResource(r) {
			continue
		}
		if pendingOrder >= 0 && deletionOrder(r) > pendingOrder {
			return true, nil
		}
		// Resolve the preferred served version, since a stored API version may have
		// been retired. Discovery errors retain the inventory instead of losing work.
		gvr := r.Resource
		if c.mapper != nil {
			gvr, err = c.mapper.ResourceFor(schema.GroupVersionResource{Group: gvr.Group, Resource: gvr.Resource})
			if err != nil {
				return false, err
			}
		}
		var ri dynamic.ResourceInterface = c.client.Resource(gvr)
		if r.Namespace != "" {
			ri = c.client.Resource(gvr).Namespace(r.Namespace)
		}
		obj, err := ri.Get(ctx, r.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if obj.GetDeletionTimestamp() != nil {
			pendingOrder = deletionOrder(r)
			continue
		}
		uid := obj.GetUID()
		if uid == "" {
			return false, fmt.Errorf("cannot delete inventory resource %s without UID", r.Name)
		}
		// Recheck the current revision before destructive work. Leader election and
		// the request context additionally protect against overlapping operator runs.
		latest, err := c.configMaps.Get(ctx, InventoryName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if latest.Data["current"] != current || latest.ResourceVersion != cm.ResourceVersion || latest.Data[current] != cm.Data[current] {
			return false, fmt.Errorf("inventory changed during cleanup")
		}
		err = ri.Delete(ctx, r.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("deleting %s %s/%s: %w", gvr, r.Namespace, r.Name, err)
		}
		// DELETE acceptance is not confirmation. Keep history and retry through
		// finalizers, even though no further ConfigMap watch event may occur.
		pendingOrder = deletionOrder(r)
	}
	if pendingOrder >= 0 {
		return true, nil
	}
	if len(revisions) == 1 {
		return false, nil
	}
	// Use the original resourceVersion. A concurrent inventory update conflicts
	// and is retried from a fresh snapshot, so new history cannot be discarded.
	cm.Data = map[string]string{"current": current, current: cm.Data[current]}
	_, err = c.configMaps.Update(ctx, cm, metav1.UpdateOptions{})
	return false, err
}

func retainInventoryResource(r InventoryResource) bool {
	return (r.Resource.Group == "" && r.Resource.Resource == "namespaces") || (r.Resource.Group == "apiextensions.k8s.io" && r.Resource.Resource == "customresourcedefinitions") || (r.Resource.Group == "olm.operatorframework.io" && (r.Resource.Resource == "clusterextensions" || r.Resource.Resource == "clusterobjectsets"))
}
func deletionOrder(r InventoryResource) int {
	if r.Resource.Group == "olm.operatorframework.io" && r.Resource.Resource == "clustercatalogs" {
		return 0
	}
	if r.Resource.Group == "rbac.authorization.k8s.io" {
		return 3
	}
	if r.Resource.Group == "apps" && r.Resource.Resource == "deployments" {
		return 2
	}
	return 1
}
