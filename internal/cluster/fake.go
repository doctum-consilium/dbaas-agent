package cluster

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// Write records one call that would change the cluster.
type Write struct {
	Verb      string
	Kind      string
	Namespace string
	Name      string
	DryRun    bool
}

// Fake is an in-memory cluster. It behaves like an operator that succeeds
// at once: a created Cluster is healthy, a created Backup is completed.
type Fake struct {
	mu      sync.Mutex
	objects map[string]Object
	secrets map[string]Secret
	classes map[string]bool
	serial  int

	// DefaultStorageClass is used when a Cluster names no StorageClass.
	DefaultStorageClass string
	// NoDatabaseKind simulates an operator older than the Database CRD.
	NoDatabaseKind bool
	// Guards holds the ResourceQuota of a namespace. A namespace without
	// an entry gets a quota of zero, unless NoGuard is set: most
	// tests are not about the namespace's quota.
	Guards  map[string]*Guard
	NoGuard bool
	// Fail, when set, lets a test make any call fail.
	Fail func(w Write) error

	writes []Write
}

// NewFake returns an empty cluster with one expandable StorageClass.
func NewFake() *Fake {
	return &Fake{
		objects:             map[string]Object{},
		secrets:             map[string]Secret{},
		classes:             map[string]bool{"standard": true},
		DefaultStorageClass: "standard",
	}
}

func key(kind Kind, namespace, name string) string {
	return string(kind) + "/" + namespace + "/" + name
}

func clone(o Object) Object { return runtime.DeepCopyJSON(o) }

// SetStorageClass declares a StorageClass and whether it can grow volumes.
func (f *Fake) SetStorageClass(name string, expandable bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.classes[name] = expandable
}

// Writes returns every recorded call, dry runs included.
func (f *Fake) Writes() []Write {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Write(nil), f.writes...)
}

// RealWrites returns the calls that actually changed the cluster.
func (f *Fake) RealWrites() []Write {
	var out []Write
	for _, w := range f.Writes() {
		if !w.DryRun {
			out = append(out, w)
		}
	}
	return out
}

// DryRuns returns the calls made with dryRun=All.
func (f *Fake) DryRuns() []Write {
	var out []Write
	for _, w := range f.Writes() {
		if w.DryRun {
			out = append(out, w)
		}
	}
	return out
}

// SecretForTest returns a stored Secret. It is not part of Gateway:
// only tests can read what the service wrote.
func (f *Fake) SecretForTest(namespace, name string) (Secret, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.secrets[namespace+"/"+name]
	return s, ok
}

// SecretCount returns the number of Secrets in a namespace.
func (f *Fake) SecretCount(namespace string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for k := range f.secrets {
		if len(k) > len(namespace) && k[:len(namespace)+1] == namespace+"/" {
			n++
		}
	}
	return n
}

func (f *Fake) record(w Write) error {
	f.writes = append(f.writes, w)
	if f.Fail != nil {
		return f.Fail(w)
	}
	return nil
}

func (f *Fake) Get(_ context.Context, kind Kind, namespace, name string) (Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.objects[key(kind, namespace, name)]
	if !ok {
		return nil, fmt.Errorf("%w : %s %s/%s", ErrNotFound, kind, namespace, name)
	}
	return clone(o), nil
}

