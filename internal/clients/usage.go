package clients

import (
	"context"
	"crypto/sha256"
	"fmt"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cluster "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/v1beta1"
	namespaced "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/v1beta1"
)

// labelSafeUsageClient preserves the upstream tracker's references and ownership
// while adapting its label at the point where the usage is written.
type labelSafeUsageClient struct {
	client.Client
	owner types.UID
}

// The upstream tracker skips updates when the reference is unchanged. Add
// the hash on that path too, using the currently stored reference and version.
func (c labelSafeUsageClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	owner := metav1.GetControllerOfNoCopy(obj)
	if owner == nil || owner.UID != c.owner || obj.GetLabels()[ProviderConfigHashLabel] != "" {
		return nil
	}
	original := obj.DeepCopyObject().(client.Object)
	setUsageLabel(obj)
	patch := client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})
	return c.Client.Patch(ctx, obj, patch)
}

func (c labelSafeUsageClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	setUsageLabel(obj)
	return c.Client.Create(ctx, obj, opts...)
}

func (c labelSafeUsageClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	setUsageLabel(obj)
	return c.Client.Update(ctx, obj, opts...)
}

const ProviderConfigHashLabel = "busbar.crossplane.io/provider-config-hash"

// ProviderConfigHash encodes the complete usage reference as a label value.
func ProviderConfigHash(kind, name string) string {
	sum := sha256.Sum256([]byte(kind + "/" + name))
	return fmt.Sprintf("%x", sum[:16])
}

// LegacyProviderNameLabel returns the label used by trackers before the
// identity hash was introduced, including their encoding of long names.
func LegacyProviderNameLabel(name string) string {
	if len(validation.IsValidLabelValue(name)) == 0 {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return fmt.Sprintf("sha256-%x", sum[:24])
}

func setUsageLabel(obj client.Object) {
	var kind, name string
	switch usage := obj.(type) {
	case *cluster.ProviderConfigUsage:
		kind, name = cluster.ProviderConfigKind, usage.GetProviderConfigReference().Name
	case *namespaced.ProviderConfigUsage:
		ref := usage.GetProviderConfigReference()
		kind, name = ref.Kind, ref.Name
	default:
		return
	}
	labels := obj.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	labels[xpv1.LabelKeyProviderName] = LegacyProviderNameLabel(name)
	labels[ProviderConfigHashLabel] = ProviderConfigHash(kind, name)
	obj.SetLabels(labels)
}
