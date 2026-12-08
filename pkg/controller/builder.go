package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/library-go/pkg/controller/controllercmd"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/configobserver/featuregates"
	"github.com/openshift/library-go/pkg/operator/deploymentcontroller"
	"github.com/openshift/library-go/pkg/operator/staticresourcecontroller"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/klog/v2"

	"github.com/openshift/library-go/pkg/operator/loglevel"
	ocv1 "github.com/operator-framework/operator-controller/api/v1"

	"github.com/openshift/cluster-olm-operator/pkg/clients"
)

type Builder struct {
	Assets              string
	Clients             *clients.Clients
	ControllerContext   *controllercmd.ControllerContext
	KnownRESTMappings   map[schema.GroupVersionKind]*meta.RESTMapping
	FeatureGate         configv1.FeatureGate
	ClusterFeatureGates featuregates.FeatureGate
	Infrastructure      *configv1.Infrastructure
}

type ObjectsController struct {
	factory.Controller
	Objects map[schema.GroupVersionResource][]*unstructured.Unstructured
}

func (b *Builder) BuildControllers(ctx context.Context, subDirectories ...string) (map[string]ObjectsController, map[string]ObjectsController, map[string]ObjectsController, error) {
	var (
		staticResourceControllers = map[string]ObjectsController{}
		deploymentControllers     = map[string]ObjectsController{}
		clusterCatalogControllers = map[string]ObjectsController{}
		staticObjects             map[schema.GroupVersionResource][]*unstructured.Unstructured
		errs                      []error
	)
	log := klog.FromContext(context.Background()).WithName("BuildControllers")

	for _, subDirectory := range subDirectories {
		var staticResourceFiles []string

		sourceDir := filepath.Join(b.Assets, "helm", subDirectory)
		manifestDir := filepath.Join(b.Assets, subDirectory)
		if err := b.renderHelmTemplate(sourceDir, manifestDir); err != nil {
			return nil, nil, nil, fmt.Errorf("failed to render Helm template: %w", err)
		}

		log.Info("Iterating through manifests", "directory", manifestDir)

		if err := WalkYAMLManifestsDir(manifestDir, func(path string, manifest *unstructured.Unstructured, manifestData []byte) error {
			log.Info("Processing YAML", "file", path)

			objReference, err := ToObjectReference(manifest, b.Clients.RESTMapper, b.KnownRESTMappings)
			if err != nil {
				return fmt.Errorf("failed gvk lookup for file %s: %w", path, err)
			}

			if objReference == nil {
				// empty manifest, ignore
				return nil
			}
			gvr := schema.GroupVersionResource{
				Group:    objReference.Group,
				Version:  manifest.GroupVersionKind().Version,
				Resource: objReference.Resource,
			}

			manifestGVK := manifest.GroupVersionKind()

			if manifestGVK.Kind == "Deployment" && manifestGVK.Group == "apps" {
				controllerName := InstanceName(subDirectory, manifest.GroupVersionKind().Kind, manifest.GetName())
				deploymentControllers[controllerName] = ObjectsController{
					Controller: deploymentcontroller.NewDeploymentController(
						controllerName,
						manifestData,
						b.ControllerContext.EventRecorder.ForComponent(controllerName),
						b.Clients.OperatorClient,
						b.Clients.KubeClient,
						b.Clients.KubeInformerFactory.Apps().V1().Deployments(),
						[]factory.Informer{
							b.Clients.ProxyClient.Informer(),
							b.Clients.OperatorClient.Informer(),
						},
						[]deploymentcontroller.ManifestHookFunc{
							replaceVerbosityHook("${LOG_VERBOSITY}"),
						},
						RequireDeploymentSCCAuthorizationHook(ctx, b.Clients.KubeClient, b.Clients.OperatorClient, SCCAuthorizationTimeout),
						UpdateDeploymentProxyHook(b.Clients.ProxyClient),
						UpdateDeploymentObservedConfigHook(b.Clients.OperatorClient, b.ClusterFeatureGates),
					),
					Objects: map[schema.GroupVersionResource][]*unstructured.Unstructured{gvr: {manifest}},
				}
				return nil
			}

			if manifestGVK.Kind == "ClusterCatalog" && manifestGVK.Group == ocv1.GroupVersion.Group {
				controllerName := InstanceName(subDirectory, manifest.GroupVersionKind().Kind, manifest.GetName())
				clusterCatalogControllers[controllerName] = ObjectsController{
					Controller: NewDynamicRequiredManifestController(
						controllerName,
						manifestData,
						types.NamespacedName{
							Namespace: manifest.GetNamespace(),
							Name:      manifest.GetName(),
						},
						ocv1.GroupVersion.WithResource("clustercatalogs"),
						b.Clients.OperatorClient,
						b.Clients.DynamicClient,
						b.Clients.ClusterCatalogClient,
						b.ControllerContext.EventRecorder.ForComponent(controllerName),
					),
					Objects: map[schema.GroupVersionResource][]*unstructured.Unstructured{gvr: {manifest}},
				}
				return nil
			}

			staticResourceFiles = append(staticResourceFiles, path)
			staticObjects[gvr] = append(staticObjects[gvr], manifest)
			return nil
		}); err != nil {
			return nil, nil, nil, err
		}

		if len(staticResourceFiles) > 0 {
			controllerName := fmt.Sprintf("%sStaticResources", InstanceNamePrefix(subDirectory))
			staticResourceControllers[controllerName] = ObjectsController{
				Controller: staticresourcecontroller.NewStaticResourceController(
					controllerName,
					func(name string) ([]byte, error) { return os.ReadFile(name) },
					staticResourceFiles,
					b.Clients.ClientHolder(),
					b.Clients.OperatorClient,
					b.ControllerContext.EventRecorder.ForComponent(controllerName),
				),
				Objects: staticObjects,
			}
		}
	}
	if len(errs) > 0 {
		return nil, nil, nil, fmt.Errorf("error building controllers: %w", errors.Join(errs...))
	}
	return staticResourceControllers, deploymentControllers, clusterCatalogControllers, nil
}

