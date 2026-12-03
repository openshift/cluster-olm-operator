package inventory

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/cluster-olm-operator/pkg/controller"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	v2 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"
	v1 "k8s.io/client-go/kubernetes/typed/core/v1"
)

const (
	inventoryConfigMapName = "operand-inventory"
	inventoryConfigMapKey  = "inventory"
)

type inventory = sets.Set[configv1.ObjectReference]

func NewInventory(
	namespace string,
	fieldManager string,
	corev1Client v1.CoreV1Interface,
	dynClient dynamic.Interface,
	opClient v1helpers.OperatorClientWithFinalizers,
	restMapper meta.RESTMapper,
	objectsControllers []controller.ObjectsController) Inventory {
	return Inventory{
		namespace:          namespace,
		fieldManager:       fieldManager,
		corev1Client:       corev1Client,
		dynClient:          dynClient,
		opClient:           opClient,
		restMapper:         restMapper,
		objectsControllers: objectsControllers,
	}
}

type Inventory struct {
	namespace          string
	fieldManager       string
	corev1Client       v1.CoreV1Interface
	dynClient          dynamic.Interface
	opClient           v1helpers.OperatorClientWithFinalizers
	restMapper         meta.RESTMapper
	objectsControllers []controller.ObjectsController
}

func (i *Inventory) Sync(ctx context.Context) error {
	currentInventory := sets.New[configv1.ObjectReference](i.currentRefs()...)
	cmApplyConfig, existingInventory, err := i.getExistingInventory(ctx)
	if err != nil {
		return fmt.Errorf("could not get existing inventory: %w", err)
	}

	unionInventory := currentInventory.Union(existingInventory)
	unionRefs := sortedInventory(unionInventory)
	return i.applyInventory(ctx, cmApplyConfig, unionRefs)
}