func (f *Fake) List(_ context.Context, kind Kind, namespace string) ([]Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	prefix := key(kind, namespace, "")
	for k := range f.objects {
		if len(k) > len(prefix) && k[:len(prefix)] == prefix {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	out := make([]Object, 0, len(names))
	for _, k := range names {
		out = append(out, clone(f.objects[k]))
	}
	return out, nil
}

func (f *Fake) Create(_ context.Context, kind Kind, namespace string, obj Object, dryRun bool) (Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name, _, _ := unstructured.NestedString(obj, "metadata", "name")
	if err := f.record(Write{"create", string(kind), namespace, name, dryRun}); err != nil {
		return nil, err
	}
	if name == "" {
		return nil, fmt.Errorf("%w : metadata.name manquant", ErrInvalid)
	}
	if kind == KindDatabase && f.NoDatabaseKind {
		return nil, fmt.Errorf("%w : la ressource Database n'est pas servie", ErrNotFound)
	}
	k := key(kind, namespace, name)
	if _, exists := f.objects[k]; exists {
		return nil, fmt.Errorf("%w : %s %s/%s", ErrAlreadyExists, kind, namespace, name)
	}
	o := clone(obj)
	f.serial++
	_ = unstructured.SetNestedField(o, namespace, "metadata", "namespace")
	_ = unstructured.SetNestedField(o, fmt.Sprintf("uid-%04d", f.serial), "metadata", "uid")
	_ = unstructured.SetNestedField(o, "1", "metadata", "resourceVersion")
	f.operate(kind, o)
	if !dryRun {
		f.objects[k] = o
	}
	return clone(o), nil
}

// operate plays the operator: it fills the status as a healthy run would.
func (f *Fake) operate(kind Kind, o Object) {
	switch kind {
	case KindCluster:
		n, _, _ := unstructured.NestedInt64(o, "spec", "instances")
		_ = unstructured.SetNestedField(o, "Cluster in healthy state", "status", "phase")
		_ = unstructured.SetNestedField(o, n, "status", "instances")
		_ = unstructured.SetNestedField(o, n, "status", "readyInstances")
	case KindBackup:
		_ = unstructured.SetNestedField(o, "completed", "status", "phase")
		_ = unstructured.SetNestedField(o, "2026-01-01T00:00:00Z", "status", "stoppedAt")
	case KindDatabase:
		_ = unstructured.SetNestedField(o, true, "status", "applied")
	}
}

func (f *Fake) Update(_ context.Context, kind Kind, namespace string, obj Object, dryRun bool) (Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name, _, _ := unstructured.NestedString(obj, "metadata", "name")
	if err := f.record(Write{"update", string(kind), namespace, name, dryRun}); err != nil {
		return nil, err
	}
	k := key(kind, namespace, name)
	current, ok := f.objects[k]
	if !ok {
		return nil, fmt.Errorf("%w : %s %s/%s", ErrNotFound, kind, namespace, name)
	}
	have, _, _ := unstructured.NestedString(current, "metadata", "resourceVersion")
	sent, _, _ := unstructured.NestedString(obj, "metadata", "resourceVersion")
	if sent != "" && sent != have {
		return nil, fmt.Errorf("%w : %s %s/%s", ErrConflict, kind, namespace, name)
	}
	o := clone(obj)
	v, _ := strconv.Atoi(have)
	_ = unstructured.SetNestedField(o, strconv.Itoa(v+1), "metadata", "resourceVersion")
	f.operate(kind, o)
	if !dryRun {
		f.objects[k] = o
	}
	return clone(o), nil
}

func (f *Fake) Delete(_ context.Context, kind Kind, namespace, name string, dryRun bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record(Write{"delete", string(kind), namespace, name, dryRun}); err != nil {
		return err
	}
	k := key(kind, namespace, name)
	o, ok := f.objects[k]
	if !ok {
		return fmt.Errorf("%w : %s %s/%s", ErrNotFound, kind, namespace, name)
	}
	if dryRun {
		return nil
	}
	delete(f.objects, k)
	// Like the Kubernetes garbage collector: owned Secrets go with the owner.
	uid, _, _ := unstructured.NestedString(o, "metadata", "uid")
	for sk, s := range f.secrets {
		if s.Owner != nil && s.Owner.UID == uid {
			delete(f.secrets, sk)
		}
	}
	return nil
}

func (f *Fake) CreateSecret(_ context.Context, namespace string, secret Secret, dryRun bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record(Write{"create", "Secret", namespace, secret.Name, dryRun}); err != nil {
		return err
	}
	k := namespace + "/" + secret.Name
	if _, exists := f.secrets[k]; exists {
		return fmt.Errorf("%w : Secret %s", ErrAlreadyExists, k)
	}
	if !dryRun {
		f.secrets[k] = secret
	}
	return nil
}

// zeroGuard is a ResourceQuota of zero everywhere: never looser than the
// quota of a team, so the service accepts it. The fake has no pods to count.
func zeroGuard() *Guard {
	return &Guard{LimitRange: true, Hard: map[string]string{
		"limits.cpu": "0", "limits.memory": "0", "requests.storage": "0", "count/clusters.postgresql.cnpg.io": "0",
	}}
}

func (f *Fake) Guard(_ context.Context, namespace string) (*Guard, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if g, ok := f.Guards[namespace]; ok {
		return g, nil
	}
	if f.NoGuard {
		return nil, fmt.Errorf("%w : ResourceQuota %s/%s", ErrNotFound, namespace, GuardName)
	}
	return zeroGuard(), nil
}

func (f *Fake) Supports(_ context.Context, kind Kind) (bool, error) {
	return !(kind == KindDatabase && f.NoDatabaseKind), nil
}

func (f *Fake) StorageExpandable(_ context.Context, storageClass string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if storageClass == "" {
		storageClass = f.DefaultStorageClass
	}
	expandable, ok := f.classes[storageClass]
	if !ok {
		return false, fmt.Errorf("%w : StorageClass %s", ErrNotFound, storageClass)
	}
	return expandable, nil
}

var _ Gateway = (*Fake)(nil)
