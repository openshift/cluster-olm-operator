package main

import (
	"context"
	"errors"
	goflag "flag"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/api/features"
	"github.com/openshift/cluster-olm-operator/internal/versionutils"
	"github.com/openshift/cluster-olm-operator/pkg/inventory"
	"golang.org/x/sync/errgroup"
	appsv1 "k8s.io/api/apps/v1"
	runtime2 "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	_ "github.com/openshift/api/operator/v1/zz_generated.crd-manifests"
	configclient "github.com/openshift/client-go/config/clientset/versioned"
	libgoclient "github.com/openshift/library-go/pkg/config/client"
	"github.com/openshift/library-go/pkg/controller/controllercmd"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/loglevel"
	"github.com/openshift/library-go/pkg/operator/status"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	cache "k8s.io/client-go/tools/cache"
	"k8s.io/component-base/cli"
	utilflag "k8s.io/component-base/cli/flag"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"

	ocv1 "github.com/operator-framework/operator-controller/api/v1"

	"github.com/openshift/cluster-olm-operator/pkg/clients"
	"github.com/openshift/cluster-olm-operator/pkg/controller"
	"github.com/openshift/cluster-olm-operator/pkg/version"
)

const (
	olmProxyController = "OLMProxyController"
	assetPath          = "/operand-assets"
	manifestsPath      = "/manifests"

	startupConfigRetryInterval = time.Second
	startupConfigRetryTimeout  = 30 * time.Second
)

func main() {
	pflag.CommandLine.SetNormalizeFunc(utilflag.WordSepNormalizeFunc)
	pflag.CommandLine.AddGoFlagSet(goflag.CommandLine)

	klog.InitFlags(goflag.CommandLine)

	command := newRootCommand()
	code := cli.Run(command)
	os.Exit(code)
}

func newRootCommand() *cobra.Command {
	var versionFlag bool

	cmd := &cobra.Command{
		Use:   "cluster-olm-operator",
		Short: "OpenShift Cluster OLM Operator",
		Run: func(cmd *cobra.Command, _ []string) {
			if versionFlag {
				fmt.Println(version.Get())
				os.Exit(0)
			}
			if err := cmd.Help(); err != nil {
				fmt.Println("Error displaying help:", err)
				os.Exit(1)
			}
		},
	}
	cmd.PersistentFlags().BoolVarP(&versionFlag, "version", "V", false, "Print the version number and exit")
	cmd.AddCommand(newStartCommand())
	return cmd
}

func newStartCommand() *cobra.Command {
	// metricsConfigFile is the temp file written by PersistentPreRunE and watched by
	// controllercmd's WithRestartOnChange. It is shared with runOperator via the closure
	// so that the TLS change handler can update it and trigger a graceful restart.
	var metricsConfigFile string
	var startupFeatureGate *configv1.FeatureGate

	cmd := controllercmd.NewControllerCommandConfig(
		"cluster-olm-operator",
		version.Get(),
		func(ctx context.Context, cc *controllercmd.ControllerContext) error {
			return runOperator(ctx, cc, metricsConfigFile, startupFeatureGate)
		},
		clock.RealClock{},
	).NewCommandWithContext(context.Background())
	cmd.Use = "start"
	cmd.Short = "Start the Cluster OLM Operator"

	// Read the cluster FeatureGate before controllercmd starts the server so metrics
	// preconfiguration and runOperator use the same feature-gate snapshot. When --config is
	// not provided, also pre-configure metrics TLS from the APIServer profile. Retrying here
	// ensures the metrics server never starts with default TLS settings after a transient read
	// failure.
	cmd.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		kubeConfig, err := libgoclient.GetKubeConfigOrInClusterConfig("", nil)
		if err != nil {
			return fmt.Errorf("unable to load configuration for startup FeatureGate: %w", err)
		}
		cfgClient, err := configclient.NewForConfig(kubeConfig)
		if err != nil {
			return fmt.Errorf("unable to create config client for startup FeatureGate: %w", err)
		}

		featureGate, err := startupFeatureGateWithRetry(cmd.Context(), cfgClient)
		if err != nil {
			return err
		}
		startupFeatureGate = featureGate.DeepCopy()

		if cmd.Flags().Changed("config") {
			return nil
		}
		tlsGroupPreferencesEnabled := controller.FeatureGatesFromStatus(featureGate).Enabled(features.FeatureGateTLSGroupPreferences)
		servingInfo, err := metricsTLSServingInfoWithRetry(cmd.Context(), cfgClient, tlsGroupPreferencesEnabled)
		if err != nil {
			return err
		}
		configFile, err := controller.WriteMetricsServerConfigFile(servingInfo)
		if err != nil {
			return fmt.Errorf("unable to write metrics server TLS configuration: %w", err)
		}
		metricsConfigFile = configFile
		return cmd.Flags().Set("config", configFile)
	}

	return cmd
}

