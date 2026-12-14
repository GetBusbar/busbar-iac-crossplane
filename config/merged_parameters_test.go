package config

import (
	"testing"

	clusterv1alpha1 "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster/busbar/v1alpha1"
	namespacedv1alpha1 "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced/busbar/v1alpha1"
)

func TestMergedParametersForProviderZeroValuesWin(t *testing.T) {
	no, yes := false, true
	zero, ten := float64(0), float64(10)
	empty, nonEmpty := "", "initial"

	for _, tc := range []struct {
		name string
		obj  interface {
			GetMergedParameters(bool) (map[string]any, error)
		}
		want map[string]any
	}{
		{
			name: "cluster Hook",
			obj: &clusterv1alpha1.Hook{
				Spec: clusterv1alpha1.HookSpec{
					ForProvider: clusterv1alpha1.HookParameters{
						Global:    &no,
						Default:   &no,
						Priority:  &zero,
						TimeoutMs: &zero,
						Module:    &empty,
						Prompt:    &empty,
						User:      &empty,
						Webhook:   &empty,
						Socket:    &empty,
					},
					InitProvider: clusterv1alpha1.HookInitParameters{
						Global:    &yes,
						Default:   &yes,
						Priority:  &ten,
						TimeoutMs: &ten,
						Module:    &nonEmpty,
						Prompt:    &nonEmpty,
						User:      &nonEmpty,
						Webhook:   &nonEmpty,
						Socket:    &nonEmpty,
					},
				},
			},
			want: map[string]any{
				"global":     false,
				"default":    false,
				"priority":   float64(0),
				"timeout_ms": float64(0),
				"module":     "",
				"prompt":     "",
				"user":       "",
				"webhook":    "",
				"socket":     "",
			},
		},
		{
			name: "namespaced Hook",
			obj: &namespacedv1alpha1.Hook{
				Spec: namespacedv1alpha1.HookSpec{
					ForProvider: namespacedv1alpha1.HookParameters{
						Global:    &no,
						Default:   &no,
						Priority:  &zero,
						TimeoutMs: &zero,
						Module:    &empty,
						Prompt:    &empty,
						User:      &empty,
						Webhook:   &empty,
						Socket:    &empty,
					},
					InitProvider: namespacedv1alpha1.HookInitParameters{
						Global:    &yes,
						Default:   &yes,
						Priority:  &ten,
						TimeoutMs: &ten,
						Module:    &nonEmpty,
						Prompt:    &nonEmpty,
						User:      &nonEmpty,
						Webhook:   &nonEmpty,
						Socket:    &nonEmpty,
					},
				},
			},
			want: map[string]any{
				"global":     false,
				"default":    false,
				"priority":   float64(0),
				"timeout_ms": float64(0),
				"module":     "",
				"prompt":     "",
				"user":       "",
				"webhook":    "",
				"socket":     "",
			},
		},
		{
			name: "cluster VirtualKey",
			obj: &clusterv1alpha1.VirtualKey{
				Spec: clusterv1alpha1.VirtualKeySpec{
					ForProvider: clusterv1alpha1.VirtualKeyParameters{
						Enabled:   &no,
						Group:     &empty,
						ExpiresAt: &zero,
						ExpiresIn: &empty,
						Issue:     &empty,
						Name:      &empty,
					},
					InitProvider: clusterv1alpha1.VirtualKeyInitParameters{
						Enabled:   &yes,
						Group:     &nonEmpty,
						ExpiresAt: &ten,
						ExpiresIn: &nonEmpty,
						Issue:     &nonEmpty,
						Name:      &nonEmpty,
					},
				},
			},
			want: map[string]any{
				"enabled":    false,
				"group":      "",
				"expires_at": float64(0),
				"expires_in": "",
				"issue":      "",
				"name":       "",
			},
		},
		{
			name: "namespaced VirtualKey",
			obj: &namespacedv1alpha1.VirtualKey{
				Spec: namespacedv1alpha1.VirtualKeySpec{
					ForProvider: namespacedv1alpha1.VirtualKeyParameters{
						Enabled:   &no,
						Group:     &empty,
						ExpiresAt: &zero,
						ExpiresIn: &empty,
						Issue:     &empty,
						Name:      &empty,
					},
					InitProvider: namespacedv1alpha1.VirtualKeyInitParameters{
						Enabled:   &yes,
						Group:     &nonEmpty,
						ExpiresAt: &ten,
						ExpiresIn: &nonEmpty,
						Issue:     &nonEmpty,
						Name:      &nonEmpty,
					},
				},
			},
			want: map[string]any{
				"enabled":    false,
				"group":      "",
				"expires_at": float64(0),
				"expires_in": "",
				"issue":      "",
				"name":       "",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.obj.GetMergedParameters(true)
			if err != nil {
				t.Fatal(err)
			}
			for attr, want := range tc.want {
				if got[attr] != want {
					t.Errorf("%s: got %#v, want %#v", attr, got[attr], want)
				}
			}
		})
	}
}
