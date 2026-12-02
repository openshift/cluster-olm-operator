package controller

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/cluster-olm-operator/pkg/clients"
	"github.com/openshift/library-go/pkg/controller/controllercmd"
	"github.com/openshift/library-go/pkg/operator/events"
	ocv1 "github.com/operator-framework/operator-controller/api/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/clock"
)

func TestBuilderCleanupUsesCompleteRender(t *testing.T) {
	const catalog = `apiVersion: olm.operatorframework.io/v1
kind: ClusterCatalog
metadata:
  name: openshift-redhat-marketplace
`
	const binding = `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: operator-controller-manager-rolebinding
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: cluster-admin
`
	const role = `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: operator-controller-manager-role
rules: []
`
	allDeletes := []string{"clustercatalogs/openshift-redhat-marketplace", "clusterrolebindings/operator-controller-manager-rolebinding", "clusterroles/operator-controller-manager-role"}
	for _, tc := range []struct {
		name, catalogTemplate, operatorTemplate string
		wantError, failDelete                   bool
		wantDeletes                             []string
	}{
		{name: "all legacy objects absent", wantDeletes: allDeletes},
		{name: "catalog still rendered", catalogTemplate: catalog, wantDeletes: []string{"clusterrolebindings/operator-controller-manager-rolebinding", "clusterroles/operator-controller-manager-role"}},
		{name: "later component still renders legacy objects", operatorTemplate: catalog + "---\n" + binding + "---\n" + role},
		{name: "second chart fails rendering", catalogTemplate: catalog, operatorTemplate: "{{ missingFunction }}", wantError: true},
		{name: "second chart is invalid YAML", catalogTemplate: catalog, operatorTemplate: "apiVersion: [", wantError: true},
		{name: "second chart cannot map a resource", catalogTemplate: catalog, operatorTemplate: "apiVersion: unknown.example.io/v1\nkind: Unknown\nmetadata:\n  name: unknown\n", wantError: true},
		{name: "cleanup errors do not fail build", failDelete: true, wantDeletes: allDeletes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assets := t.TempDir()
			for component, template := range map[string]string{"catalogd": tc.catalogTemplate, "operator-controller": tc.operatorTemplate} {
				dir := filepath.Join(assets, "helm", component, "olmv1", "templates")
				require.NoError(t, os.MkdirAll(dir, 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "objects.yaml"), []byte(template), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "..", "Chart.yaml"), []byte("apiVersion: v2\nname: test\nversion: 0.0.1\n"), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "..", "values.yaml"), []byte("{}\n"), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "..", "..", "openshift.yaml"), []byte("{}\n"), 0o600))
			}
			cfg := &rest.Config{Host: "https://127.0.0.1:1"}
			cc := &controllercmd.ControllerContext{KubeConfig: cfg, ProtoKubeConfig: cfg, OperatorNamespace: "openshift-cluster-olm-operator", EventRecorder: events.NewInMemoryRecorder("test", clock.RealClock{})}
			cl, err := clients.New(cc)
			require.NoError(t, err)
			dynamic := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
			if tc.failDelete {
				dynamic.PrependReactor("delete", "clustercatalogs", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(ocv1.GroupVersion.WithResource("clustercatalogs").GroupResource(), "openshift-redhat-marketplace", nil)
				})
			}
			cl.DynamicClient = dynamic
			cl.ClusterCatalogClient = clients.NewClusterCatalogClient(dynamic)
			mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{ocv1.GroupVersion, rbacv1.SchemeGroupVersion, corev1.SchemeGroupVersion})
			mapper.Add(ocv1.GroupVersion.WithKind("ClusterCatalog"), meta.RESTScopeRoot)
			mapper.Add(rbacv1.SchemeGroupVersion.WithKind("ClusterRole"), meta.RESTScopeRoot)
			mapper.Add(rbacv1.SchemeGroupVersion.WithKind("ClusterRoleBinding"), meta.RESTScopeRoot)
			cl.RESTMapper = mapper
			b := Builder{Assets: assets, Clients: cl, ControllerContext: cc, FeatureGate: configv1.FeatureGate{}}
			_, _, _, _, err = b.BuildControllers(context.Background(), "catalogd", "operator-controller")
			if tc.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			deletes := make([]string, 0, len(dynamic.Actions()))
			for _, action := range dynamic.Actions() {
				require.Equal(t, "delete", action.GetVerb())
				d := action.(clienttesting.DeleteAction)
				deletes = append(deletes, d.GetResource().Resource+"/"+d.GetName())
			}
			require.ElementsMatch(t, tc.wantDeletes, deletes)
		})
	}
}