func (b *Builder) UseExperimentalFeatureSet() bool {
	switch b.FeatureGate.Spec.FeatureSet {
	case configv1.CustomNoUpgrade:
		return true
	case configv1.DevPreviewNoUpgrade:
		return true
	case configv1.TechPreviewNoUpgrade:
		return true
	case configv1.Default:
	default:
		klog.FromContext(context.Background()).WithName("builder").Info("Unknown featureSet value, using standard manifests", "featureSet", b.FeatureGate.Spec.FeatureSet)
	}
	return false
}

func (b *Builder) CurrentFeatureGates() (featuregates.FeatureGate, error) {
	return FeatureGatesFromStatus(&b.FeatureGate), nil
}

// FeatureGatesFromStatus returns the feature gates reported by the cluster
// FeatureGate resource. Status is the set of gates effective for this cluster version.
func FeatureGatesFromStatus(featureGate *configv1.FeatureGate) featuregates.FeatureGate {
	enabledFeatures := make([]configv1.FeatureGateName, 0, 10)
	disabledFeatures := make([]configv1.FeatureGateName, 0, 10)
	if featureGate == nil {
		return NewFeatureGate(enabledFeatures, disabledFeatures)
	}
	for _, featureGateValues := range featureGate.Status.FeatureGates {
		// We don't check featureGateValues.Version... but perhaps we should
		for _, enabled := range featureGateValues.Enabled {
			enabledFeatures = append(enabledFeatures, enabled.Name)
		}
		for _, disabled := range featureGateValues.Disabled {
			disabledFeatures = append(disabledFeatures, disabled.Name)
		}
	}
	// TODO: Replace this with featuregates.NewFeatureGate to use the real thing that panics
	return NewFeatureGate(enabledFeatures, disabledFeatures)
}

// HasEnabledDownstreamFeatureGates checks if any downstream feature gates
// that map to operator-controller or catalogd are enabled in the cluster.
// Returns true if at least one relevant feature gate is enabled.
//
// Callers should combine this result with UseExperimentalFeatureSet()
// to determine if operator-controller should be deployed.
func (b *Builder) HasEnabledDownstreamFeatureGates(clusterGatesConfig featuregates.FeatureGate) (bool, error) {
	// Check if any downstream feature gates are enabled
	for _, gate := range b.Clients.FeatureGateMapper.DownstreamFeatureGates() {
		if clusterGatesConfig.Enabled(gate) {
			return true, nil
		}
	}
	return false, nil
}

// TODO: Remove the featureGate stuff to use the real thing
type featureGate struct {
	enabled  []configv1.FeatureGateName
	disabled []configv1.FeatureGateName
}

// TODO: Remove the featureGate stuff to use the real thing
func NewFeatureGate(enabled, disabled []configv1.FeatureGateName) featuregates.FeatureGate {
	return &featureGate{
		enabled:  enabled,
		disabled: disabled,
	}
}

