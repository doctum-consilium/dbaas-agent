package cluster

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// resources maps each kind to its plural resource name.
var resources = map[Kind]string{
	KindCluster:  "clusters",
	KindDatabase: "databases",
	KindBackup:   "backups",
}

// Real talks to a Kubernetes cluster. CloudNativePG objects go through the
// dynamic client, so the service does not depend on the operator's Go module.
type Real struct {
	dyn  dynamic.Interface
	core kubernetes.Interface
}

// NewReal builds a client from the pod's ServiceAccount when running in a
// cluster, and from the kubeconfig (KUBECONFIG or ~/.kube/config) otherwise.
func NewReal() (*Real, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		rules := clientcmd.NewDefaultClientConfigLoadingRules()
		cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, nil).ClientConfig()
		if err != nil {
			return nil, fmt.Errorf("aucun accès au cluster : %w", err)
		}
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	core, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Real{dyn: dyn, core: core}, nil
}

func (r *Real) resource(kind Kind, namespace string) dynamic.ResourceInterface {
	gvr := schema.GroupVersionResource{Group: Group, Version: Version, Resource: resources[kind]}
	return r.dyn.Resource(gvr).Namespace(namespace)
}

func dryRunOption(dryRun bool) []string {
	if dryRun {
		return []string{metav1.DryRunAll}
	}
	return nil
}

// translate turns a Kubernetes error into one of the package errors.
// The API server message is kept: it explains the refusal to the user.
func translate(err error) error {
	switch {
	case err == nil:
		return nil
	case apierrors.IsNotFound(err):
		return fmt.Errorf("%w : %s", ErrNotFound, err.Error())
	case apierrors.IsAlreadyExists(err):
		return fmt.Errorf("%w : %s", ErrAlreadyExists, err.Error())
	case apierrors.IsConflict(err):
		return fmt.Errorf("%w : %s", ErrConflict, err.Error())
	case apierrors.IsForbidden(err):
		return fmt.Errorf("%w : %s", ErrForbidden, err.Error())
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		return fmt.Errorf("%w : %s", ErrInvalid, err.Error())
	default:
		return err
	}
}

func (r *Real) Get(ctx context.Context, kind Kind, namespace, name string) (Object, error) {
	o, err := r.resource(kind, namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, translate(err)
	}
	return o.Object, nil
}

func (r *Real) List(ctx context.Context, kind Kind, namespace string) ([]Object, error) {
	list, err := r.resource(kind, namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, translate(err)
	}
	out := make([]Object, 0, len(list.Items))
	for _, item := range list.Items {
		out = append(out, item.Object)
	}
	return out, nil
}

func (r *Real) Create(ctx context.Context, kind Kind, namespace string, obj Object, dryRun bool) (Object, error) {
	u := &unstructured.Unstructured{Object: obj}
	u.SetAPIVersion(APIVersion)
	u.SetKind(string(kind))
	o, err := r.resource(kind, namespace).Create(ctx, u, metav1.CreateOptions{DryRun: dryRunOption(dryRun)})
	if err != nil {
		return nil, translate(err)
	}
	return o.Object, nil
}

func (r *Real) Update(ctx context.Context, kind Kind, namespace string, obj Object, dryRun bool) (Object, error) {
	u := &unstructured.Unstructured{Object: obj}
	o, err := r.resource(kind, namespace).Update(ctx, u, metav1.UpdateOptions{DryRun: dryRunOption(dryRun)})
	if err != nil {
		return nil, translate(err)
	}
	return o.Object, nil
}

func (r *Real) Delete(ctx context.Context, kind Kind, namespace, name string, dryRun bool) error {
	return translate(r.resource(kind, namespace).Delete(ctx, name, metav1.DeleteOptions{DryRun: dryRunOption(dryRun)}))
}

func (r *Real) CreateSecret(ctx context.Context, namespace string, secret Secret, dryRun bool) error {
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secret.Name, Labels: secret.Labels},
		Type:       corev1.SecretType(secret.Type),
		StringData: secret.Data,
	}
	if secret.Owner != nil {
		s.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: APIVersion,
			Kind:       string(secret.Owner.Kind),
			Name:       secret.Owner.Name,
			UID:        types.UID(secret.Owner.UID),
		}}
	}
	// The API server echoes the created Secret. The echo is dropped here:
	// nothing above this line ever holds a Secret read from the cluster.
	_, err := r.core.CoreV1().Secrets(namespace).Create(ctx, s, metav1.CreateOptions{DryRun: dryRunOption(dryRun)})
	return translate(err)
}

func (r *Real) Supports(_ context.Context, kind Kind) (bool, error) {
	list, err := r.core.Discovery().ServerResourcesForGroupVersion(APIVersion)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, translate(err)
	}
	for _, res := range list.APIResources {
		if res.Name == resources[kind] {
			return true, nil
		}
	}
	return false, nil
}

const defaultClassAnnotation = "storageclass.kubernetes.io/is-default-class"

func (r *Real) StorageExpandable(ctx context.Context, storageClass string) (bool, error) {
	classes := r.core.StorageV1().StorageClasses()
	if storageClass != "" {
		sc, err := classes.Get(ctx, storageClass, metav1.GetOptions{})
		if err != nil {
			return false, translate(err)
		}
		return sc.AllowVolumeExpansion != nil && *sc.AllowVolumeExpansion, nil
	}
	list, err := classes.List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, translate(err)
	}
	for _, sc := range list.Items {
		if sc.Annotations[defaultClassAnnotation] == "true" {
			return sc.AllowVolumeExpansion != nil && *sc.AllowVolumeExpansion, nil
		}
	}
	return false, fmt.Errorf("%w : aucune StorageClass par défaut", ErrNotFound)
}

var _ Gateway = (*Real)(nil)
