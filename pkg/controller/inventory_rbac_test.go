package controller

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestInventoryPermissionsDiscoverRenderedNamespaces(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "service.yaml"), []byte("apiVersion: v1\nkind: Service\nmetadata:\n  name: example\n  namespace: a-new-upstream-namespace\n"), 0o600))
	require.NoError(t, writeInventoryRBAC(dir))
	roles, bindings := 0, 0
	require.NoError(t, WalkYAMLManifestsDir(dir, func(_ string, obj *unstructured.Unstructured, data []byte) error {
		switch obj.GetKind() {
		case "Role":
			roles++
			var role rbacv1.Role
			require.NoError(t, json.Unmarshal(data, &role))
			require.Equal(t, "a-new-upstream-namespace", role.Namespace)
			require.Equal(t, []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps", "secrets"}, Verbs: []string{"delete"}}, {APIGroups: []string{"monitoring.coreos.com"}, Resources: []string{"servicemonitors"}, Verbs: []string{"delete"}}}, role.Rules)
		case "RoleBinding":
			bindings++
			var binding rbacv1.RoleBinding
			require.NoError(t, json.Unmarshal(data, &binding))
			require.Equal(t, "a-new-upstream-namespace", binding.Namespace)
			require.Equal(t, "Role", binding.RoleRef.Kind)
			require.Equal(t, InventoryNamespace, binding.Subjects[0].Namespace)
		}
		return nil
	}))
	require.Equal(t, 1, roles)
	require.Equal(t, 1, bindings)
}