// TODO: Remove the featureGate stuff to use the real thing
func (f *featureGate) Enabled(key configv1.FeatureGateName) bool {
	// Don't panic!
	return slices.Contains(f.enabled, key)
}

// TODO: Remove the featureGate stuff to use the real thing
func (f *featureGate) KnownFeatures() []configv1.FeatureGateName {
	allKnown := make([]configv1.FeatureGateName, 0, len(f.enabled)+len(f.disabled))
	allKnown = append(allKnown, f.enabled...)
	allKnown = append(allKnown, f.disabled...)

	return allKnown
}

type object interface {
	metav1.Object
	runtime.Object
}

func InstanceNamePrefix(subDirectory string) string {
	titler := cases.Title(language.English)
	return strings.ReplaceAll(titler.String(subDirectory), "-", "")
}

func InstanceNameSuffix(kind, name string) string {
	titler := cases.Title(language.English)
	return fmt.Sprintf("%s%s",
		kind,
		strings.ReplaceAll(titler.String(name), "-", ""),
	)
}

func InstanceName(subDirectory, kind, name string) string {
	prefix := InstanceNamePrefix(subDirectory)
	suffix := InstanceNameSuffix(kind, name)
	return fmt.Sprintf("%s%s", prefix, suffix)
}

func replaceVerbosityHook(placeholder string) deploymentcontroller.ManifestHookFunc {
	return func(spec *operatorv1.OperatorSpec, deployment []byte) ([]byte, error) {
		desiredVerbosity := loglevel.LogLevelToVerbosity(spec.LogLevel)
		replacer := strings.NewReplacer(placeholder, strconv.Itoa(desiredVerbosity))
		newDeployment := replacer.Replace(string(deployment))
		return []byte(newDeployment), nil
	}
}

type WalkManifestDirFunc func(path string, manifest *unstructured.Unstructured, rawManifest []byte) error

// WalkYAMLManifestsDir parses all YAML manifests nested within the specified directory
// and calls fn on any non-empty, valid yaml manifests for kubernetes resources found.
// fn is called for each resource in a parsed file, and the aggregated list of errors
// is provided once the whole filetree rooted at dir is parsed. The files are parsed in
// lexical order, with the manifests within each file parsed in the order they have within
// the file.
func WalkYAMLManifestsDir(dir string, fn ...WalkManifestDirFunc) error {
	errs := []error{}
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			return nil
		}
		if filepath.Ext(path) != ".yaml" && filepath.Ext(path) != ".yml" {
			return nil
		}

		manifestData, err := os.ReadFile(path)
		if err != nil {
			errs = append(errs, fmt.Errorf("error reading assets file %q: %w", path, err))
			return nil
		}

		decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifestData), 4096)
		for {
			var manifest unstructured.Unstructured
			if err := decoder.Decode(&manifest); err != nil {
				if !errors.Is(err, io.EOF) {
					errs = append(errs, fmt.Errorf("error parsing manifest for file %q: %w", path, err))
				}
				return nil
			}

			manifestGVK := manifest.GroupVersionKind()
			if manifestGVK.Empty() {
				// ignore comment-only sections of yaml
				continue
			}

			for _, f := range fn {
				if err := f(path, &manifest, manifestData); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}); err != nil {
		return err
	}

	return utilerrors.NewAggregate(errs)
}

// ToObjectReference converts an unstructured Object into an ObjectReference with the provided restMapper.
// The Group/Resource mapping may be overridden by providing a mapping for the gvk in the knownRestMappings map.
func ToObjectReference(o *unstructured.Unstructured, restMapper meta.RESTMapper, knownRESTMappings map[schema.GroupVersionKind]*meta.RESTMapping) (*configv1.ObjectReference, error) {
	objGVK := o.GroupVersionKind()
	if objGVK.Empty() {
		return nil, nil
	}

	var err error
	// check our known mappings first. If there isn't one, fallback to discovery
	restMapping, ok := knownRESTMappings[objGVK]
	if !ok {
		restMapping, err = restMapper.RESTMapping(objGVK.GroupKind(), objGVK.Version)
		if err != nil {
			return nil, fmt.Errorf("error looking up RESTMapping for gvk %v: %w", objGVK, err)
		}
	}

	return &configv1.ObjectReference{
		Group:     restMapping.GroupVersionKind.Group,
		Resource:  restMapping.Resource.Resource,
		Namespace: o.GetNamespace(),
		Name:      o.GetName(),
	}, nil
}
