package controller

import (
	"context"
	"testing"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/ratelimiter"
	"golang.org/x/time/rate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestFreshWatchEventCannotSkipReservedDelay(t *testing.T) {
	bucket := &ratelimiter.BucketRateLimiter{Limiter: rate.NewLimiter(rate.Every(time.Hour), 1)}
	calls := 0
	r := LimitReconcile(reconcile.Func(func(context.Context, reconcile.Request) (reconcile.Result, error) {
		calls++
		return reconcile.Result{}, nil
	}), bucket)
	req := reconcile.Request{}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	for range 2 {
		result, err := r.Reconcile(ctx, req)
		if err != nil || result.RequeueAfter <= 0 {
			t.Fatalf("limited reconcile = %#v, %v", result, err)
		}
	}
	if calls != 1 {
		t.Fatalf("reconciler ran %d times with a single available token", calls)
	}
}
