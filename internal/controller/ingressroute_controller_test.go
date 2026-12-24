package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// wireClient holds one object as raw JSON and applies writes the way the API
// server does. The controller-runtime fake client stores our partial Go type,
// so it can't show fields being lost.
type wireClient struct {
	client.Client
	obj       map[string]any
	lastPatch map[string]any
}

func (c *wireClient) Get(_ context.Context, _ client.ObjectKey, out client.Object, _ ...client.GetOption) error {
	b, err := json.Marshal(c.obj)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func (c *wireClient) Update(_ context.Context, in client.Object, _ ...client.UpdateOption) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	c.obj = nil
	return json.Unmarshal(b, &c.obj)
}

func (c *wireClient) Patch(_ context.Context, in client.Object, p client.Patch, _ ...client.PatchOption) error {
	b, err := p.Data(in)
	if err != nil {
		return err
	}
	c.lastPatch = nil
	if err := json.Unmarshal(b, &c.lastPatch); err != nil {
		return err
	}
	c.obj = mergePatch(c.obj, c.lastPatch)
	return nil
}

func mergePatch(dst, patch map[string]any) map[string]any {
	if dst == nil {
		dst = map[string]any{}
	}
	for k, v := range patch {
		switch v := v.(type) {
		case nil:
			delete(dst, k)
		case map[string]any:
			sub, _ := dst[k].(map[string]any)
			dst[k] = mergePatch(sub, v)
		default:
			dst[k] = v
		}
	}
	return dst
}

func TestFinalizerWritesPreserveSpec(t *testing.T) {
	const spec = `{
		"entryPoints": ["websecure"],
		"routes": [{
			"match": "Host(` + "`app.example.com`" + `)",
			"kind": "Rule",
			"services": [{"name": "app", "kind": "Service", "port": 8080}]
		}],
		"tls": {"secretName": "tls.app"}
	}`

	tests := map[string]struct {
		metadata string
		want     []any
	}{
		"add": {
			metadata: `{"finalizers": ["other/finalizer"]}`,
			want:     []any{"other/finalizer", finalizer},
		},
		"migrate": {
			metadata: `{"finalizers": ["` + oldFinalizer + `"]}`,
			want:     []any{finalizer},
		},
		"delete": {
			metadata: `{"finalizers": ["other/finalizer", "` + oldFinalizer + `"], "deletionTimestamp": "2026-01-01T00:00:00Z"}`,
			want:     []any{"other/finalizer"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var wantSpec, metadata map[string]any
			for in, out := range map[string]*map[string]any{spec: &wantSpec, tt.metadata: &metadata} {
				if err := json.Unmarshal([]byte(in), out); err != nil {
					t.Fatal(err)
				}
			}
			metadata["name"], metadata["namespace"], metadata["resourceVersion"] = "app", "default", "42"

			var gotSpec map[string]any
			if err := json.Unmarshal([]byte(spec), &gotSpec); err != nil {
				t.Fatal(err)
			}
			c := &wireClient{obj: map[string]any{
				"apiVersion": "traefik.io/v1alpha1",
				"kind":       "IngressRoute",
				"metadata":   metadata,
				"spec":       gotSpec,
			}}

			r := &IngressRouteReconciler{Client: c, Log: logr.Discard()}
			req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "app"}}
			if _, err := r.Reconcile(context.Background(), req); err != nil {
				t.Fatal(err)
			}

			if !reflect.DeepEqual(c.obj["spec"], any(wantSpec)) {
				t.Errorf("spec changed:\n got %v\nwant %v", c.obj["spec"], wantSpec)
			}
			meta := c.obj["metadata"].(map[string]any)
			if !reflect.DeepEqual(meta["finalizers"], any(tt.want)) {
				t.Errorf("finalizers = %v, want %v", meta["finalizers"], tt.want)
			}
			// A merge patch replaces the whole finalizer list, so it must carry
			// the resourceVersion or it could drop someone else's finalizer.
			pm, _ := c.lastPatch["metadata"].(map[string]any)
			if pm["resourceVersion"] != "42" {
				t.Errorf("patch has no optimistic lock: %v", c.lastPatch)
			}
		})
	}
}
