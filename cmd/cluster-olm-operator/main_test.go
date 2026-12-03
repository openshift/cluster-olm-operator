package main

import (
	"context"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/klog/v2"

	"github.com/openshift/cluster-olm-operator/pkg/clients"
)

const (
	testNamespace      = "openshift-operator-controller"
	testServiceAccount = "object-controller-controller-manager"
)

func namespaceObj(name string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func serviceAccountObj(namespace, name string) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
}

func clusterRoleBindingObj(name string) *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

// allowSARReactor makes every SubjectAccessReview create return Allowed=true.
func allowSARReactor(client *fake.Clientset) {
	client.PrependReactor("create", "subjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		sar := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		sar.Status.Allowed = true
		return true, sar, nil
	})
}

func TestObjectControllerRendered(t *testing.T) {
	saRef := configv1.ObjectReference{Resource: "serviceaccounts", Namespace: testNamespace, Name: objectControllerServiceAccount}

	t.Run("true when the ServiceAccount was rendered", func(t *testing.T) {
		related := []configv1.ObjectReference{
			{Resource: "deployments", Namespace: testNamespace, Name: "operator-controller-controller-manager"},
			saRef,
		}
		assert.True(t, objectControllerRendered(related))
	})

	t.Run("false when nothing was rendered for it (older operator-controller image)", func(t *testing.T) {
		related := []configv1.ObjectReference{
			{Resource: "serviceaccounts", Namespace: testNamespace, Name: "operator-controller-controller-manager"},
		}
		assert.False(t, objectControllerRendered(related))
	})

	t.Run("false when name matches but the resource is not a ServiceAccount", func(t *testing.T) {
		related := []configv1.ObjectReference{
			{Resource: "deployments", Namespace: testNamespace, Name: objectControllerServiceAccount},
		}
		assert.False(t, objectControllerRendered(related))
	})

	t.Run("false when the namespace differs", func(t *testing.T) {
		related := []configv1.ObjectReference{
			{Resource: "serviceaccounts", Namespace: "somewhere-else", Name: objectControllerServiceAccount},
		}
		assert.False(t, objectControllerRendered(related))
	})
}

func TestWaitForComponentResources(t *testing.T) {
	t.Run("returns nil when namespace and ServiceAccount already exist", func(t *testing.T) {
		client := fake.NewClientset(
			namespaceObj(testNamespace),
			serviceAccountObj(testNamespace, testServiceAccount),
		)

		err := waitForComponentResources(context.Background(), &clients.Clients{KubeClient: client}, testServiceAccount, klog.Background())
		require.NoError(t, err)
	})

	t.Run("errors when the ServiceAccount never appears", func(t *testing.T) {
		// Namespace exists but the SA does not; the SA poll should give up when the context expires.
		client := fake.NewClientset(namespaceObj(testNamespace))

		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()

		err := waitForComponentResources(ctx, &clients.Clients{KubeClient: client}, testServiceAccount, klog.Background())
		require.Error(t, err)
	})
}

func TestWaitForComponentRBAC(t *testing.T) {
	t.Run("succeeds once a ClusterRoleBinding exists and SAR is allowed", func(t *testing.T) {
		crbName := objectControllerClusterAdminRoleBindingName
		client := fake.NewClientset(clusterRoleBindingObj(crbName))
		allowSARReactor(client)

		err := waitForComponentRBAC(context.Background(), &clients.Clients{KubeClient: client}, testServiceAccount, crbName, klog.Background())
		require.NoError(t, err)
	})

	t.Run("errors when no ClusterRoleBinding ever appears", func(t *testing.T) {
		client := fake.NewClientset()
		allowSARReactor(client)

		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()

		err := waitForComponentRBAC(ctx, &clients.Clients{KubeClient: client}, testServiceAccount, objectControllerClusterAdminRoleBindingName, klog.Background())
		require.Error(t, err)
	})

	t.Run("keeps polling until SAR becomes allowed", func(t *testing.T) {
		crbName := objectControllerClusterAdminRoleBindingName
		client := fake.NewClientset(clusterRoleBindingObj(crbName))

		var calls int
		client.PrependReactor("create", "subjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
			sar := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
			calls++
			// Deny the first evaluation, allow afterwards, to exercise the propagation poll.
			sar.Status.Allowed = calls > 1
			return true, sar, nil
		})

		err := waitForComponentRBAC(context.Background(), &clients.Clients{KubeClient: client}, testServiceAccount, crbName, klog.Background())
		require.NoError(t, err)
		assert.GreaterOrEqual(t, calls, 2)
	})
}

func TestWaitForOLMv1ComponentsRBACRequiresCurrentBinding(t *testing.T) {
	for _, tc := range []struct {
		name      string
		binding   string
		wantReady bool
	}{
		{name: "current binding", binding: operatorControllerClusterAdminRoleBindingName, wantReady: true},
		{name: "legacy GA binding", binding: "operator-controller-manager-rolebinding"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset(namespaceObj(operatorControllerNamespace), serviceAccountObj(operatorControllerNamespace, operatorControllerServiceAccount), clusterRoleBindingObj(tc.binding))
			allowSARReactor(client)
			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()
			err := waitForOLMv1ComponentsRBAC(ctx, &clients.Clients{KubeClient: client}, nil, klog.Background())
			if tc.wantReady {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				for _, action := range client.Actions() {
					require.NotEqual(t, "subjectaccessreviews", action.GetResource().Resource, "retired bindings must not advance to the authorization check")
				}
			}
		})
	}
}
