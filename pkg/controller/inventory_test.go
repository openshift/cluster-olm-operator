package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/openshift/cluster-olm-operator/pkg/clients"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func inventoryRef(group, resource, namespace, name string) InventoryResource {
	return InventoryResource{Resource: schema.GroupVersionResource{Group: group, Version: "v1", Resource: resource}, Namespace: namespace, Name: name}
}
func liveInventoryObject(r InventoryResource, kind string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": r.Resource.GroupVersion().String(), "kind": kind, "metadata": map[string]interface{}{"name": r.Name, "namespace": r.Namespace, "uid": "original"}}}
}

func TestInventoryWriteAheadCompactionAndRollback(t *testing.T) {
	ctx := context.Background()
	kube := kubefake.NewSimpleClientset()
	cms := kube.CoreV1().ConfigMaps(InventoryNamespace)
	a := inventoryRef("", "services", "oldspace", "a")
	b := inventoryRef("example.io", "widgets", "newspace", "b")
	c := inventoryRef("", "secrets", "newspace", "c")
	for _, desired := range [][]InventoryResource{{a}, {b}, {c}, {a}} {
		revision, err := PrepareInventory(ctx, cms, desired)
		require.NoError(t, err)
		cm, err := cms.Get(ctx, InventoryName, metav1.GetOptions{})
		require.NoError(t, err)
		current, revisions, err := decodeInventory(cm)
		require.NoError(t, err)
		require.Equal(t, revision, current)
		require.LessOrEqual(t, len(revisions), 2)
		require.Equal(t, desired, revisions[current])
	}
	cm, err := cms.Get(ctx, InventoryName, metav1.GetOptions{})
	require.NoError(t, err)
	_, revisions, err := decodeInventory(cm)
	require.NoError(t, err)
	all := make([]InventoryResource, 0, len(revisions)+1)
	for _, objects := range revisions {
		all = append(all, objects...)
	}
	require.ElementsMatch(t, []InventoryResource{a, b, c}, all, "interrupted revisions must survive subsequent prepares and rollback")
	before := cm.DeepCopy()
	_, err = PrepareInventory(ctx, cms, []InventoryResource{a})
	require.NoError(t, err)
	cm, err = cms.Get(ctx, InventoryName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, before.Data, cm.Data)
	_, err = PrepareInventory(ctx, cms, nil)
	require.ErrorContains(t, err, "incomplete render")
}

func TestInventoryDeletesRecordedObjectsWithoutListsOrScopeAllowlist(t *testing.T) {
	ctx := context.Background()
	kube := kubefake.NewSimpleClientset()
	cms := kube.CoreV1().ConfigMaps(InventoryNamespace)
	old := inventoryRef("new.example.io", "widgets", "previously-unknown-namespace", "obsolete")
	_, err := PrepareInventory(ctx, cms, []InventoryResource{old})
	require.NoError(t, err)
	revision, err := PrepareInventory(ctx, cms, []InventoryResource{})
	require.NoError(t, err)
	obj := liveInventoryObject(old, "Widget")
	user := obj.DeepCopy()
	user.SetName("user-created")
	dynamic := fake.NewSimpleDynamicClient(runtime.NewScheme(), obj, user)
	dynamic.PrependReactor("delete", "widgets", func(action ktesting.Action) (bool, runtime.Object, error) {
		require.Equal(t, obj.GetUID(), *action.(ktesting.DeleteAction).GetDeleteOptions().Preconditions.UID)
		require.Nil(t, action.(ktesting.DeleteAction).GetDeleteOptions().Preconditions.ResourceVersion)
		return false, nil, nil
	})
	c := inventoryController{revision: revision, configMaps: cms, client: dynamic, ready: func() bool { return true }}
	pending, err := c.reconcile(ctx)
	require.NoError(t, err)
	require.True(t, pending)
	cm, err := cms.Get(ctx, InventoryName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, cm.Data, 3, "history survives DELETE acceptance")
	pending, err = c.reconcile(ctx)
	require.NoError(t, err)
	require.False(t, pending)
	cm, err = cms.Get(ctx, InventoryName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, cm.Data, 2)
	_, err = dynamic.Resource(old.Resource).Namespace(old.Namespace).Get(ctx, "user-created", metav1.GetOptions{})
	require.NoError(t, err)
	for _, action := range dynamic.Actions() {
		require.NotEqual(t, "list", action.GetVerb())
	}
}

