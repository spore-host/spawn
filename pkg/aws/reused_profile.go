package aws

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/service/iam"

	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

// A launch that reuses spawn's IAM (--instance-profile naming a spawn
// profile, a nested spore's child) names a profile it did not set up, and
// its global mark may have waited for a teardown that held the lease. That
// teardown may have deleted the profile, and RunInstances then fails about a
// minute later, after the #572 propagation retries, with "Invalid IAM
// Instance Profile name" (spawn#1754). So after its mark, a launch on
// spawn's IAM checks the profile again whenever this process has waited out
// a global teardown since it last knew the profile was there
// (lifecyclemark.TeardownWaitedOut): spawn sets up spored-instance-profile
// again, and refuses any other profile that is gone at once.

// knownProfiles is, by instance profile name (lower case: IAM names are
// unique regardless of case), the lifecyclemark.TeardownWaitedOut of the
// global scope at which this process last knew the profile to exist: when
// it set the profile up, after its mark, or a launch found it there.
var knownProfiles = struct {
	mu sync.Mutex
	at map[string]uint64
}{at: map[string]uint64{}}

// globalWaitedOut is lifecyclemark.TeardownWaitedOut of the global scope for
// c's credentials.
func (c *Client) globalWaitedOut(ctx context.Context) uint64 {
	return lifecyclemark.TeardownWaitedOut(ctx, c.cfg, lifecyclemark.ScopeGlobal)
}

// profileKnown records that profile exists as of waited, a globalWaitedOut
// read after the mark that fenced it.
func profileKnown(profile string, waited uint64) {
	knownProfiles.mu.Lock()
	defer knownProfiles.mu.Unlock()
	knownProfiles.at[strings.ToLower(profile)] = waited
}

// profileCurrent reports whether profile was known to exist after the global
// teardown waited marks the latest this process waited out.
func profileCurrent(profile string, waited uint64) bool {
	knownProfiles.mu.Lock()
	defer knownProfiles.mu.Unlock()
	at, ok := knownProfiles.at[strings.ToLower(profile)]
	return ok && at == waited
}

// profileGoneError refuses a launch whose spawn instance profile is gone
// after a teardown this process waited for, when spawn cannot make it again
// (spawn#1754).
type profileGoneError struct {
	profile string
	err     error // why spawn could not set it up again, or nil when it cannot at all
}

func (e *profileGoneError) Error() string {
	head := fmt.Sprintf("instance profile %s no longer exists: a spawn teardown deleted it while this launch waited for "+
		"spawn's lifecycle lease", e.profile)
	if e.err != nil {
		return fmt.Sprintf("%s, and spawn could not set it up again: %v", head, e.err)
	}
	return head + ". spawn cannot make it again, as it does not know the role and policies the profile was made " +
		"for: re-create it, or launch without naming it so that spawn sets up a profile"
}

func (e *profileGoneError) Unwrap() error { return e.err }

// recheckReusedProfile is a launch's check, after its mark, that profile is
// still there, when it is spawn's and a global teardown has been waited out
// since this process last knew it was. A profile that is gone is set up
// again when it is spored-instance-profile, which needs no configuration, and
// refuses the launch at once otherwise. A check that cannot tell (the
// caller may not read IAM, say) leaves the launch to RunInstances, as before.
func (c *Client) recheckReusedProfile(ctx context.Context, profile string) error {
	if !lifecyclemark.UsesSpawnIAM(profile) {
		return nil // no teardown of spawn's deletes it
	}
	waited := c.globalWaitedOut(ctx)
	if waited == 0 || profileCurrent(profile, waited) {
		return nil
	}
	present, err := c.instanceProfileExists(ctx, iam.NewFromConfig(c.cfg), profile)
	if err != nil {
		log.Printf("could not check that instance profile %s is still there after a spawn teardown this process waited for: "+
			"%v (the launch goes on)", profile, err)
		return nil
	}
	if present {
		profileKnown(profile, waited)
		return nil
	}
	if !strings.EqualFold(profile, SporedInstanceProfileName) {
		return &profileGoneError{profile: profile}
	}
	if _, err := c.SetupSporedIAMRole(ctx); err != nil {
		return &profileGoneError{profile: profile, err: err}
	}
	return nil
}