func startupFeatureGateWithRetry(ctx context.Context, configClient configclient.Interface) (*configv1.FeatureGate, error) {
	var featureGate *configv1.FeatureGate
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, startupConfigRetryInterval, startupConfigRetryTimeout, true, func(ctx context.Context) (bool, error) {
		featureGate, lastErr = configClient.ConfigV1().FeatureGates().Get(ctx, "cluster", metav1.GetOptions{})
		return lastErr == nil, nil
	})
	if err != nil {
		if lastErr == nil {
			lastErr = err
		}
		return nil, fmt.Errorf("unable to retrieve startup FeatureGate: %w", lastErr)
	}
	return featureGate, nil
}

func metricsTLSServingInfoWithRetry(ctx context.Context, configClient configclient.Interface, tlsGroupPreferencesEnabled bool) (configv1.HTTPServingInfo, error) {
	var servingInfo configv1.HTTPServingInfo
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, startupConfigRetryInterval, startupConfigRetryTimeout, true, func(ctx context.Context) (bool, error) {
		servingInfo, lastErr = controller.GetMetricsServerTLSServingInfo(ctx, configClient, tlsGroupPreferencesEnabled)
		return lastErr == nil && servingInfo.MinTLSVersion != "", nil
	})
	if err != nil {
		if lastErr == nil {
			lastErr = errors.New("APIServer/cluster TLS security profile is empty")
		}
		return configv1.HTTPServingInfo{}, fmt.Errorf("unable to retrieve startup metrics TLS profile: %w", lastErr)
	}
	return servingInfo, nil
}