func TestInventoryBootstrapAndVersionTransition(t *testing.T) {
	ctx := context.Background()
	kube := kubefake.NewSimpleClientset()
	cms := kube.CoreV1().ConfigMaps(InventoryNamespace)
	ref := inventoryRef("example.io", "widgets", "operands", "current")
	revision, err := PrepareInventory(ctx, cms, []InventoryResource{ref})
	require.NoError(t, err)
	dynamic := fake.NewSimpleDynamicClient(runtime.NewScheme(), liveInventoryObject(inventoryRef("example.io", "widgets", "operands", "untracked"), "Widget"))
	c := inventoryController{revision: revision, configMaps: cms, client: dynamic, ready: func() bool { return true }}
	pending, err := c.reconcile(ctx)
	require.NoError(t, err)
	require.False(t, pending)
	require.Empty(t, dynamic.Actions())
	ref.Resource.Version = "v2"
	c.revision, err = PrepareInventory(ctx, cms, []InventoryResource{ref})
	require.NoError(t, err)
	pending, err = c.reconcile(ctx)
	require.NoError(t, err)
	require.False(t, pending)
	require.Empty(t, dynamic.Actions(), "API-version changes do not retire an identity")
}

func TestInventoryApplyAndFinalizerBarriers(t *testing.T) {
	for _, terminating := range []bool{false, true} {
		t.Run(fmt.Sprintf("already deleting=%t", terminating), func(t *testing.T) {
			ctx := context.Background()
			kube := kubefake.NewSimpleClientset()
			cms := kube.CoreV1().ConfigMaps(InventoryNamespace)
			catalog := inventoryRef("olm.operatorframework.io", "clustercatalogs", "", "old")
			deployment := inventoryRef("apps", "deployments", "oldspace", "old")
			_, err := PrepareInventory(ctx, cms, []InventoryResource{catalog, deployment})
			require.NoError(t, err)
			next := inventoryRef("apps", "deployments", "newspace", "replacement")
			revision, err := PrepareInventory(ctx, cms, []InventoryResource{next})
			require.NoError(t, err)
			cat := liveInventoryObject(catalog, "ClusterCatalog")
			cat.SetFinalizers([]string{"test/finalizer"})
			if terminating {
				now := metav1.Now()
				cat.SetDeletionTimestamp(&now)
			}
			dynamic := fake.NewSimpleDynamicClient(runtime.NewScheme(), cat, liveInventoryObject(deployment, "Deployment"))
			dynamic.PrependReactor("delete", "clustercatalogs", func(ktesting.Action) (bool, runtime.Object, error) {
				now := metav1.Now()
				cat.SetDeletionTimestamp(&now)
				require.NoError(t, dynamic.Tracker().Update(catalog.Resource, cat, ""))
				return true, nil, nil
			})
			barrier := &ApplyBarrier{}
			complete := barrier.track("replacement apply")
			c := inventoryController{revision: revision, configMaps: cms, client: dynamic, ready: barrier.Ready}
			pending, err := c.reconcile(ctx)
			require.NoError(t, err)
			require.True(t, pending)
			require.Empty(t, dynamic.Actions())
			complete()
			for i := 0; i < 2; i++ {
				pending, err = c.reconcile(ctx)
				require.NoError(t, err)
				require.True(t, pending)
			}
			_, err = dynamic.Resource(deployment.Resource).Namespace(deployment.Namespace).Get(ctx, deployment.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.NoError(t, dynamic.Tracker().Delete(catalog.Resource, "", catalog.Name))
			pending, err = c.reconcile(ctx)
			require.NoError(t, err)
			require.True(t, pending)
			_, err = dynamic.Resource(deployment.Resource).Namespace(deployment.Namespace).Get(ctx, deployment.Name, metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err))
			// A restarted controller reconstructs pending work from the ConfigMap.
			restarted := inventoryController{revision: revision, configMaps: cms, client: dynamic, ready: func() bool { return true }}
			pending, err = restarted.reconcile(ctx)
			require.NoError(t, err)
			require.False(t, pending)
		})
	}
}

