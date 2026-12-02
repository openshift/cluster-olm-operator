package controller

import (
	"context"
	"fmt"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	ocv1 "github.com/operator-framework/operator-controller/api/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestCleanupUninventoriedLegacyObjects(t *testing.T) {
	catalogs := ocv1.GroupVersion.WithResource("clustercatalogs")
	bindings := rbacv1.SchemeGroupVersion.WithResource("clusterrolebindings")
	roles := rbacv1.SchemeGroupVersion.WithResource("clusterroles")
	type objectKey struct {
		resource schema.GroupVersionResource
		name     string
	}
	catalog := objectKey{catalogs, "openshift-redhat-marketplace"}
	replacement := objectKey{bindings, "operator-controller-cluster-admin-rolebinding"}
	oldRBAC := []objectKey{
		{bindings, "operator-controller-manager-rolebinding"},
		{roles, "operator-controller-manager-role"},
	}
	legacy := append([]objectKey{catalog}, oldRBAC...)
	allRBAC := append([]objectKey{replacement}, oldRBAC...)
	allObjects := append([]objectKey{catalog}, allRBAC...)
	allDeletes := []string{
		"clustercatalogs/openshift-redhat-marketplace",
		"clusterrolebindings/operator-controller-manager-rolebinding",
		"clusterroles/operator-controller-manager-role",
	}
	pendingCatalog := []objectKey{catalog, replacement}
	for _, tc := range []struct {
		name                         string
		objects                      []objectKey
		reactorVerb, reactorResource string
		reaction                     clienttesting.ReactionFunc
		wantError                    string
		wantDeletes                  []string
		wantRetained                 []objectKey
	}{
		{name: "existing legacy objects", objects: allObjects, wantDeletes: allDeletes, wantRetained: []objectKey{replacement}},
		{name: "replacement binding absent", objects: legacy, wantDeletes: allDeletes},
		{name: "already absent", objects: []objectKey{replacement}, wantDeletes: allDeletes, wantRetained: []objectKey{replacement}},
		{name: "delete forbidden", objects: allObjects,
			reactorVerb: "delete", reactorResource: "clustercatalogs",
			reaction: func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(catalogs.GroupResource(), catalog.name, fmt.Errorf("denied"))
			},
			wantError: "denied", wantDeletes: allDeletes, wantRetained: pendingCatalog},
		{name: "finalizing", objects: allObjects,
			reactorVerb: "delete", reactorResource: "clustercatalogs",
			reaction:    func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, nil },
			wantDeletes: allDeletes, wantRetained: pendingCatalog},
		{name: "no prerequisite GETs", objects: allObjects,
			reactorVerb: "get", reactorResource: "*",
			reaction: func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, fmt.Errorf("binding check failed")
			},
			wantDeletes: allDeletes, wantRetained: []objectKey{replacement}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			object := func(apiVersion, kind, name string) *unstructured.Unstructured {
				return &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": apiVersion, "kind": kind, "metadata": map[string]interface{}{"name": name}}}
			}
			objects := make([]runtime.Object, 0, 1+len(tc.objects))
			objects = append(objects, object(ocv1.GroupVersion.String(), "ClusterCatalog", "user-created"))
			kinds := map[schema.GroupVersionResource]string{catalogs: "ClusterCatalog", bindings: "ClusterRoleBinding", roles: "ClusterRole"}
			for _, key := range tc.objects {
				objects = append(objects, object(key.resource.GroupVersion().String(), kinds[key.resource], key.name))
			}
			client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), objects...)
			if tc.reaction != nil {
				client.PrependReactor(tc.reactorVerb, tc.reactorResource, tc.reaction)
			}
			err := cleanupUninventoriedLegacyObjects(context.Background(), client, nil)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
			var deletes []string
			for _, action := range client.Actions() {
				require.Equal(t, "delete", action.GetVerb(), "cleanup must not depend on replacement objects")
				if action.GetVerb() == "delete" {
					deletion := action.(clienttesting.DeleteAction)
					deletes = append(deletes, deletion.GetResource().Resource+"/"+deletion.GetName())
					require.Nil(t, deletion.GetDeleteOptions().Preconditions)
				}
			}
			require.ElementsMatch(t, tc.wantDeletes, deletes)
			for _, key := range tc.wantRetained {
				_, err := client.Tracker().Get(key.resource, "", key.name)
				require.NoError(t, err, "expected %s/%s to remain", key.resource.Resource, key.name)
			}
			_, err = client.Tracker().Get(catalogs, "", "user-created")
			require.NoError(t, err)
		})
	}
}