func runOperator(ctx context.Context, cc *controllercmd.ControllerContext, metricsConfigFile string, startupFeatureGate *configv1.FeatureGate) error {
	cl, err := clients.New(cc)
	if err != nil {
		return err
	}

	log := klog.FromContext(ctx)
	featureGate := startupFeatureGate
	if featureGate == nil {
		featureGate, err = cl.ConfigClient.ConfigV1().FeatureGates().Get(ctx, "cluster", metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("unable to retrieve featureSet: %w", err)
		}
	}

	infra, err := cl.ConfigClient.ConfigV1().Infrastructures().Get(ctx, "cluster", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("unable to retrieve infrastructure: %w", err)
	}

	clusterCatalogGvk := ocv1.GroupVersion.WithKind("ClusterCatalog")
	cb := controller.Builder{
		Assets:            assetPath,
		Clients:           cl,
		ControllerContext: cc,
		KnownRESTMappings: map[schema.GroupVersionKind]*meta.RESTMapping{
			clusterCatalogGvk: {
				Resource:         ocv1.GroupVersion.WithResource("clustercatalogs"),
				GroupVersionKind: clusterCatalogGvk,
				Scope:            meta.RESTScopeRoot,
			},
		},
		FeatureGate:    *featureGate,
		Infrastructure: infra,
	}
	currentFeatureGates, err := cb.CurrentFeatureGates()
	if err != nil {
		return fmt.Errorf("unable to retrieve current featureSet: %w", err)
	}
	cb.ClusterFeatureGates = currentFeatureGates

	staticResourceControllers, deploymentControllers, clusterCatalogControllers, err := cb.BuildControllers("catalogd", "operator-controller")
	if err != nil {
		return err
	}

	inv := inventory.NewInventory(
		os.Getenv("POD_NAMESPACE"),
		"cluster-olm-operator",
		cl.KubeClient.CoreV1(),
		cl.DynamicClient,
		cl.OperatorClient,
		cl.RESTMapper,
		slices.Concat(
			slices.Collect(maps.Values(staticResourceControllers)),
			slices.Collect(maps.Values(deploymentControllers)),
			slices.Collect(maps.Values(clusterCatalogControllers)),
		),
	)

	operandRefs := []configv1.ObjectReference{}
	namespaces := sets.New[string]()
	for _, objControllers := range []map[string]controller.ObjectsController{staticResourceControllers, deploymentControllers, clusterCatalogControllers} {
		for _, objController := range objControllers {
			for gvr, objs := range objController.Objects {
				for _, obj := range objs {
					namespaces.Insert(obj.GetNamespace())
					operandRefs = append(operandRefs, configv1.ObjectReference{
						Group:     gvr.Group,
						Resource:  gvr.Resource,
						Name:      obj.GetName(),
						Namespace: obj.GetNamespace(),
					})
				}
			}
		}
	}

	cl.KubeInformersForNamespaces = v1helpers.NewKubeInformersForNamespaces(cl.KubeClient, namespaces.UnsortedList()...)

	controllerNames := make([]string, 0, len(staticResourceControllers)+len(deploymentControllers))
	staticResourceControllerList := make([]factory.Controller, 0, len(staticResourceControllers))
	deploymentControllerList := make([]factory.Controller, 0, len(deploymentControllers))
	clusterCatalogControllerList := make([]factory.Controller, 0, len(clusterCatalogControllers))

	staticObjects := map[schema.GroupVersionResource][]*unstructured.Unstructured{}
	deploymentObjects := map[schema.GroupVersionResource][]*unstructured.Unstructured{}
	clusterCatalogObjects := map[schema.GroupVersionResource][]*unstructured.Unstructured{}

	for name, controller := range staticResourceControllers {
		controllerNames = append(controllerNames, name)
		staticResourceControllerList = append(staticResourceControllerList, controller)
		for gvr, objs := range controller.Objects {
			staticObjects[gvr] = append(staticObjects[gvr], objs...)
		}
	}

	for name, controller := range deploymentControllers {
		controllerNames = append(controllerNames, name)
		deploymentControllerList = append(deploymentControllerList, controller)
		for gvr, objs := range controller.Objects {
			deploymentObjects[gvr] = append(deploymentObjects[gvr], objs...)
		}
	}

	for name, controller := range clusterCatalogControllers {
		controllerNames = append(controllerNames, name)
		clusterCatalogControllerList = append(clusterCatalogControllerList, controller)
		for gvr, objs := range controller.Objects {
			clusterCatalogObjects[gvr] = append(clusterCatalogObjects[gvr], objs...)
		}
	}

	operatorImageVersion := status.VersionForOperatorFromEnv()
	currentOCPMinorVersion, err := versionutils.GetCurrentOCPMinorVersion(operatorImageVersion)
	if err != nil {
		return err
	}

	pruneController := inventory.NewPruneController(
		"OLMPruneController",
		&inv,
		cc.EventRecorder.ForComponent("OLMPruneController"),
	)

	upgradeableConditionController := controller.NewStaticUpgradeableConditionController(
		"OLMStaticUpgradeableConditionController",
		cl.OperatorClient,
		cc.EventRecorder.ForComponent("OLMStaticUpgradeableConditionController"),
		controllerNames,
	)

	incompatibleOperatorController := controller.NewIncompatibleOperatorController(
		"OLMIncompatibleOperatorController",
		currentOCPMinorVersion,
		cl.KubeClient,
		cl.ClusterExtensionClient,
		cl.ClusterObjectSetClient,
		cl.OperatorClient,
		currentFeatureGates,
		cc.EventRecorder.ForComponent("OLMIncompatibleOperatorController"),
	)

	// Update the environment if proxy information is available
	err = controller.UpdateProxyEnvironment(klog.FromContext(ctx).WithName("main"), cl.ProxyClient)
	if err != nil {
		return err
	}

	proxyController := controller.NewProxyController(
		olmProxyController,
		cl.ProxyClient,
		cl.OperatorClient,
		cc.EventRecorder.ForComponent(olmProxyController),
	)

	tlsObserverController := controller.NewTLSObserverController(
		"OLMTLSSecurityProfileObserver",
		cl.OperatorClient,
		cl.ConfigInformerFactory,
		currentFeatureGates,
		cc.EventRecorder.ForComponent("OLMTLSSecurityProfileObserver"),
	)

	versionGetter := status.NewVersionGetter()
	versionGetter.SetVersion("operator", status.VersionForOperatorFromEnv())

	// Add all resources to relatedObjects to ensure that must-gather picks them up.
	// Note: These resources are also hard-coded in the ClusterOperator manifest. This way,
	// must-gather will pick them up in case of catastrophic failure before we cluster-olm-operator
	// gets a chance to dynamically update the relatedObjects. Thus, making the pod logs accessible
	// for troubleshooting in the must-gather.
	manifestRelatedObjects, err := parseClusterOperatorManifestObjectReferences(manifestsPath, cl.RESTMapper)
	if err != nil {
		return err
	}
	relatedObjects := append(operandRefs, manifestRelatedObjects...)

	// create wrapper here and pass it instead of raw configclient
	wrappedConfigClient := clients.NewConfigClientWrapper(
		cl.ConfigClient.ConfigV1(),
		cl.ConfigInformerFactory.Config().V1().ClusterOperators().Lister(),
		os.Getenv("RELEASE_VERSION"),
		cc.Clock,
	)

	// Pass wrapped client
	clusterOperatorController := status.NewClusterOperatorStatusController(
		"olm",
		relatedObjects,
		wrappedConfigClient, // wrapper instead of cl.ConfigClient.ConfigV1()
		cl.ConfigInformerFactory.Config().V1().ClusterOperators(),
		cl.OperatorClient,
		versionGetter,
		cc.EventRecorder.ForComponent("olm"),
		cc.Clock,
	).WithAvailableInertia(status.MustNewInertia(5 * time.Second).Inertia)

	operatorLoggingController := loglevel.NewClusterOperatorLoggingController(cl.OperatorClient, cc.EventRecorder.ForComponent("ClusterOLMOperatorLoggingController"))

	// Watch for infrastructure topology changes. Topology changes are exceedingly rare
	// (e.g., SNO to HA conversion) but require re-rendering the Helm manifests with the
	// correct replica count and PDB settings. Exiting causes the deployment controller to
	// restart cluster-olm-operator, which re-renders the manifests on startup.
	initialTopology := infra.Status.ControlPlaneTopology
	checkTopologyChange := func(obj interface{}) {
		newInfra, ok := obj.(*configv1.Infrastructure)
		if !ok {
			return
		}
		if newInfra.Status.ControlPlaneTopology != initialTopology {
			log.Info("Infrastructure topology changed, restarting to re-render manifests",
				"old", initialTopology, "new", newInfra.Status.ControlPlaneTopology)
			os.Exit(0)
		}
	}
	if _, err := cl.InfrastructureClient.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    checkTopologyChange,
		UpdateFunc: func(_, newObj interface{}) { checkTopologyChange(newObj) },
	}); err != nil {
		return fmt.Errorf("failed to add infrastructure event handler: %w", err)
	}

	// When the TLS security profile changes the TLSObserverController stores the new
	// settings in observedConfig, which the deployment hook then propagates to the operand
	// Deployments. For the operator's own metrics server — which is configured at startup —
	// we must restart the pod so PersistentPreRunE can re-read the new profile.
	//
	// We watch the operator client informer (not the APIServer informer) so that we fire
	// only after the new config is already stored, avoiding a double-watch on the APIServer.
	// The initial TLS profile is read directly from the APIServer so it matches what
	// PersistentPreRunE used; this prevents a spurious restart on the first observer sync.
	//
	// Rather than calling os.Exit directly we update the config file that controllercmd's
	// WithRestartOnChange is already watching — it detects the content change and performs
	// a graceful restart for us.
	tlsGroupPreferencesEnabled := currentFeatureGates.Enabled(features.FeatureGateTLSGroupPreferences)
	initialTLSServingInfo, err := controller.GetMetricsServerTLSServingInfo(ctx, cl.ConfigClient, tlsGroupPreferencesEnabled)
	if err != nil {
		return fmt.Errorf("unable to retrieve initial TLS profile for metrics server: %w", err)
	}
	if _, err := cl.OperatorClient.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: func(_, _ interface{}) {
			operatorSpec, _, _, err := cl.OperatorClient.GetOperatorState()
			if err != nil {
				log.V(4).Info("Failed to get operator state in TLS change handler", "error", err)
				return
			}
			newServingInfo, updated, err := controller.UpdateMetricsServerConfigFromObservedTLS(metricsConfigFile, initialTLSServingInfo, operatorSpec, tlsGroupPreferencesEnabled)
			if err != nil {
				klog.Warningf("Failed to update metrics server TLS config file: %v", err)
				return
			}
			if !updated {
				return
			}
			log.Info("TLS security profile changed, updating metrics server config to trigger restart",
				"old", initialTLSServingInfo.MinTLSVersion, "new", newServingInfo.MinTLSVersion)
		},
	}); err != nil {
		return fmt.Errorf("failed to add operator TLS change event handler: %w", err)
	}

	cl.StartInformers(ctx)

	select {
	case <-cl.FeatureGatesAccessor.InitialFeatureGatesObserved():
		featureGates, _ := cl.FeatureGatesAccessor.CurrentFeatureGates()
		log.Info("FeatureGates initialized", "knownFeatures", featureGates.KnownFeatures())
	case <-time.After(1 * time.Minute):
		return errors.New("timed out waiting for FeatureGate detection")
	}

	// Before starting any controllers that manage operand manifests,
	// we must sync the current manifest into our inventory. This ensures
	// that we've recorded all the possible objects we're about to create
	// before we actually create them, which is necessary to ensure none
	// of them will be forgotten and orphan if the process exits (e.g. due
	// to changes in the configuration of the cluster).
	if err := inv.Sync(ctx); err != nil {
		return fmt.Errorf("failed to sync OLM Operator objects: %w", err)
	}

	for _, c := range append(staticResourceControllerList, upgradeableConditionController, incompatibleOperatorController, clusterOperatorController, operatorLoggingController, proxyController, tlsObserverController.Controller) {
		go func(c factory.Controller) {
			defer runtime.HandleCrash()
			c.Run(ctx, 1)
		}(c)
	}

	// wait for all of the staticResourceControllerList-created objects to exist
	staticWaitCtx, staticWaitCtxCancel := context.WithTimeout(ctx, time.Second*60)
	defer staticWaitCtxCancel()
	if err := waitForObjectExistence(staticWaitCtx, cl.DynamicClient, staticObjects, log); err != nil {
		return fmt.Errorf("timed out waiting for static resources to exist: %w", err)
	}

	// for deployments that require an SCC, wait until their SA has `use` permission on that SCC.
	if err := waitForServiceAccountSCCUse(staticWaitCtx, cl.KubeClient, deploymentObjects, log); err != nil {
		return fmt.Errorf("timed out waiting for operand ServiceAccount SCC use permissions: %w", err)
	}

	for _, c := range deploymentControllerList {
		go func(c factory.Controller) {
			defer runtime.HandleCrash()
			c.Run(ctx, 1)
		}(c)
	}

	for _, c := range clusterCatalogControllerList {
		go func(c factory.Controller) {
			defer runtime.HandleCrash()
			c.Run(ctx, 1)
		}(c)
	}

	// The prune controller gates itself: its sync waits until every object in
	// the current manifest set exists before pruning stale inventory entries,
	// so it is safe to start at any point after inv.Sync above.
	go func() {
		defer runtime.HandleCrash()
		pruneController.Run(ctx, 1)
	}()

	<-ctx.Done()
	return nil
}