func TestInventoryCorruptionAndAPIErrorsPreserveHistory(t *testing.T) {
	ctx := context.Background()
	for _, corrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("corrupt=%t", corrupt), func(t *testing.T) {
			kube := kubefake.NewSimpleClientset()
			cms := kube.CoreV1().ConfigMaps(InventoryNamespace)
			ref := inventoryRef("", "services", "operands", "old")
			_, err := PrepareInventory(ctx, cms, []InventoryResource{ref})
			require.NoError(t, err)
			revision, err := PrepareInventory(ctx, cms, []InventoryResource{})
			require.NoError(t, err)
			cm, err := cms.Get(ctx, InventoryName, metav1.GetOptions{})
			require.NoError(t, err)
			if corrupt {
				cm.Data[revision] = "invalid"
				_, err = cms.Update(ctx, cm, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			before := cm.DeepCopy()
			dynamic := fake.NewSimpleDynamicClient(runtime.NewScheme(), liveInventoryObject(ref, "Service"))
			dynamic.PrependReactor("delete", "services", func(ktesting.Action) (bool, runtime.Object, error) { return true, nil, fmt.Errorf("delete forbidden") })
			c := inventoryController{revision: revision, configMaps: cms, client: dynamic, ready: func() bool { return true }}
			_, err = c.reconcile(ctx)
			require.Error(t, err)
			after, err := cms.Get(ctx, InventoryName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, before.Data, after.Data)
			if corrupt {
				require.Empty(t, dynamic.Actions())
				_, err = PrepareInventory(ctx, cms, []InventoryResource{})
				require.Error(t, err)
			}
		})
	}
}

func TestInventoryRetentionAndStaleController(t *testing.T) {
	ctx := context.Background()
	kube := kubefake.NewSimpleClientset()
	cms := kube.CoreV1().ConfigMaps(InventoryNamespace)
	keep := []InventoryResource{inventoryRef("", "namespaces", "", "old"), inventoryRef("apiextensions.k8s.io", "customresourcedefinitions", "", "widgets.example.io")}
	old, err := PrepareInventory(ctx, cms, keep)
	require.NoError(t, err)
	revision, err := PrepareInventory(ctx, cms, []InventoryResource{})
	require.NoError(t, err)
	dynamic := fake.NewSimpleDynamicClient(runtime.NewScheme())
	c := inventoryController{revision: old, configMaps: cms, client: dynamic, ready: func() bool { return true }}
	_, err = c.reconcile(ctx)
	require.ErrorContains(t, err, "stale render")
	require.Empty(t, dynamic.Actions())
	c.revision = revision
	pending, err := c.reconcile(ctx)
	require.NoError(t, err)
	require.False(t, pending)
	require.Empty(t, dynamic.Actions())
	c.managed = func() (bool, error) { return false, nil }
	kube.ClearActions()
	require.NoError(t, c.sync(ctx, nil))
	require.Empty(t, kube.Actions())
}

func TestRevisionHashStableAndInventoryValidation(t *testing.T) {
	a := inventoryRef("", "services", "ns", "a")
	b := inventoryRef("", "services", "ns", "b")
	x, _, err := encodeRevision([]InventoryResource{a, b})
	require.NoError(t, err)
	y, _, err := encodeRevision([]InventoryResource{b, a})
	require.NoError(t, err)
	require.Equal(t, x, y)
	_, _, err = encodeRevision([]InventoryResource{a, a})
	require.ErrorContains(t, err, "duplicate")
	_, _, err = encodeRevision([]InventoryResource{inventoryRef("", "configmaps", InventoryNamespace, InventoryName)})
	require.ErrorContains(t, err, "itself")
	invalid, _ := json.Marshal([]InventoryResource{a})
	_, _, err = decodeInventory(&corev1.ConfigMap{Data: map[string]string{"current": "revision-wrong", "revision-wrong": string(invalid)}})
	require.ErrorContains(t, err, "checksum")
}

func TestInventoryPrepareRetriesConflictWithoutLosingPendingWork(t *testing.T) {
	ctx := context.Background()
	kube := kubefake.NewSimpleClientset()
	cms := kube.CoreV1().ConfigMaps(InventoryNamespace)
	a := inventoryRef("", "services", "ns", "a")
	b := inventoryRef("", "services", "ns", "b")
	_, err := PrepareInventory(ctx, cms, []InventoryResource{a})
	require.NoError(t, err)
	conflicts := 0
	kube.PrependReactor("update", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) {
		if conflicts == 0 {
			conflicts++
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, InventoryName, fmt.Errorf("concurrent update"))
		}
		return false, nil, nil
	})
	_, err = PrepareInventory(ctx, cms, []InventoryResource{b})
	require.NoError(t, err)
	require.Equal(t, 1, conflicts)
	cm, err := cms.Get(ctx, InventoryName, metav1.GetOptions{})
	require.NoError(t, err)
	_, revisions, err := decodeInventory(cm)
	require.NoError(t, err)
	all := make([]InventoryResource, 0, len(revisions)+1)
	for _, objects := range revisions {
		all = append(all, objects...)
	}
	require.ElementsMatch(t, []InventoryResource{a, b}, all)
}

