// Package testkit builds a service on a fake cluster for the tests of the
// packages around the core.
package testkit

import (
	"bytes"
	"testing"

	"github.com/doctum-consilium/dbaas-agent/internal/cluster"
	"github.com/doctum-consilium/dbaas-agent/internal/core"
	"github.com/doctum-consilium/dbaas-agent/internal/guard"
	"github.com/doctum-consilium/dbaas-agent/internal/quota"
)

// Quotas is the quota file of the tests.
const Quotas = `
defaults: {instances: 2, storage: 20Gi, cpu: "2", memory: 4Gi}
teams:
  paiement: {}
  data: {instances: 1, storage: 10Gi}
`

// Kit is a service with everything a test may inspect.
type Kit struct {
	Service *core.Service
	Fake    *cluster.Fake
	Journal *bytes.Buffer
}

// New builds a service on an empty fake cluster.
func New(t *testing.T, change ...func(*core.Options)) *Kit {
	t.Helper()
	quotas, err := quota.Parse([]byte(Quotas))
	if err != nil {
		t.Fatal(err)
	}
	k := &Kit{Fake: cluster.NewFake(), Journal: &bytes.Buffer{}}
	opts := core.Options{Quotas: quotas, Audit: guard.NewAudit(nil, k.Journal)}
	for _, c := range change {
		c(&opts)
	}
	if k.Service, err = core.New(k.Fake, opts); err != nil {
		t.Fatal(err)
	}
	return k
}
