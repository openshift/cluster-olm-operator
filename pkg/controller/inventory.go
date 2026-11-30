package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/util/retry"
)

const InventoryNamespace = "openshift-cluster-olm-operator"
const InventoryName = "olm-managed-resources"
const revisionPrefix = "revision-"

// InventoryResource records an exact API identity, not manifest contents. Secrets
// therefore contribute only their identities. Version is used for API requests,
// but is excluded from identity comparisons across API-version transitions.
type InventoryResource struct {
	Resource  schema.GroupVersionResource `json:"resource"`
	Namespace string                      `json:"namespace,omitempty"`
	Name      string                      `json:"name"`
}

type inventoryIdentity struct{ group, resource, namespace, name string }

func (r InventoryResource) identity() inventoryIdentity {
	return inventoryIdentity{r.Resource.Group, r.Resource.Resource, r.Namespace, r.Name}
}

func encodeRevision(resources []InventoryResource) (string, string, error) {
	resources = append([]InventoryResource{}, resources...)
	seen := map[inventoryIdentity]bool{}
	for _, r := range resources {
		if r.Name == "" || r.Resource.Resource == "" || r.Resource.Version == "" {
			return "", "", fmt.Errorf("invalid inventory identity: %+v", r)
		}
		if r.Resource.Resource == "configmaps" && r.Resource.Group == "" && r.Namespace == InventoryNamespace && r.Name == InventoryName {
			return "", "", fmt.Errorf("inventory must not manage itself")
		}
		if seen[r.identity()] {
			return "", "", fmt.Errorf("duplicate inventory identity: %+v", r)
		}
		seen[r.identity()] = true
	}
	sort.Slice(resources, func(i, j int) bool {
		a, _ := json.Marshal(resources[i])
		b, _ := json.Marshal(resources[j])
		return string(a) < string(b)
	})
	data, err := json.Marshal(resources)
	if err != nil {
		return "", "", err
	}
	hash := sha256.Sum256(data)
	return revisionPrefix + hex.EncodeToString(hash[:]), string(data), nil
}

// decodeInventory validates every revision before any deletion or mutation.
func decodeInventory(cm *corev1.ConfigMap) (string, map[string][]InventoryResource, error) {
	current := cm.Data["current"]
	revisions := map[string][]InventoryResource{}
	for key, data := range cm.Data {
		if key == "current" {
			continue
		}
		if !strings.HasPrefix(key, revisionPrefix) {
			return "", nil, fmt.Errorf("unknown inventory key %q", key)
		}
		var resources []InventoryResource
		if err := json.Unmarshal([]byte(data), &resources); err != nil {
			return "", nil, fmt.Errorf("decoding inventory %s: %w", key, err)
		}
		actual, _, err := encodeRevision(resources)
		if err != nil {
			return "", nil, err
		}
		if actual != key {
			return "", nil, fmt.Errorf("inventory revision checksum mismatch: %s", key)
		}
		revisions[key] = resources
	}
	if _, ok := revisions[current]; !ok {
		return "", nil, fmt.Errorf("inventory current revision %q is missing", current)
	}
	return current, revisions, nil
}

// PrepareInventory is a write-ahead record. Call it after the entire render has
// succeeded and before starting any operand apply controller. Preserve the union
// of previous identities across partial applies, failures, restarts and rollbacks.
// History is compacted to at most two revisions (current and pending cleanup).
func PrepareInventory(ctx context.Context, client coreclient.ConfigMapInterface, desired []InventoryResource) (string, error) {
	if desired == nil {
		return "", fmt.Errorf("cannot prepare inventory from an incomplete render")
	}
	revision, data, err := encodeRevision(desired)
	if err != nil {
		return "", err
	}
	err = retry.OnError(retry.DefaultRetry, func(err error) bool { return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) }, func() error {
		cm, err := client.Get(ctx, InventoryName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			_, err = client.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: InventoryName}, Data: map[string]string{"current": revision, revision: data}}, metav1.CreateOptions{})
			return err
		}
		if err != nil {
			return err
		}
		_, revisions, err := decodeInventory(cm)
		if err != nil {
			return err
		}
		desiredSet := map[inventoryIdentity]bool{}
		for _, r := range desired {
			desiredSet[r.identity()] = true
		}
		pendingSet := map[inventoryIdentity]InventoryResource{}
		for _, resources := range revisions {
			for _, r := range resources {
				if !desiredSet[r.identity()] {
					pendingSet[r.identity()] = r
				}
			}
		}
		next := map[string]string{"current": revision, revision: data}
		if len(pendingSet) > 0 {
			pending := make([]InventoryResource, 0, len(pendingSet))
			for _, r := range pendingSet {
				pending = append(pending, r)
			}
			key, value, err := encodeRevision(pending)
			if err != nil {
				return err
			}
			next[key] = value
		}
		if len(next) == len(cm.Data) {
			same := true
			for k, v := range next {
				if cm.Data[k] != v {
					same = false
				}
			}
			if same {
				return nil
			}
		}
		cm.Data = next
		_, err = client.Update(ctx, cm, metav1.UpdateOptions{})
		return err
	})
	return revision, err
}