func TestDeleteLegacyObjectsNamespaceScope(t *testing.T) {
	catalogs := ocv1.GroupVersion.WithResource("clustercatalogs")
	configMaps := corev1.SchemeGroupVersion.WithResource("configmaps")
	objects := map[schema.GroupVersionResource][]types.NamespacedName{
		catalogs:   {{Name: "legacy-catalog"}},
		configMaps: {{Namespace: "old-namespace", Name: "legacy-config"}},
	}
	catalog := &ocv1.ClusterCatalog{ObjectMeta: metav1.ObjectMeta{Name: "legacy-catalog"}}
	old := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "legacy-config", Namespace: "old-namespace"}}
	other := old.DeepCopy()
	other.Namespace = "other-namespace"
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, ocv1.AddToScheme(scheme))
	client := dynamicfake.NewSimpleDynamicClient(scheme, catalog, old, other)
	require.NoError(t, deleteLegacyObjects(context.Background(), client, objects, nil))
	require.Len(t, client.Actions(), 2)
	for _, action := range client.Actions() {
		deletion := action.(clienttesting.DeleteAction)
		if deletion.GetResource() == configMaps {
			require.Equal(t, "old-namespace", deletion.GetNamespace())
		} else {
			require.Empty(t, deletion.GetNamespace())
		}
	}
	_, err := client.Resource(configMaps).Namespace("old-namespace").Get(context.Background(), "legacy-config", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
	_, err = client.Resource(catalogs).Get(context.Background(), "legacy-catalog", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
	_, err = client.Resource(configMaps).Namespace("other-namespace").Get(context.Background(), "legacy-config", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, deleteLegacyObjects(context.Background(), client, objects, nil), "already absent objects remain a success")
}

func TestDeleteLegacyObjectsProtectsRenderedIdentities(t *testing.T) {
	for _, tc := range []struct {
		name, version string
		rendered      configv1.ObjectReference
		wantDelete    bool
	}{
		{name: "current identity", version: "v1", rendered: configv1.ObjectReference{Group: "example.io", Resource: "widgets", Namespace: "operands", Name: "legacy"}},
		{name: "API version change", version: "v2", rendered: configv1.ObjectReference{Group: "example.io", Resource: "widgets", Namespace: "operands", Name: "legacy"}},
		{name: "different namespace", version: "v1", rendered: configv1.ObjectReference{Group: "example.io", Resource: "widgets", Namespace: "other", Name: "legacy"}, wantDelete: true},
		{name: "different name", version: "v1", rendered: configv1.ObjectReference{Group: "example.io", Resource: "widgets", Namespace: "operands", Name: "current"}, wantDelete: true},
		{name: "different group", version: "v1", rendered: configv1.ObjectReference{Group: "other.io", Resource: "widgets", Namespace: "operands", Name: "legacy"}, wantDelete: true},
		{name: "different resource", version: "v1", rendered: configv1.ObjectReference{Group: "example.io", Resource: "others", Namespace: "operands", Name: "legacy"}, wantDelete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource := schema.GroupVersionResource{Group: "example.io", Version: tc.version, Resource: "widgets"}
			obj := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": resource.GroupVersion().String(), "kind": "Widget", "metadata": map[string]interface{}{"namespace": "operands", "name": "legacy"}}}
			client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
			candidates := map[schema.GroupVersionResource][]types.NamespacedName{resource: {{Namespace: "operands", Name: "legacy"}}}
			rendered := map[configv1.ObjectReference]struct{}{tc.rendered: {}}
			require.NoError(t, deleteLegacyObjects(context.Background(), client, candidates, rendered))
			if tc.wantDelete {
				require.Len(t, client.Actions(), 1)
				require.Equal(t, "delete", client.Actions()[0].GetVerb())
			} else {
				require.Empty(t, client.Actions(), "rendered objects must never be sent to DELETE")
			}
		})
	}
}