func getClientForObject(dynClient dynamic.Interface, gvr schema.GroupVersionResource, obj *unstructured.Unstructured) dynamic.ResourceInterface {
	ns := obj.GetNamespace()
	if ns == "" {
		return dynClient.Resource(gvr)
	}
	return dynClient.Resource(gvr).Namespace(ns)
}

func waitForObjectExistence(ctx context.Context, dynClient dynamic.Interface, objsMap map[schema.GroupVersionResource][]*unstructured.Unstructured, log klog.Logger) error {
	eg, ctx := errgroup.WithContext(ctx)
	eg.SetLimit(4)
	for gvr, objs := range objsMap {
		for _, obj := range objs {
			objClient := getClientForObject(dynClient, gvr, obj)
			eg.Go(func() error {
				gvr := gvr
				obj := obj
				return wait.PollUntilContextCancel(ctx, time.Millisecond*500, true, func(ctx context.Context) (bool, error) {
					_, err := objClient.Get(ctx, obj.GetName(), metav1.GetOptions{})
					if err == nil {
						log.V(2).Info("object exists", "gvr", gvr, "name", obj.GetName(), "namespace", obj.GetNamespace())
						return true, nil
					}
					if apierrors.IsNotFound(err) {
						log.Info("object does not yet exist", "gvr", gvr, "name", obj.GetName(), "namespace", obj.GetNamespace())
						return false, nil
					}
					return false, err
				})
			})
		}
	}
	return eg.Wait()
}

