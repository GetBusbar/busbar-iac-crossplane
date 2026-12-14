package clients

import (
	"context"
	"crypto/sha256"
	"fmt"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// labelSafeUsageClient preserves the upstream tracker's references and ownership
// while adapting its label at the point where the usage is written.
type labelSafeUsageClient struct {
	client.Client
}

func (c labelSafeUsageClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	setUsageLabel(obj)
	return c.Client.Create(ctx, obj, opts...)
}

func (c labelSafeUsageClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	setUsageLabel(obj)
	return c.Client.Update(ctx, obj, opts...)
}

func setUsageLabel(obj client.Object) {
	labels := obj.GetLabels()
	name, ok := labels[xpv1.LabelKeyProviderName]
	if !ok || len(validation.IsValidLabelValue(name)) == 0 {
		return
	}
	sum := sha256.Sum256([]byte(name))
	labels[xpv1.LabelKeyProviderName] = fmt.Sprintf("sha256-%x", sum[:24])
	obj.SetLabels(labels)
}
