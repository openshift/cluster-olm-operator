package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

const testSCCTimeout = 250 * time.Millisecond

// fakeOpClient returns an operator client whose CR reports the given
// management state and, if deleting, a set deletion timestamp.
func fakeOpClient(state operatorv1.ManagementState, deleting bool) v1helpers.OperatorClient {
	meta := &metav1.ObjectMeta{Name: "cluster"}
	if deleting {
		now := metav1.Now()
		meta.DeletionTimestamp = &now
	}
	return v1helpers.NewFakeOperatorClientWithObjectMeta(
		meta,
		&operatorv1.OperatorSpec{ManagementState: state},
		&operatorv1.OperatorStatus{},
		nil,
	)
}

func deploymentObj(serviceAccount, requiredSCC string) *appsv1.Deployment {
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test-ns", Name: "test-dep"},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{ServiceAccountName: serviceAccount},
			},
		},
	}
	if requiredSCC != "" {
		dep.Spec.Template.Annotations = map[string]string{"openshift.io/required-scc": requiredSCC}
	}
	return dep
}

// sarReactor lets a test control the result of SubjectAccessReview creates.
func sarReactor(client *fake.Clientset, allowed bool, err error) {
	client.PrependReactor("create", "subjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		sar := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		if err != nil {
			return true, sar, err
		}
		sar.Status.Allowed = allowed
		return true, sar, nil
	})
}

// createdSARs returns the SubjectAccessReviews the client created so far.
func createdSARs(client *fake.Clientset) []*authorizationv1.SubjectAccessReview {
	var created []*authorizationv1.SubjectAccessReview
	for _, action := range client.Actions() {
		if !action.Matches("create", "subjectaccessreviews") {
			continue
		}
		created = append(created, action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview))
	}
	return created
}

func TestRequireDeploymentSCCAuthorizationHook(t *testing.T) {
	managedSpec := &operatorv1.OperatorSpec{ManagementState: operatorv1.Managed}

	t.Run("no required SCC annotation is a no-op", func(t *testing.T) {
		client := fake.NewClientset()
		sarReactor(client, false, nil)

		hook := RequireDeploymentSCCAuthorizationHook(context.Background(), client, fakeOpClient(operatorv1.Managed, false), testSCCTimeout)
		require.NoError(t, hook(managedSpec, deploymentObj("test-sa", "")))
		assert.Empty(t, createdSARs(client), "expected no SubjectAccessReview to be created")
	})

	t.Run("existing deployment skips the authorization check", func(t *testing.T) {
		client := fake.NewClientset(deploymentObj("test-sa", "privileged"))
		sarReactor(client, false, nil)

		hook := RequireDeploymentSCCAuthorizationHook(context.Background(), client, fakeOpClient(operatorv1.Managed, false), testSCCTimeout)
		require.NoError(t, hook(managedSpec, deploymentObj("test-sa", "privileged")))
		assert.Empty(t, createdSARs(client), "expected no SubjectAccessReview to be created")
	})

	t.Run("Removed management state skips the authorization check", func(t *testing.T) {
		client := fake.NewClientset()
		sarReactor(client, false, nil)

		hook := RequireDeploymentSCCAuthorizationHook(context.Background(), client, fakeOpClient(operatorv1.Removed, false), testSCCTimeout)
		require.NoError(t, hook(&operatorv1.OperatorSpec{ManagementState: operatorv1.Removed}, deploymentObj("test-sa", "privileged")))
		assert.Empty(t, createdSARs(client), "expected no SubjectAccessReview to be created")
	})

	t.Run("CR marked for deletion skips the authorization check", func(t *testing.T) {
		client := fake.NewClientset()
		sarReactor(client, false, nil)

		hook := RequireDeploymentSCCAuthorizationHook(context.Background(), client, fakeOpClient(operatorv1.Managed, true), testSCCTimeout)
		require.NoError(t, hook(managedSpec, deploymentObj("test-sa", "privileged")))
		assert.Empty(t, createdSARs(client), "expected no SubjectAccessReview to be created")
	})

	t.Run("allowed service account passes after waiting", func(t *testing.T) {
		client := fake.NewClientset()
		sarReactor(client, true, nil)

		hook := RequireDeploymentSCCAuthorizationHook(context.Background(), client, fakeOpClient(operatorv1.Managed, false), testSCCTimeout)
		require.NoError(t, hook(managedSpec, deploymentObj("test-sa", "privileged")))
		created := createdSARs(client)
		require.Len(t, created, 1)
	})

	t.Run("persistent denial blocks until the timeout, then errors", func(t *testing.T) {
		client := fake.NewClientset()
		sarReactor(client, false, nil)

		hook := RequireDeploymentSCCAuthorizationHook(context.Background(), client, fakeOpClient(operatorv1.Managed, false), testSCCTimeout)
		start := time.Now()
		err := hook(managedSpec, deploymentObj("test-sa", "privileged"))
		elapsed := time.Since(start)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "timed out after")
		assert.GreaterOrEqual(t, elapsed, testSCCTimeout)
		assert.NotEmpty(t, createdSARs(client))
	})

	t.Run("SubjectAccessReview create failure is returned", func(t *testing.T) {
		client := fake.NewClientset()
		sarReactor(client, false, errors.New("api server unavailable"))

		hook := RequireDeploymentSCCAuthorizationHook(context.Background(), client, fakeOpClient(operatorv1.Managed, false), testSCCTimeout)
		err := hook(managedSpec, deploymentObj("test-sa", "privileged"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "api server unavailable")
	})

	t.Run("defaults to the default service account", func(t *testing.T) {
		client := fake.NewClientset()
		sarReactor(client, true, nil)

		hook := RequireDeploymentSCCAuthorizationHook(context.Background(), client, fakeOpClient(operatorv1.Managed, false), testSCCTimeout)
		require.NoError(t, hook(managedSpec, deploymentObj("", "privileged")))
		created := createdSARs(client)
		require.Len(t, created, 1)
		assert.Equal(t, "system:serviceaccount:test-ns:default", created[0].Spec.User)
	})

	t.Run("evaluates the identity SCC admission uses", func(t *testing.T) {
		client := fake.NewClientset()
		sarReactor(client, true, nil)

		hook := RequireDeploymentSCCAuthorizationHook(context.Background(), client, fakeOpClient(operatorv1.Managed, false), testSCCTimeout)
		require.NoError(t, hook(managedSpec, deploymentObj("test-sa", "privileged")))
		created := createdSARs(client)
		require.Len(t, created, 1)

		sar := created[0]
		assert.Equal(t, "system:serviceaccount:test-ns:test-sa", sar.Spec.User)
		assert.Equal(t, []string{
			"system:serviceaccounts",
			"system:serviceaccounts:test-ns",
			"system:authenticated",
		}, sar.Spec.Groups)
		require.NotNil(t, sar.Spec.ResourceAttributes)
		assert.Equal(t, "test-ns", sar.Spec.ResourceAttributes.Namespace)
		assert.Equal(t, "use", sar.Spec.ResourceAttributes.Verb)
		assert.Equal(t, "security.openshift.io", sar.Spec.ResourceAttributes.Group)
		assert.Equal(t, "securitycontextconstraints", sar.Spec.ResourceAttributes.Resource)
		assert.Equal(t, "privileged", sar.Spec.ResourceAttributes.Name)
	})
}
