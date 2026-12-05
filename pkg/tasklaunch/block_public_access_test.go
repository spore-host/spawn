package tasklaunch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/launcher"
	"github.com/spore-host/spawn/pkg/taskproto"
)

// bpaAWS is fakeAWS with the VPC Block Public Access preflight *aws.Client
// has, refusing unless the config allows it, and counting what is created.
type bpaAWS struct {
	fakeAWS
	checked []aws.LaunchConfig
	buckets int
}

func (f *bpaAWS) CreateS3BucketIfNotExists(context.Context, string, string) error {
	f.buckets++
	return nil
}

func (f *bpaAWS) PreflightBlockPublicAccess(_ context.Context, cfg *aws.LaunchConfig, _ []string, _ io.Writer) (aws.BPACheck, error) {
	f.checked = append(f.checked, *cfg)
	if cfg.AllowBlockPublicAccess {
		return aws.BPACheck{}, nil
	}
	return aws.BPACheck{}, fmt.Errorf("%w: the instance would land in a default subnet", aws.ErrBlockPublicAccess)
}

type countingProvisioner struct{ n int }

func (p *countingProvisioner) Provision(_ context.Context, cfg aws.LaunchConfig, _ launcher.Options) (*aws.LaunchResult, error) {
	p.n++
	return &aws.LaunchResult{InstanceID: "i-1", Region: cfg.Region}, nil
}

// #1691 third review, finding 4: `spawn task run` (and spore-host-mcp,
// through Launch) checks BPA before it creates the results bucket, clears a
// previous attempt's records or creates the scoped role, so a refusal leaves
// nothing behind; Deps.AllowBlockPublicAccess reaches the check.
func TestLaunchChecksBlockPublicAccessBeforeCreatingAnything(t *testing.T) {
	spec := &taskproto.TaskSpec{
		TaskID:    "bpa-1",
		Command:   []string{"true"},
		Resources: taskproto.ResourceRequest{InstanceType: "m8a.large"},
		Lifecycle: taskproto.Lifecycle{TTL: "45m", OnComplete: "terminate"},
	}
	finder := fakeTaskFinder{cands: []taskproto.Candidate{{InstanceType: "m8a.large", Family: "m8a", VCPUs: 2, MemoryGiB: 8, OnDemandPrice: 0.1}}}
	for _, allow := range []bool{false, true} {
		fa, prov := &bpaAWS{}, &countingProvisioner{}
		deps := Deps{Finder: finder, AWS: fa, Provisioner: prov, AllowBlockPublicAccess: allow}
		_, err := Launch(context.Background(), deps, spec, "us-west-2")
		if len(fa.checked) != 1 || fa.checked[0].Region != "us-west-2" || fa.checked[0].InstanceType != "m8a.large" || fa.checked[0].AllowBlockPublicAccess != allow {
			t.Errorf("allow=%v: checked %+v, want the task's config once", allow, fa.checked)
		}
		if !allow {
			if !errors.Is(err, aws.ErrBlockPublicAccess) {
				t.Fatalf("err = %v, want the BPA refusal", err)
			}
			if fa.buckets != 0 || len(fa.deleted) != 0 || len(fa.profiles) != 0 || prov.n != 0 {
				t.Errorf("created before the refusal: %d bucket(s), %d delete(s), %d profile(s), %d launch(es)",
					fa.buckets, len(fa.deleted), len(fa.profiles), prov.n)
			}
			continue
		}
		if err != nil || prov.n != 1 {
			t.Errorf("allowed: err %v, %d launch(es); want it launched", err, prov.n)
		}
	}
	// An AWS without the check (a test fake) is not checked here.
	if _, err := Launch(context.Background(), Deps{Finder: finder, AWS: &fakeAWS{}, Provisioner: &countingProvisioner{}}, spec, "us-west-2"); err != nil {
		t.Errorf("an AWS with no BPA check: %v", err)
	}
}
