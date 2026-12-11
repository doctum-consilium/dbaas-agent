package cluster

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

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
	opts RealOptions
}

// RealOptions bounds what the service asks of the Kubernetes API: on a
// shared cluster, the API server is a resource like the others.
type RealOptions struct {
	// Timeout bounds every call.
	Timeout time.Duration
	// QPS and Burst bound the rate of calls, on the client side.
	QPS   float32
	Burst int
	// PageSize is the number of objects asked per page of a list.
	PageSize int64
}

// DefaultRealOptions is used for the fields left at zero.
var DefaultRealOptions = RealOptions{Timeout: 15 * time.Second, QPS: 5, Burst: 10, PageSize: 100}

func (o RealOptions) withDefaults() RealOptions {
	if o.Timeout <= 0 {
		o.Timeout = DefaultRealOptions.Timeout
	}
	if o.QPS <= 0 {
		o.QPS = DefaultRealOptions.QPS
	}
	if o.Burst <= 0 {
		o.Burst = DefaultRealOptions.Burst
	}
	if o.PageSize <= 0 {
		o.PageSize = DefaultRealOptions.PageSize
	}
	return o
}

// apply writes the bounds in a client configuration.
func (o RealOptions) apply(cfg *rest.Config) {
	cfg.Timeout = o.Timeout
	cfg.QPS = o.QPS
	cfg.Burst = o.Burst
	cfg.UserAgent = "dbaas-agent"
	cfg.WarningHandler = &warnings{log: slog.New(slog.NewJSONHandler(os.Stderr, nil)), seen: map[string]bool{}}
}

// warnings writes the warnings of the API server as JSON lines, like the
// rest of the service's log, and each distinct one only once: the client's
// default handler writes plain text, on every call.
type warnings struct {
	log  *slog.Logger
	mu   sync.Mutex
	seen map[string]bool
}

// maxWarnings bounds the memory of what was already written.
const maxWarnings = 100

func (w *warnings) HandleWarningHeader(code int, _ string, text string) {
	if code != 299 || text == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.seen[text] || len(w.seen) >= maxWarnings {
		return
	}
	w.seen[text] = true
	w.log.Warn("avertissement de l'API Kubernetes", "texte", text)
}

// NewReal builds a client from the pod's ServiceAccount when running in a
// cluster, and from the kubeconfig (KUBECONFIG or ~/.kube/config) otherwise.
func NewReal(opts RealOptions) (*Real, error) {
	opts = opts.withDefaults()
	cfg, err := rest.InClusterConfig()
	if err != nil {
		rules := clientcmd.NewDefaultClientConfigLoadingRules()
		cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, nil).ClientConfig()
		if err != nil {
			return nil, fmt.Errorf("aucun accès au cluster : %w", err)
		}
	}
	opts.apply(cfg)
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	core, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Real{dyn: dyn, core: core, opts: opts}, nil
}

// bound gives a call its deadline. The client has a timeout of its own;
// this one also covers the wait behind the client-side rate limiter.
func (r *Real) bound(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, r.opts.withDefaults().Timeout)
}

// maxPages stops a list that never ends: 100 pages of 100 objects is far
// more than one team namespace holds.
const maxPages = 100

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
	ctx, cancel := r.bound(ctx)
	defer cancel()
	o, err := r.resource(kind, namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, translate(err)
	}
	return o.Object, nil
}

func (r *Real) List(ctx context.Context, kind Kind, namespace string) ([]Object, error) {
	ctx, cancel := r.bound(ctx)
	defer cancel()
	out := []Object{}
	options := metav1.ListOptions{Limit: r.opts.withDefaults().PageSize}
	for range maxPages {
		list, err := r.resource(kind, namespace).List(ctx, options)
		if err != nil {
			return nil, translate(err)
		}
		for _, item := range list.Items {
			out = append(out, item.Object)
		}
		if options.Continue = list.GetContinue(); options.Continue == "" {
			return out, nil
		}
	}
	return nil, fmt.Errorf("liste de %s trop longue dans %s : plus de %d pages", resources[kind], namespace, maxPages)
}

func (r *Real) Create(ctx context.Context, kind Kind, namespace string, obj Object, dryRun bool) (Object, error) {
	ctx, cancel := r.bound(ctx)
	defer cancel()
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
	ctx, cancel := r.bound(ctx)
	defer cancel()
	u := &unstructured.Unstructured{Object: obj}
	o, err := r.resource(kind, namespace).Update(ctx, u, metav1.UpdateOptions{DryRun: dryRunOption(dryRun)})
	if err != nil {
		return nil, translate(err)
	}
	return o.Object, nil
}

func (r *Real) Delete(ctx context.Context, kind Kind, namespace, name string, dryRun bool) error {
	ctx, cancel := r.bound(ctx)
	defer cancel()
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
	ctx, cancel := r.bound(ctx)
	defer cancel()
	// The API server echoes the created Secret. The echo is dropped here:
	// nothing above this line ever holds a Secret read from the cluster.
	_, err := r.core.CoreV1().Secrets(namespace).Create(ctx, s, metav1.CreateOptions{DryRun: dryRunOption(dryRun)})
	return translate(err)
}

// Guard reads the ResourceQuota and the LimitRange of a team namespace, by
// name: the service has no right to list them, nor to write them.
func (r *Real) Guard(ctx context.Context, namespace string) (*Guard, error) {
	ctx, cancel := r.bound(ctx)
	defer cancel()
	rq, err := r.core.CoreV1().ResourceQuotas(namespace).Get(ctx, GuardName, metav1.GetOptions{})
	if err != nil {
		return nil, translate(err)
	}
	g := &Guard{Hard: map[string]string{}}
	for name, q := range rq.Spec.Hard {
		g.Hard[string(name)] = q.String()
	}
	_, err = r.core.CoreV1().LimitRanges(namespace).Get(ctx, GuardName, metav1.GetOptions{})
	switch {
	case err == nil:
		g.LimitRange = true
	case !apierrors.IsNotFound(err):
		return nil, translate(err)
	}
	return g, nil
}

// Supports asks the discovery API. It takes no context: the client's own
// timeout bounds it.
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
	ctx, cancel := r.bound(ctx)
	defer cancel()
	classes := r.core.StorageV1().StorageClasses()
	if storageClass != "" {
		sc, err := classes.Get(ctx, storageClass, metav1.GetOptions{})
		if err != nil {
			return false, translate(err)
		}
		return sc.AllowVolumeExpansion != nil && *sc.AllowVolumeExpansion, nil
	}
	options := metav1.ListOptions{Limit: r.opts.withDefaults().PageSize}
	for range maxPages {
		list, err := classes.List(ctx, options)
		if err != nil {
			return false, translate(err)
		}
		for _, sc := range list.Items {
			if sc.Annotations[defaultClassAnnotation] == "true" {
				return sc.AllowVolumeExpansion != nil && *sc.AllowVolumeExpansion, nil
			}
		}
		if options.Continue = list.Continue; options.Continue == "" {
			break
		}
	}
	return false, fmt.Errorf("%w : aucune StorageClass par défaut", ErrNotFound)
}

var _ Gateway = (*Real)(nil)
