// Package cluster is the only door to Kubernetes.
//
// Every other package talks to the cluster through Gateway. It has two
// implementations: Real (client-go, dynamic client) and Fake (in memory, for
// unit tests and for the demo without a cluster).
//
// The interface is deliberately narrow. It can create a Secret but has no
// method to read one: the service cannot leak a password it cannot fetch.
package cluster

import (
	"context"
	"errors"
)

// Kind names one of the CloudNativePG resources the service manages.
type Kind string

const (
	KindCluster  Kind = "Cluster"
	KindDatabase Kind = "Database"
	KindBackup   Kind = "Backup"
)

// Group and Version of the CloudNativePG API.
const (
	Group      = "postgresql.cnpg.io"
	Version    = "v1"
	APIVersion = Group + "/" + Version
)

// Object is a Kubernetes object in its JSON form.
type Object = map[string]any

// Errors returned by a Gateway. Implementations wrap them with details.
var (
	ErrNotFound      = errors.New("objet introuvable")
	ErrAlreadyExists = errors.New("objet déjà existant")
	ErrConflict      = errors.New("objet modifié entre-temps")
	ErrForbidden     = errors.New("refusé par le RBAC du cluster")
	ErrInvalid       = errors.New("refusé par la validation du cluster")
)

// GuardName is the name of the ResourceQuota and of the LimitRange that
// the administrator puts in every team namespace.
const GuardName = "dbaas-agent"

// Guard is what Kubernetes itself enforces in a team namespace.
type Guard struct {
	// Hard is the "hard" section of the ResourceQuota.
	Hard map[string]string
	// LimitRange tells whether the LimitRange is there too.
	LimitRange bool
}

// Secret is a write-only description of a Kubernetes Secret.
type Secret struct {
	Name   string
	Type   string
	Labels map[string]string
	Data   map[string]string
	// Owner, when set, makes Kubernetes delete the Secret with its owner.
	Owner *Owner
}

// Owner identifies the object that owns a Secret.
type Owner struct {
	Kind Kind
	Name string
	UID  string
}

// Gateway is the full list of things the service can do to a cluster.
// When dryRun is true the write is validated by the API server
// (dryRun=All) and nothing is persisted.
type Gateway interface {
	Get(ctx context.Context, kind Kind, namespace, name string) (Object, error)
	List(ctx context.Context, kind Kind, namespace string) ([]Object, error)
	Create(ctx context.Context, kind Kind, namespace string, obj Object, dryRun bool) (Object, error)
	Update(ctx context.Context, kind Kind, namespace string, obj Object, dryRun bool) (Object, error)
	Delete(ctx context.Context, kind Kind, namespace, name string, dryRun bool) error

	// CreateSecret is the only Secret operation. There is no read.
	CreateSecret(ctx context.Context, namespace string, secret Secret, dryRun bool) error

	// Guard returns what bounds a team namespace on the Kubernetes side:
	// the ResourceQuota and the LimitRange named GuardName. ErrNotFound
	// when the ResourceQuota is absent.
	Guard(ctx context.Context, namespace string) (*Guard, error)

	// Supports tells whether the installed operator serves this kind.
	Supports(ctx context.Context, kind Kind) (bool, error)
	// StorageExpandable tells whether volumes of this StorageClass can grow.
	// An empty name means the default StorageClass.
	StorageExpandable(ctx context.Context, storageClass string) (bool, error)
}
