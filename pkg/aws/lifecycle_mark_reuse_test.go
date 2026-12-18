package aws

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/spore-host/spawn/internal/sdkanswer"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

// spawn#1743: a launch that reuses spawn's IAM, rather than creating it,
// marks the global scope before it runs the instance. A nested spore's child
// (spored-instance-profile, or its parent's nested profile) and
// --instance-profile naming a spawn profile reach Launch with the profile
// already set and call no IAM at all, so Launch's own mark is the only one
// that fences them: with a teardown holding the global lease, the launch
// stops at its mark and makes no EC2 call. A profile spawn's teardown never
// deletes (the user's own) is not held up by a global teardown.
func TestALaunchThatReusesSpawnIAMMarksTheGlobalScope(t *testing.T) {
	launches := map[string]func(*Client, LaunchConfig) error{
		"Launch": func(c *Client, lc LaunchConfig) error {
			_, err := c.Launch(context.Background(), lc)
			return err
		},
		"LaunchWithZoneFallback": func(c *Client, lc LaunchConfig) error {
			_, err := c.LaunchWithZoneFallback(context.Background(), lc, io.Discard)
			return err
		},
	}
	for name, launch := range launches {
		for _, c := range []struct {
			profile string
			fenced  bool
		}{
			{SporedInstanceProfileName, true},
			{"spawn-instance-0123abcd", true},
			{NestedSpawnRoleName(), true},
			{"my-team-profile", false},
			{"", false},
		} {
			t.Run(name+"/"+orNoneProfile(c.profile), func(t *testing.T) {
				var ops []string
				cfg := sdkanswer.Config("eu-west-1", func(service, op string, _ any) (any, error) {
					if service == "STS" {
						return &sts.GetCallerIdentityOutput{Account: sdkaws.String("111122223333"),
							Arn: sdkaws.String("arn:aws:iam::111122223333:user/u"), UserId: sdkaws.String("AIDAEXAMPLE")}, nil
					}
					ops = append(ops, service+"."+op)
					return nil, errors.New("stop here: the launch got past its mark")
				})
				heldLease(t, lifecyclemark.ScopeGlobal)
				err := launch(NewClientFromConfig(cfg), LaunchConfig{
					Region: "eu-west-1", InstanceType: "t3.micro", AMI: "ami-0123456789abcdef0",
					IamInstanceProfile: c.profile, TTL: "1h",
				})
				held := errors.Is(err, lifecyclemark.ErrTeardownRunning)
				if c.fenced {
					if !held {
						t.Fatalf("a launch on %s with a teardown holding the global scope: %v, want ErrTeardownRunning", c.profile, err)
					}
					if len(ops) != 0 {
						t.Errorf("calls %v while a teardown holds the global scope: the launch must not start", ops)
					}
					return
				}
				if held {
					t.Fatalf("a launch on %q was refused by a global teardown, which cannot delete its profile: %v", c.profile, err)
				}
				if !strings.Contains(strings.Join(ops, " "), "EC2.") {
					t.Errorf("calls %v: want the launch to go on to EC2", ops)
				}
			})
		}
	}
}

func orNoneProfile(p string) string {
	if p == "" {
		return "no-profile"
	}
	return p
}