func waitForServiceAccountSCCUse(ctx context.Context, k8sClient kubernetes.Interface, depsMap map[schema.GroupVersionResource][]*unstructured.Unstructured, log klog.Logger) error {
	var sars []*authorizationv1.SubjectAccessReview
	for _, deps := range depsMap {
		for _, depUnstruct := range deps {
			var dep appsv1.Deployment
			if err := runtime2.DefaultUnstructuredConverter.FromUnstructured(depUnstruct.Object, &dep); err != nil {
				return err
			}
			requiredSCC, ok := dep.Spec.Template.Annotations["openshift.io/required-scc"]
			if !ok {
				continue
			}
			ns := dep.GetNamespace()
			sa := "default"
			if dep.Spec.Template.Spec.ServiceAccountName != "" {
				sa = dep.Spec.Template.Spec.ServiceAccountName
			}

			sars = append(sars, &authorizationv1.SubjectAccessReview{
				Spec: authorizationv1.SubjectAccessReviewSpec{
					User: fmt.Sprintf("system:serviceaccount:%s:%s", ns, sa),
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Verb:     "use",
						Group:    "security.openshift.io",
						Resource: "securitycontextconstraints",
						Name:     requiredSCC,
					},
				},
			})
		}
	}

	eg, ctx := errgroup.WithContext(ctx)
	eg.SetLimit(4)
	for _, sar := range sars {
		eg.Go(func() error {
			sar := sar
			return wait.PollUntilContextCancel(ctx, time.Millisecond*500, true, func(ctx context.Context) (bool, error) {
				result, err := k8sClient.AuthorizationV1().SubjectAccessReviews().Create(ctx, sar, metav1.CreateOptions{})
				if err != nil {
					if apierrors.IsNotFound(err) {
						log.V(2).Info("SubjectAccessReview API not ready yet, waiting")
						return false, nil // Continue polling
					}
					// For other errors (network, permissions, etc.), fail fast
					return false, err
				}
				if result.Status.Allowed {
					log.Info("RBAC authorization confirmed: ServiceAccount can use privileged SCC", "serviceAccount", sar.Spec.User)
					return true, nil
				}
				log.V(2).Info("RBAC not yet propagated, waiting", "reason", result.Status.Reason)
				return false, nil // Continue polling
			})
		})
	}
	return eg.Wait()
}

// parseClusterOperatorManifestObjectReferences parses the manifests directory for olm ClusterOperator
// and provides the ObjectReferences of all resources except the ClusterOperator manifest.
func parseClusterOperatorManifestObjectReferences(manifestDirPath string, restMapper meta.RESTMapper) ([]configv1.ObjectReference, error) {
	relatedObjects := []configv1.ObjectReference{}
	if err := controller.WalkYAMLManifestsDir(manifestDirPath, func(path string, manifest *unstructured.Unstructured, _ []byte) error {
		objReference, err := controller.ToObjectReference(manifest, restMapper, nil)
		if err != nil {
			return fmt.Errorf("failed gvk lookup for file %s: %w", path, err)
		}

		if objReference == nil {
			// empty manifest, ignore
			return nil
		}

		// Do not add the ClusterOperator to its relatedObjects
		if objReference.Group == configv1.GroupName && objReference.Resource == "clusteroperators" {
			return nil
		}

		relatedObjects = append(relatedObjects, *objReference)
		return nil
	}); err != nil {
		return nil, err
	}

	return relatedObjects, nil
}
