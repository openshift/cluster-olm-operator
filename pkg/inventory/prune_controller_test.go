package inventory

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openshift/cluster-olm-operator/pkg/controller"
)

var (
	deploymentsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	catalogsGVR    = schema.GroupVersionResource{Group: "olm.operatorframework.io", Version: "v1beta1", Resource: "clustercatalogs"}

	currentDeploymentRef = configv1.ObjectReference{Group: "apps", Resource: "deployments", Namespace: "ns1", Name: "current-dep"}
	staleCatalogRef      = configv1.ObjectReference{Group: "olm.operatorframework.io", Resource: "clustercatalogs", Name: "stale-catalog"}
)

// newTestInventory builds an Inventory whose current manifest set contains a
// single Deployment that does not exist (so the existence gate would report it
// missing), and whose inventory ConfigMap is seeded with a single stale
// ClusterCatalog entry.
func newTestInventory(t *testing.T, opClient v1helpers.OperatorClientWithFinalizers) (*Inventory, *dynamicfake.FakeDynamicClient, *fake.Clientset) {
	t.Helper()

	scheme := runtime.NewScheme()
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		deploymentsGVR: "DeploymentList",
		catalogsGVR:    "ClusterCatalogList",
	})

	restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		deploymentsGVR.GroupVersion(),
		catalogsGVR.GroupVersion(),
	})
	restMapper.AddSpecific(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, deploymentsGVR, deploymentsGVR, meta.RESTScopeNamespace)
	restMapper.AddSpecific(schema.GroupVersionKind{Group: "olm.operatorframework.io", Version: "v1beta1", Kind: "ClusterCatalog"}, catalogsGVR, catalogsGVR, meta.RESTScopeRoot)

	seedData, err := json.Marshal([]configv1.ObjectReference{staleCatalogRef})
	require.NoError(t, err)
	kubeClient := fake.NewClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test-ns", Name: "operand-inventory"},
		Data:       map[string]string{"inventory": string(seedData)},
	})

	currentDeployment := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": "current-dep", "namespace": "ns1"},
	}}
	inv := NewInventory(
		"test-ns",
		"test",
		kubeClient.CoreV1(),
		dynClient,
		opClient,
		restMapper,
		[]controller.ObjectsController{{
			Objects: map[schema.GroupVersionResource][]*unstructured.Unstructured{
				deploymentsGVR: {currentDeployment},
			},
		}},
	)
	return &inv, dynClient, kubeClient
}

func deletedCatalogNames(t *testing.T, dynClient *dynamicfake.FakeDynamicClient) []string {
	t.Helper()
	var names []string
	for _, action := range dynClient.Actions() {
		if !action.Matches("delete", "clustercatalogs") {
			continue
		}
		names = append(names, action.(clienttesting.DeleteAction).GetName())
	}
	return names
}

func inventoryRefs(t *testing.T, kubeClient *fake.Clientset) []configv1.ObjectReference {
	t.Helper()
	cm, err := kubeClient.CoreV1().ConfigMaps("test-ns").Get(context.Background(), "operand-inventory", metav1.GetOptions{})
	require.NoError(t, err)
	var refs []configv1.ObjectReference
	require.NoError(t, json.Unmarshal([]byte(cm.Data["inventory"]), &refs))
	return refs
}

func TestPruneControllerSync(t *testing.T) {
	now := metav1.Now()

	t.Run("prunes while the CR is being deleted even when unmanaged and operands are missing", func(t *testing.T) {
		opClient := v1helpers.NewFakeOperatorClientWithObjectMeta(
			&metav1.ObjectMeta{Name: "cluster", DeletionTimestamp: &now},
			&operatorv1.OperatorSpec{ManagementState: operatorv1.Unmanaged},
			&operatorv1.OperatorStatus{},
			nil,
		)
		inv, dynClient, kubeClient := newTestInventory(t, opClient)

		c := pruneController{name: "test", inv: inv}
		require.NoError(t, c.sync(context.Background(), nil))

		assert.Equal(t, []string{"stale-catalog"}, deletedCatalogNames(t, dynClient))
		assert.Equal(t, []configv1.ObjectReference{currentDeploymentRef}, inventoryRefs(t, kubeClient))
	})

	t.Run("prunes while Removed even when operands are missing", func(t *testing.T) {
		opClient := v1helpers.NewFakeOperatorClientWithObjectMeta(
			&metav1.ObjectMeta{Name: "cluster"},
			&operatorv1.OperatorSpec{ManagementState: operatorv1.Removed},
			&operatorv1.OperatorStatus{},
			nil,
		)
		inv, dynClient, kubeClient := newTestInventory(t, opClient)

		c := pruneController{name: "test", inv: inv}
		require.NoError(t, c.sync(context.Background(), nil))

		assert.Equal(t, []string{"stale-catalog"}, deletedCatalogNames(t, dynClient))
		assert.Equal(t, []configv1.ObjectReference{currentDeploymentRef}, inventoryRefs(t, kubeClient))
	})

	t.Run("defers pruning while managed and operands are missing", func(t *testing.T) {
		opClient := v1helpers.NewFakeOperatorClientWithObjectMeta(
			&metav1.ObjectMeta{Name: "cluster"},
			&operatorv1.OperatorSpec{ManagementState: operatorv1.Managed},
			&operatorv1.OperatorStatus{},
			nil,
		)
		inv, dynClient, kubeClient := newTestInventory(t, opClient)

		c := pruneController{name: "test", inv: inv}
		require.NoError(t, c.sync(context.Background(), nil))

		assert.Empty(t, deletedCatalogNames(t, dynClient))
		assert.Equal(t, []configv1.ObjectReference{staleCatalogRef}, inventoryRefs(t, kubeClient))
	})

	t.Run("does not prune while unmanaged and the CR is not being deleted", func(t *testing.T) {
		opClient := v1helpers.NewFakeOperatorClientWithObjectMeta(
			&metav1.ObjectMeta{Name: "cluster"},
			&operatorv1.OperatorSpec{ManagementState: operatorv1.Unmanaged},
			&operatorv1.OperatorStatus{},
			nil,
		)
		inv, dynClient, kubeClient := newTestInventory(t, opClient)

		c := pruneController{name: "test", inv: inv}
		require.NoError(t, c.sync(context.Background(), nil))

		assert.Empty(t, deletedCatalogNames(t, dynClient))
		assert.Equal(t, []configv1.ObjectReference{staleCatalogRef}, inventoryRefs(t, kubeClient))
	})
}
