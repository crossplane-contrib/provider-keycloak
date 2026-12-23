// Package externalname persists names discovered by Upjet during Observe.
package externalname

import (
	"context"

	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/pkg/errors"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// NewClient wraps the manager's Kubernetes client for both resource scopes.
func NewClient(cfg *rest.Config, options client.Options) (client.Client, error) {
	c, err := client.New(cfg, options)
	if err != nil {
		return nil, err
	}
	return &kubeClient{c}, nil
}

type kubeClient struct{ client.Client }

func (c *kubeClient) Status() client.SubResourceWriter {
	return &statusWriter{SubResourceWriter: c.Client.Status(), kube: c.Client}
}

type statusWriter struct {
	client.SubResourceWriter
	kube client.Client
}

// Async Create sets the name on a copy. Observe sets it on the live MR,
// but crossplane-runtime only saves that metadata when LateInitialize is
// allowed. The status response tells us what metadata actually persisted.
func (w *statusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	tr, ok := obj.(resource.Terraformed)
	name := meta.GetExternalName(obj)
	if !ok || len(opts) != 0 || name == "" || name != tr.GetID() || meta.WasDeleted(obj) {
		return w.SubResourceWriter.Update(ctx, obj, opts...)
	}

	// A status PUT ignores metadata. Clear the local key so decoding the
	// response into an existing annotations map cannot retain an unsaved name.
	delete(obj.GetAnnotations(), meta.AnnotationKeyExternalName)
	if err := w.SubResourceWriter.Update(ctx, obj); err != nil {
		meta.SetExternalName(obj, name)
		return err
	}
	if meta.GetExternalName(obj) != "" {
		return nil
	}

	// Only patch the missing annotation. A concurrent edit must conflict and
	// requeue rather than overwrite a name supplied since the status update.
	base := obj.DeepCopyObject().(client.Object)
	meta.SetExternalName(obj, name)
	patch := client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
	return errors.Wrap(w.kube.Patch(ctx, obj, patch), "cannot persist observed external name")
}
