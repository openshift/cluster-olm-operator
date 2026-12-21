package controller

import (
	"errors"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/library-go/pkg/operator/configobserver/featuregates"

	olmfgs "github.com/openshift/cluster-olm-operator/internal/featuregates"
	"github.com/openshift/cluster-olm-operator/pkg/helmvalues"
)

// upstreamFeatureGates builds a set of helm values for the downsteeam feature-gates that are
// mapped to upstream feature-gates
func upstreamFeatureGates(
	values *helmvalues.HelmValues,
	clusterGatesConfig featuregates.FeatureGate,
	downstreamGates []configv1.FeatureGateName,
	downstreamToUpstreamFunc func(configv1.FeatureGateName) func(*helmvalues.HelmValues, bool) error,
) (*helmvalues.HelmValues, error) {
	errs := make([]error, 0, len(downstreamGates)+1)

	// Always enable OpenShift ServiceCA webhook certs and disable CertManager. These used to be
	// driven by a dedicated downstream feature gate; with that gate removed they must still be
	// set explicitly because upstream defaults both providers to true and prefers CertManager.
	errs = append(errs, olmfgs.ApplyWebhookCertificateProviderDefaults(values))

	for _, downstreamGate := range downstreamGates {
		f := downstreamToUpstreamFunc(downstreamGate)
		errs = append(errs, f(values, clusterGatesConfig.Enabled(downstreamGate)))
	}

	return values, errors.Join(errs...)
}
