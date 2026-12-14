package controller

import (
	"context"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/ratelimiter"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// LimitReconcile enforces a shared token bucket at dispatch time.
func LimitReconcile(inner reconcile.Reconciler, limiter ratelimiter.RateLimiter) reconcile.Reconciler {
	bucket, ok := limiter.(*ratelimiter.BucketRateLimiter)
	if !ok || bucket == nil {
		return inner
	}
	return reconcile.Func(func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
		if err := bucket.Wait(ctx); err != nil {
			return reconcile.Result{RequeueAfter: time.Second}, nil //nolint:nilerr // rate-limited dispatch requeues without failing reconciliation
		}
		return inner.Reconcile(ctx, req)
	})
}
