package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/library-go/pkg/operator/deploymentcontroller"
	"github.com/openshift/library-go/pkg/operator/management"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	kubeclient "k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
)

const (
	// requiredSCCAnnotation is the pod template annotation that names the SCC a
	// Deployment's pods must be admitted with. The OLMv1 operand charts set it on
	// operands whose pods require a specific (e.g. privileged) SCC.
	requiredSCCAnnotation = "openshift.io/required-scc"

	// sccAuthorizationPollInterval is how often the SCC authorization hook
	// re-checks the SubjectAccessReview while waiting for the operand RBAC to
	// propagate through the kube-apiserver authorization cache.
	sccAuthorizationPollInterval = time.Second

	// SCCAuthorizationTimeout is how long the SCC authorization hook waits for
	// the operand service account to be authorized before failing the sync. It
	// matches the budget the previous startup-time RBAC wait allowed for RBAC
	// creation plus authorization cache propagation.
	SCCAuthorizationTimeout = 5 * time.Minute
)

// RequireDeploymentSCCAuthorizationHook returns a DeploymentHookFunc that
// refuses to let the deployment controller apply a Deployment until the
// service account its pod template runs as is authorized to `use` the SCC
// named by the openshift.io/required-scc pod template annotation.
//
// The operand's RBAC (e.g. the ClusterRoleBinding that grants the SCC) is
// created by the static resource controllers, and the kube-apiserver's
// authorization cache takes time to propagate it. Creating the Deployment
// before that propagation completes causes flaky SCC admission denials of the
// operand pods (see OCPBUGS-77899). Enforcing the ordering here, in the
// deployment controller's sync, means it holds on every path that can
// (re)create the Deployment (fresh installs, operator restarts, and management
// state changes) rather than only at process startup.
//
// While authorization has not yet propagated, the hook blocks the sync for up
// to SCCAuthorizationTimeout before failing: RBAC propagation lag during an
// initial install or upgrade is expected and must not be reported as Degraded,
// so it is waited out instead of retried through sync errors. Only a
// persistent authorization failure (e.g. missing RBAC) eventually fails the
// sync and is reported in the deployment controller's Degraded condition on
// the OLM CR.
//
// Once the Deployment exists, the gate is skipped: the RBAC that admitted its
// creation is in place, and steady-state syncs should not pay for an
// authorization round trip. Existence is checked against the API server, not
// the informer cache, so a stale cache cannot skip the gate for a Deployment
// that has been deleted and is about to be recreated. The gate is also
// skipped while tearing down (the CR is marked for deletion or the management
// state is Removed), because the deployment controllers run their hooks on
// their deletion path too. Deployments without the required-scc annotation
// pass through unchanged.
func RequireDeploymentSCCAuthorizationHook(
	ctx context.Context,
	kubeClient kubeclient.Interface,
	operatorClient v1helpers.OperatorClient,
	authorizationTimeout time.Duration,
) deploymentcontroller.DeploymentHookFunc {
	return func(opSpec *operatorv1.OperatorSpec, deployment *appsv1.Deployment) error {
		log := klog.FromContext(ctx).WithName("RequireDeploymentSCCAuthorizationHook")

		requiredSCC := deployment.Spec.Template.GetAnnotations()[requiredSCCAnnotation]
		if requiredSCC == "" {
			return nil
		}

		namespace := deployment.Namespace
		serviceAccount := deployment.Spec.Template.Spec.ServiceAccountName
		if serviceAccount == "" {
			serviceAccount = "default"
		}

		// The ordering invariant only matters when the Deployment is about to be
		// created; if it already exists, its RBAC was in place when it was
		// admitted and there is nothing to wait for. This is checked against
		// the API server rather than the informer cache so a stale cache
		// cannot bypass the gate for a Deployment being recreated.
		if _, err := kubeClient.AppsV1().Deployments(namespace).Get(ctx, deployment.Name, metav1.GetOptions{}); err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("could not check for existing deployment %s/%s: %w", namespace, deployment.Name, err)
			}
		} else {
			return nil
		}

		// The deployment controllers also run their hooks on their deletion
		// path (syncDeleting), where the operand RBAC may already be gone and
		// waiting would only stall or fail the teardown. Skip the gate under
		// the same conditions that trigger syncDeleting.
		tearingDown, err := operatorIsTearingDown(opSpec, operatorClient)
		if err != nil {
			return err
		}
		if tearingDown {
			return nil
		}

		// Evaluate the same identity SCC admission uses for the pod: the
		// service account user, its group memberships (which carry grants made
		// through system:authenticated or namespaced bindings), and the pod
		// namespace.
		sar := &authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{
				User: fmt.Sprintf("system:serviceaccount:%s:%s", namespace, serviceAccount),
				Groups: []string{
					"system:serviceaccounts",
					fmt.Sprintf("system:serviceaccounts:%s", namespace),
					"system:authenticated",
				},
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Namespace: namespace,
					Verb:      "use",
					Group:     "security.openshift.io",
					Resource:  "securitycontextconstraints",
					Name:      requiredSCC,
				},
			},
		}

		log.Info("waiting for service account to be authorized to use required SCC",
			"deployment", deployment.Name, "namespace", namespace,
			"serviceAccount", serviceAccount, "scc", requiredSCC, "timeout", authorizationTimeout)
		var lastDeniedReason string
		err = wait.PollUntilContextTimeout(ctx, sccAuthorizationPollInterval, authorizationTimeout, true, func(ctx context.Context) (bool, error) {
			result, err := kubeClient.AuthorizationV1().SubjectAccessReviews().Create(ctx, sar, metav1.CreateOptions{})
			if err != nil {
				if apierrors.IsNotFound(err) {
					// The authorization API is not ready yet (e.g. during early
					// cluster bootstrap); keep waiting.
					return false, nil
				}
				return false, fmt.Errorf("could not check authorization to use SCC %q for service account %s/%s: %w", requiredSCC, namespace, serviceAccount, err)
			}
			if result.Status.Allowed {
				return true, nil
			}
			lastDeniedReason = result.Status.Reason
			return false, nil
		})
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("timed out after %s waiting for service account %s/%s to be authorized to use SCC %q required by deployment %s/%s (last reason: %q)",
					authorizationTimeout, namespace, serviceAccount, requiredSCC, namespace, deployment.Name, lastDeniedReason)
			}
			return err
		}
		return nil
	}
}

// operatorIsTearingDown reports whether the deployment controllers are
// deleting, rather than deploying, their operands. These are the same
// conditions under which they run their syncDeleting path.
func operatorIsTearingDown(opSpec *operatorv1.OperatorSpec, operatorClient v1helpers.OperatorClient) (bool, error) {
	if !management.IsOperatorRemovable() {
		return false, nil
	}
	if opSpec.ManagementState == operatorv1.Removed {
		return true, nil
	}
	objMeta, err := operatorClient.GetObjectMeta()
	if apierrors.IsNotFound(err) {
		// The CR is already gone: teardown has completed.
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("could not check whether the OLM object is being deleted: %w", err)
	}
	return objMeta.GetDeletionTimestamp() != nil, nil
}
