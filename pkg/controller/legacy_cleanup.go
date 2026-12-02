package controller

import (
	"context"
	"errors"
	"fmt"

	configv1 "github.com/openshift/api/config/v1"
	ocv1 "github.com/operator-framework/operator-controller/api/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// cleanupUninventoriedLegacyObjects removes legacy objects no longer rendered by
// the operand charts. Rendered identities always take precedence over this list.
// Keep the list across releases for skipped upgrades.
// DELETE acceptance is enough; finalizers finish asynchronously. The builder logs
// cleanup failures and returns the rendered controllers.
func cleanupUninventoriedLegacyObjects(ctx context.Context, client dynamic.Interface, renderedResources map[configv1.ObjectReference]struct{}) error {
	objects := map[schema.GroupVersionResource][]types.NamespacedName{
		ocv1.GroupVersion.WithResource("clustercatalogs"): {{Name: "openshift-redhat-marketplace"}},
		rbacv1.SchemeGroupVersion.WithResource("clusterrolebindings"): {
			{Name: "operator-controller-manager-rolebinding"},
		},
		rbacv1.SchemeGroupVersion.WithResource("clusterroles"): {{Name: "operator-controller-manager-role"}},
	}
	return deleteLegacyObjects(ctx, client, objects, renderedResources)
}

func deleteLegacyObjects(ctx context.Context, client dynamic.Interface, objects map[schema.GroupVersionResource][]types.NamespacedName, renderedResources map[configv1.ObjectReference]struct{}) error {
	var errs []error
	for resource, names := range objects {
		for _, name := range names {
			identity := configv1.ObjectReference{Group: resource.Group, Resource: resource.Resource, Namespace: name.Namespace, Name: name.Name}
			if _, present := renderedResources[identity]; present {
				continue
			}
			var resourceClient dynamic.ResourceInterface = client.Resource(resource)
			if name.Namespace != "" {
				resourceClient = client.Resource(resource).Namespace(name.Namespace)
			}
			if err := resourceClient.Delete(ctx, name.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("deleting legacy %s %s: %w", resource.Resource, name, err))
			}
		}
	}
	return errors.Join(errs...)
}
