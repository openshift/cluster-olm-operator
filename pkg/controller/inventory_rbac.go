package controller

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Permissions follow namespaces discovered in the render, without an allowlist.
// These supplemental manifests enter the same inventory as the chart objects;
// their retirement is ordered after objects needing these permissions.
func writeInventoryRBAC(dir string) error {
	namespaces := map[string]bool{}
	if err := WalkYAMLManifestsDir(dir, func(_ string, obj *unstructured.Unstructured, _ []byte) error {
		ns := obj.GetNamespace()
		if obj.GetAPIVersion() == "v1" && obj.GetKind() == "Namespace" {
			ns = obj.GetName()
		}
		if ns != "" {
			namespaces[ns] = true
		}
		return nil
	}); err != nil {
		return err
	}
	for ns := range namespaces {
		name := "cluster-olm-operator-pruning"
		role := rbacv1.Role{TypeMeta: metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "Role"}, ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"configmaps", "secrets"}, Verbs: []string{"delete"}},
			{APIGroups: []string{"monitoring.coreos.com"}, Resources: []string{"servicemonitors"}, Verbs: []string{"delete"}},
		}}
		binding := rbacv1.RoleBinding{TypeMeta: metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "RoleBinding"}, ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "cluster-olm-operator", Namespace: InventoryNamespace}}}
		for i, obj := range []interface{}{role, binding} {
			data, err := json.Marshal(obj)
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("zz-inventory-rbac-%s-%d.yaml", ns, i)), data, 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}