func (i *Inventory) Prune(ctx context.Context) error {
	currentInventory := sets.New[configv1.ObjectReference](i.currentRefs()...)
	cmApplyConfig, existingInventory, err := i.getExistingInventory(ctx)
	if err != nil {
		return fmt.Errorf("could not get existing inventory: %w", err)
	}

	staleInventory := existingInventory.Difference(currentInventory)
	staleRefs := sortedInventory(staleInventory)

	var errs []error
	for _, ref := range staleRefs {
		cl, err := i.clientForRef(ref)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := cl.Delete(ctx, ref.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, err)
			continue
		}

		// Deployments are handled by the library-go DeploymentController, which
		// writes a finalizer on the OLM operator CR. If a new OLMv1 revision
		// entirely drops a deployment, (1) we need to delete it (above), and
		// (2) we need to delete the finalizer that a previous DeploymentController
		// added.
		if ref.Group == "apps" && ref.Resource == "deployments" {
			if err := i.removeStaleDeploymentFinalizers(ctx, ref.Name); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		staleInventory = staleInventory.Delete(ref)
	}

	updatedInventory := currentInventory.Union(staleInventory)
	updatedRefs := sortedInventory(updatedInventory)
	if err := i.applyInventory(ctx, cmApplyConfig, updatedRefs); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (i *Inventory) currentRefs() []configv1.ObjectReference {
	refs := make([]configv1.ObjectReference, 0, len(i.objectsControllers))
	for _, objController := range i.objectsControllers {
		for gvr, objs := range objController.Objects {
			for _, obj := range objs {
				refs = append(refs, configv1.ObjectReference{
					Group:     gvr.Group,
					Resource:  gvr.Resource,
					Namespace: obj.GetNamespace(),
					Name:      obj.GetName(),
				})
			}
		}
	}
	return refs
}

func (i *Inventory) activeControllerNames() sets.Set[string] {
	s := sets.New[string]()
	for _, objController := range i.objectsControllers {
		s = s.Insert(objController.Name())
	}
	return s
}

func (i *Inventory) checkMissingObjects(ctx context.Context) ([]configv1.ObjectReference, error) {
	var (
		missing []configv1.ObjectReference
		errs    []error
	)
	currentRefs := i.currentRefs()
	for _, ref := range currentRefs {
		cl, err := i.clientForRef(ref)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := cl.Get(ctx, ref.Name, metav1.GetOptions{}); err != nil {
			if apierrors.IsNotFound(err) {
				missing = append(missing, ref)
				continue
			}
			errs = append(errs, err)
			continue
		}
	}
	if len(errs) > 0 {
		return missing, errors.Join(errs...)
	}
	return missing, nil
}

func (i *Inventory) removeStaleDeploymentFinalizers(ctx context.Context, deploymentName string) error {
	activeControllerNames := i.activeControllerNames()

	objMeta, err := i.opClient.GetObjectMeta()
	if err != nil {
		return fmt.Errorf("could not get operator object metadata: %w", err)
	}
	suffix := controller.InstanceNameSuffix("Deployment", deploymentName)
	for _, finalizer := range objMeta.Finalizers {
		if !strings.Contains(finalizer, ".operator.openshift.io/") {
			continue
		}
		idx := strings.LastIndex(finalizer, "/")
		controllerName := finalizer[idx+1:]
		if !strings.HasSuffix(controllerName, suffix) || activeControllerNames.Has(controllerName) {
			continue
		}
		if err := v1helpers.RemoveFinalizer(ctx, i.opClient, controllerName); err != nil {
			return err
		}
	}
	return nil
}

func (i *Inventory) clientForRef(ref configv1.ObjectReference) (dynamic.ResourceInterface, error) {
	gvrs, err := i.restMapper.ResourcesFor(schema.GroupVersionResource{Group: ref.Group, Resource: ref.Resource})
	if err != nil {
		return nil, err
	}
	if len(gvrs) == 0 {
		return nil, fmt.Errorf("no resources found for %s.%s", ref.Resource, ref.Group)
	}
	ns := ref.Namespace
	if ns == "" {
		return i.dynClient.Resource(gvrs[0]), nil
	}
	return i.dynClient.Resource(gvrs[0]).Namespace(ns), nil
}

func (i *Inventory) applyInventory(ctx context.Context, cmApplyConfig *v2.ConfigMapApplyConfiguration, refs []configv1.ObjectReference) error {
	inventoryData, err := json.Marshal(refs)
	if err != nil {
		return fmt.Errorf("failed to marshal ConfigMap %s/%s: %w", inventoryConfigMapName, i.namespace, err)
	}
	if cmApplyConfig.Data != nil && cmApplyConfig.Data[inventoryConfigMapKey] == string(inventoryData) {
		return nil
	}
	cmApplyConfig = cmApplyConfig.WithData(map[string]string{inventoryConfigMapKey: string(inventoryData)})
	_, err = i.corev1Client.ConfigMaps(i.namespace).Apply(ctx, cmApplyConfig, metav1.ApplyOptions{Force: true, FieldManager: i.fieldManager})
	return err
}

func sortedInventory(i inventory) []configv1.ObjectReference {
	return slices.SortedFunc(maps.Keys(i), func(a configv1.ObjectReference, b configv1.ObjectReference) int {
		return cmp.Or(
			cmp.Compare(a.Group, b.Group),
			cmp.Compare(a.Resource, b.Resource),
			cmp.Compare(a.Namespace, b.Namespace),
			cmp.Compare(a.Name, b.Name),
		)
	})
}

func (i *Inventory) getExistingInventory(ctx context.Context) (*v2.ConfigMapApplyConfiguration, inventory, error) {
	existingInventory := sets.New[configv1.ObjectReference]()

	cm, err := i.corev1Client.ConfigMaps(i.namespace).Get(ctx, inventoryConfigMapName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return v2.ConfigMap(inventoryConfigMapName, i.namespace), existingInventory, nil
		}
		return nil, nil, fmt.Errorf("failed to get inventory ConfigMap %s/%s: %w", inventoryConfigMapName, i.namespace, err)
	}

	cmApplyConfig, err := v2.ExtractConfigMap(cm, i.fieldManager)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to extract ConfigMap: %w", err)
	}

	if existingInventoryData, ok := cm.Data[inventoryConfigMapKey]; ok {
		var existingRefs []configv1.ObjectReference
		if err := json.Unmarshal([]byte(existingInventoryData), &existingRefs); err != nil {
			return nil, nil, fmt.Errorf("failed to unmarshal ConfigMap %s/%s: %w", inventoryConfigMapName, i.namespace, err)
		}
		for _, existingRef := range existingRefs {
			existingInventory.Insert(existingRef)
		}
	}
	return cmApplyConfig, existingInventory, nil
}
