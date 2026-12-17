package clients

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cluster "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/v1beta1"
	namespaced "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/v1beta1"
)

// labelSafeUsageClient preserves the upstream tracker's references and ownership
// while recording the configuration UID and label when the usage is written.
type labelSafeUsageClient struct {
	client.Client
	owner                  types.UID
	configUID              types.UID
	configKind, configName string
	checkConfig            func(context.Context) error
	registration           client.Object
}

// The tracker skips updates for unchanged references. Backfill metadata on
// that path too, using the stored reference and resource version.
func (c *labelSafeUsageClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	owner := metav1.GetControllerOfNoCopy(obj)
	if owner == nil || owner.UID != c.owner {
		return nil
	}
	bind := c.needsConfigUID(obj)
	if obj.GetLabels()[ProviderConfigHashLabel] != "" && !bind {
		return nil
	}
	original := obj.DeepCopyObject().(client.Object)
	setUsageLabel(obj)
	if bind {
		if err := c.checkConfig(ctx); err != nil {
			return err
		}
		meta.AddAnnotations(obj, map[string]string{providerConfigUIDAnnotation: string(c.configUID)})
	}
	patch := client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})
	return c.Patch(ctx, obj, patch)
}

func (c *labelSafeUsageClient) needsConfigUID(obj client.Object) bool {
	kind, name := usageConfigRef(obj)
	return kind == c.configKind && name == c.configName &&
		obj.GetAnnotations()[providerConfigUIDAnnotation] != string(c.configUID) && c.configUID != ""
}

func (c *labelSafeUsageClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if err := c.checkConfig(ctx); err != nil {
		return err
	}
	meta.AddAnnotations(obj, map[string]string{providerConfigUIDAnnotation: string(c.configUID)})
	setUsageLabel(obj)
	if err := c.Client.Create(ctx, obj, opts...); err != nil {
		return err
	}
	c.registration = obj
	return nil
}

func (c *labelSafeUsageClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if err := c.checkConfig(ctx); err != nil {
		return err
	}
	meta.AddAnnotations(obj, map[string]string{providerConfigUIDAnnotation: string(c.configUID)})
	setUsageLabel(obj)
	if err := c.Client.Update(ctx, obj, opts...); err != nil {
		return err
	}
	c.registration = obj
	return nil
}

// Config and usage writes are separate API requests. Withdraw a registration
// if the config was deleted or replaced between the pre-write and post-write reads.
func (c *labelSafeUsageClient) checkRegistration(ctx context.Context, pc client.Object, readErr error) error {
	var err error
	switch {
	case pc.GetUID() != c.configUID:
		err = errors.New("referenced ProviderConfig was replaced while recording usage")
	case meta.WasDeleted(pc):
		err = errors.New("referenced ProviderConfig is terminating")
	case apierrors.IsNotFound(readErr):
		err = readErr
	default:
		return readErr
	}
	if c.registration == nil {
		return err
	}
	uid, version := c.registration.GetUID(), c.registration.GetResourceVersion()
	return errors.Join(err, client.IgnoreNotFound(c.Delete(ctx, c.registration,
		client.Preconditions{UID: &uid, ResourceVersion: &version})))
}

const providerConfigUIDAnnotation = "busbar.crossplane.io/provider-config-uid"

func requireExistingUsage(ctx context.Context, reader client.Reader, pc client.Object, mg resource.Managed, usage client.Object, configKind string) error {
	refused := errors.New("referenced ProviderConfig is terminating and requires an existing usage bound to its UID")
	if mg.GetUID() == "" || pc.GetUID() == "" {
		return refused
	}
	key := client.ObjectKey{Namespace: mg.GetNamespace(), Name: string(mg.GetUID())}
	if err := reader.Get(ctx, key, usage); err != nil {
		if apierrors.IsNotFound(err) {
			return refused
		}
		return fmt.Errorf("%w: %w", refused, err)
	}
	kind, name := usageConfigRef(usage)
	if meta.WasDeleted(usage) || !metav1.IsControlledBy(usage, mg) || kind != configKind || name != pc.GetName() ||
		usage.GetAnnotations()[providerConfigUIDAnnotation] != string(pc.GetUID()) {
		return refused
	}
	return nil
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

func usageConfigRef(obj client.Object) (kind, name string) {
	switch usage := obj.(type) {
	case *cluster.ProviderConfigUsage:
		kind, name = cluster.ProviderConfigKind, usage.GetProviderConfigReference().Name
	case *namespaced.ProviderConfigUsage:
		ref := usage.GetProviderConfigReference()
		kind, name = ref.Kind, ref.Name
	}
	return kind, name
}

func setUsageLabel(obj client.Object) {
	kind, name := usageConfigRef(obj)
	if kind == "" {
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
