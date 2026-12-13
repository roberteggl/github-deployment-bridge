// SPDX-FileCopyrightText: 2026 Robert Eggl <robert@eggl.dev>
//
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"fmt"
	"strings"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/roberteggl/github-deployment-bridge/internal/deployment"
	"github.com/roberteggl/github-deployment-bridge/pkg/metadata"
)

var workloadKinds = map[string]schema.GroupVersionKind{
	"Deployment":  {Group: "apps", Version: "v1", Kind: "Deployment"},
	"StatefulSet": {Group: "apps", Version: "v1", Kind: "StatefulSet"},
	"DaemonSet":   {Group: "apps", Version: "v1", Kind: "DaemonSet"},
}

// WorkloadFinder resolves container images for workloads owned by Flux sources.
type WorkloadFinder struct {
	Client client.Client
}

// ImagesForKustomization returns images for workloads in the Kustomization inventory.
func (f *WorkloadFinder) ImagesForKustomization(ctx context.Context, ks *kustomizev1.Kustomization) ([]deployment.WorkloadImage, error) {
	if ks.Status.Inventory == nil {
		return nil, nil
	}
	ids := make([]string, 0, len(ks.Status.Inventory.Entries))
	for _, entry := range ks.Status.Inventory.Entries {
		ids = append(ids, entry.ID)
	}
	return f.ImagesFromInventory(ctx, ids)
}

// ImagesForHelmRelease returns images for workloads in the HelmRelease inventory.
// Requires Flux helm-controller ≥ 1.5 / Flux ≥ 2.8 (empty inventory → no reports).
func (f *WorkloadFinder) ImagesForHelmRelease(ctx context.Context, hr *helmv2.HelmRelease) ([]deployment.WorkloadImage, error) {
	if hr.Status.Inventory == nil {
		return nil, nil
	}
	ids := make([]string, 0, len(hr.Status.Inventory.Entries))
	for _, entry := range hr.Status.Inventory.Entries {
		ids = append(ids, entry.ID)
	}
	return f.ImagesFromInventory(ctx, ids)
}

// ImagesFromInventory resolves Deployments, StatefulSets, and DaemonSets from
// Flux inventory IDs (`<ns>_<name>_<group>_<kind>`). ReplicaSets resolve via owner refs.
func (f *WorkloadFinder) ImagesFromInventory(ctx context.Context, ids []string) ([]deployment.WorkloadImage, error) {
	var images []deployment.WorkloadImage
	seen := make(map[string]struct{})

	for _, id := range ids {
		ns, name, group, kind, err := parseInventoryID(id)
		if err != nil {
			continue
		}

		imgs, err := f.imagesForInventoryEntry(ctx, ns, name, group, kind)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		images = appendUniqueImages(images, seen, imgs)
	}

	return images, nil
}

func (f *WorkloadFinder) imagesForInventoryEntry(ctx context.Context, ns, name, group, kind string) ([]deployment.WorkloadImage, error) {
	switch kind {
	case "Deployment", "StatefulSet", "DaemonSet":
		return f.imagesFromWorkload(ctx, ns, name, kind)
	case "ReplicaSet":
		if group != "apps" {
			return nil, nil
		}
		return f.imagesFromReplicaSet(ctx, ns, name)
	default:
		// Ignore Jobs, CronJobs, and other kinds.
		return nil, nil
	}
}

func appendUniqueImages(dst []deployment.WorkloadImage, seen map[string]struct{}, imgs []deployment.WorkloadImage) []deployment.WorkloadImage {
	for _, img := range imgs {
		key := img.Kind + "/" + img.Namespace + "/" + img.Name + "/" + img.Image
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		dst = append(dst, img)
	}
	return dst
}

func (f *WorkloadFinder) imagesFromWorkload(ctx context.Context, namespace, name, kind string) ([]deployment.WorkloadImage, error) {
	gvk, ok := workloadKinds[kind]
	if !ok {
		return nil, fmt.Errorf("unsupported workload kind %q", kind)
	}

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	key := types.NamespacedName{Namespace: namespace, Name: name}
	if err := f.Client.Get(ctx, key, obj); err != nil {
		return nil, err
	}

	annotations := mergeWorkloadAnnotations(obj)
	out, found, err := imagesFromContainerSlice(obj, namespace, name, kind, annotations, "containers")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}

	// Include init containers as well - they may carry the application image.
	initImgs, _, err := imagesFromContainerSlice(obj, namespace, name, kind, annotations, "initContainers")
	if err != nil {
		return nil, err
	}
	return append(out, initImgs...), nil
}

func imagesFromContainerSlice(
	obj *unstructured.Unstructured,
	namespace, name, kind string,
	annotations map[string]string,
	field string,
) ([]deployment.WorkloadImage, bool, error) {
	containers, found, err := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", field)
	if err != nil {
		return nil, false, fmt.Errorf("read %s for %s/%s: %w", field, kind, name, err)
	}
	if !found {
		return nil, false, nil
	}

	var out []deployment.WorkloadImage
	for _, c := range containers {
		m, ok := c.(map[string]any)
		if !ok {
			continue
		}
		image, _, _ := unstructured.NestedString(m, "image")
		if image == "" {
			continue
		}
		out = append(out, deployment.WorkloadImage{
			Namespace:   namespace,
			Kind:        kind,
			Name:        name,
			Image:       image,
			Annotations: annotations,
		})
	}
	return out, true, nil
}

// mergeWorkloadAnnotations returns bridge annotations from the workload and its pod template.
// Workload metadata.annotations take precedence over pod template annotations.
func mergeWorkloadAnnotations(obj *unstructured.Unstructured) map[string]string {
	out := map[string]string{}
	podAnn, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "annotations")
	for k, v := range podAnn {
		if strings.HasPrefix(k, metadata.AnnotationPrefix) {
			out[k] = v
		}
	}
	for k, v := range obj.GetAnnotations() {
		if strings.HasPrefix(k, metadata.AnnotationPrefix) {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (f *WorkloadFinder) imagesFromReplicaSet(ctx context.Context, namespace, name string) ([]deployment.WorkloadImage, error) {
	var rs appsv1.ReplicaSet
	if err := f.Client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &rs); err != nil {
		return nil, err
	}

	for _, owner := range rs.OwnerReferences {
		if owner.Controller != nil && *owner.Controller && owner.Kind == "Deployment" {
			return f.imagesFromWorkload(ctx, namespace, owner.Name, "Deployment")
		}
	}
	return nil, nil
}

// parseInventoryID parses Flux inventory IDs: <namespace>_<name>_<group>_<kind>
func parseInventoryID(id string) (namespace, name, group, kind string, err error) {
	parts := strings.Split(id, "_")
	if len(parts) != 4 {
		return "", "", "", "", fmt.Errorf("invalid inventory id %q", id)
	}
	return parts[0], parts[1], parts[2], parts[3], nil
}