func TestInventoryRevisionChangeDuringDeleteAndCompaction(t *testing.T) {
	ctx := context.Background()
	kube := kubefake.NewSimpleClientset()
	cms := kube.CoreV1().ConfigMaps(InventoryNamespace)
	ref := inventoryRef("", "services", "ns", "old")
	_, err := PrepareInventory(ctx, cms, []InventoryResource{ref})
	require.NoError(t, err)
	revision, err := PrepareInventory(ctx, cms, []InventoryResource{})
	require.NoError(t, err)
	dynamic := fake.NewSimpleDynamicClient(runtime.NewScheme(), liveInventoryObject(ref, "Service"))
	dynamic.PrependReactor("get", "services", func(ktesting.Action) (bool, runtime.Object, error) {
		_, prepareErr := PrepareInventory(ctx, cms, []InventoryResource{ref})
		require.NoError(t, prepareErr)
		return false, nil, nil
	})
	c := inventoryController{revision: revision, configMaps: cms, client: dynamic, ready: func() bool { return true }}
	_, err = c.reconcile(ctx)
	require.ErrorContains(t, err, "inventory changed")
	for _, action := range dynamic.Actions() {
		require.NotEqual(t, "delete", action.GetVerb())
	}
	// A resourceVersion conflict during compaction must retain history.
	revision, err = PrepareInventory(ctx, cms, []InventoryResource{})
	require.NoError(t, err)
	c.revision = revision
	c.client = fake.NewSimpleDynamicClient(runtime.NewScheme())
	before, err := cms.Get(ctx, InventoryName, metav1.GetOptions{})
	require.NoError(t, err)
	kube.PrependReactor("update", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, InventoryName, fmt.Errorf("changed"))
	})
	_, err = c.reconcile(ctx)
	require.True(t, apierrors.IsConflict(err))
	after, err := cms.Get(ctx, InventoryName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, before.Data, after.Data)
}

func TestInventoryUsesServedVersionAndRetainsDiscoveryFailures(t *testing.T) {
	ctx := context.Background()
	kube := kubefake.NewSimpleClientset()
	cms := kube.CoreV1().ConfigMaps(InventoryNamespace)
	ref := inventoryRef("example.io", "widgets", "ns", "old")
	ref.Resource.Version = "v1beta1"
	_, err := PrepareInventory(ctx, cms, []InventoryResource{ref})
	require.NoError(t, err)
	revision, err := PrepareInventory(ctx, cms, []InventoryResource{})
	require.NoError(t, err)
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "example.io", Version: "v1"}})
	c := inventoryController{revision: revision, configMaps: cms, mapper: mapper, client: fake.NewSimpleDynamicClient(runtime.NewScheme()), ready: func() bool { return true }}
	_, err = c.reconcile(ctx)
	require.Error(t, err, "unavailable API must not be interpreted as object absence")
	cm, err := cms.Get(ctx, InventoryName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, cm.Data, 3)
	mapper.AddSpecific(schema.GroupVersionKind{Group: "example.io", Version: "v1", Kind: "Widget"}, schema.GroupVersionResource{Group: "example.io", Version: "v1", Resource: "widgets"}, schema.GroupVersionResource{Group: "example.io", Version: "v1", Resource: "widget"}, meta.RESTScopeNamespace)
	served := ref
	served.Resource.Version = "v1"
	dynamic := fake.NewSimpleDynamicClient(runtime.NewScheme(), liveInventoryObject(served, "Widget"))
	c.client = dynamic
	pending, err := c.reconcile(ctx)
	require.NoError(t, err)
	require.True(t, pending)
	for _, action := range dynamic.Actions() {
		require.Equal(t, "v1", action.GetResource().Version)
	}
}

func TestFailedRenderCannotPublishPartialInventory(t *testing.T) {
	b := Builder{Assets: t.TempDir(), Clients: &clients.Clients{}, Inventory: []InventoryResource{inventoryRef("", "services", "ns", "previous")}}
	_, _, _, _, err := b.BuildControllers("missing-chart")
	require.Error(t, err)
	require.Nil(t, b.Inventory)
}
