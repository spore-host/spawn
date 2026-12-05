// Keeping the OS-shutdown behaviour in step with the lifecycle (#1695).

package agent

import (
	"context"
	"fmt"
	"log"
	"sync"

	"github.com/spore-host/spawn/pkg/provider"
	"github.com/spore-host/spawn/pkg/shutdownbehavior"
)

// shutdownSync is what spored knows about the instance's
// InstanceInitiatedShutdownBehavior.
//
// The launch sets it from the lifecycle the instance starts with: terminate
// when that ends in terminate, EC2's stop when stopping or hibernating is part
// of it (pkg/shutdownbehavior). `spored config set on-complete`, `idle-timeout`
// or `hibernate`, or an edit of the tags, can move the lifecycle from one to
// the other after launch, and spored reads the change at its next config load.
//
// So spored takes the lifecycle of its first load as the one the launch set
// the behaviour from, and makes no AWS call for it. When a later load finds
// the lifecycle changed, and the change calls for the other behaviour, it sets
// that. An instance whose lifecycle never changes costs nothing, and a role
// without the grant is refused only when there is something to change.
type shutdownSync struct {
	mu sync.Mutex
	// seen: launch and current hold lifecycles.
	seen bool
	// launch is the first load's lifecycle, the one the launch set the
	// behaviour from; current is the last load's. Both as the tags give them.
	launch, current shutdownbehavior.Lifecycle
	// applied is the behaviour EC2 last accepted from this spored; "" until a
	// set, while the behaviour is the launch's.
	applied shutdownbehavior.Behavior
	// refused is the behaviour EC2 last refused (a role without the grant). It
	// is not asked for again until the lifecycle calls for another one.
	refused shutdownbehavior.Behavior
	// factsFailed and spotLogged keep their log lines to one each.
	factsFailed bool
	spotLogged  bool
}

// shutdownVerb is what a shutdown from inside the instance does with b, for a
// log line.
func shutdownVerb(b shutdownbehavior.Behavior) string {
	if b == shutdownbehavior.Terminate {
		return "terminates"
	}
	return "stops"
}

// syncShutdownBehavior sets the instance's shutdown behaviour to what its
// lifecycle calls for when a config load finds the lifecycle changed. Called
// after every config load on the monitor loop; every AWS call it makes is
// bounded (pkg/provider shutdownAttrTimeout).
func (a *Agent) syncShutdownBehavior(ctx context.Context) {
	setter, ok := a.provider.(provider.ShutdownBehaviorSetter)
	if !ok {
		return
	}
	cfg := a.cfg()
	if cfg == nil || cfg.ConfigLoadError != "" {
		return // the lifecycle is unknown, not unset
	}
	lc := cfg.Lifecycle()
	st := &a.shutdownSync
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.seen {
		st.seen, st.launch, st.current = true, lc, lc
		return
	}
	if lc == st.current {
		return
	}

	facts, err := setter.ShutdownFacts(ctx)
	if err != nil {
		if !st.factsFailed {
			st.factsFailed = true
			log.Printf("Warning: could not read this instance's hibernation and Spot settings, so its shutdown "+
				"behaviour is left as it is for now: %v", err)
		}
		return // current is unchanged, so the change is looked at again next load
	}
	st.current = lc
	if facts.Spot {
		if !st.spotLogged {
			st.spotLogged = true
			log.Printf("Spot instance: EC2 does not let its shutdown behaviour change after launch, so a shutdown " +
				"from inside it does what the launch set (#1695)")
		}
		return
	}
	launch := st.launch
	launch.Hibernate, lc.Hibernate = facts.Hibernation, facts.Hibernation
	have := st.applied
	if have == "" {
		have = launch.Behavior() // what the launch set
	}
	want := lc.Behavior()
	if want == have {
		st.refused = ""
		return
	}
	if want == st.refused {
		return
	}
	if err := setter.SetShutdownBehavior(ctx, want); err != nil {
		st.refused = want
		log.Printf("Warning: could not set this instance to %s on a shutdown from inside it, as its lifecycle (%s) "+
			"now calls for, so a shutdown still %s it: %v. With credentials that may, run: %s",
			want, lc, shutdownVerb(have), err, shutdownBehaviorCommand(a.identity, want))
		return
	}
	st.applied, st.refused = want, ""
	log.Printf("A shutdown from inside this instance now %s it (lifecycle: %s, #1695)", shutdownVerb(want), lc)
}

// shutdownBehaviorCommand is the AWS CLI call that sets b on the instance, for
// someone whose credentials may when the instance role may not (#1695).
func shutdownBehaviorCommand(id *provider.Identity, b shutdownbehavior.Behavior) string {
	instance, region := "<instance-id>", "<region>"
	if id != nil {
		if id.InstanceID != "" {
			instance = id.InstanceID
		}
		if r := id.AWSRegion(); r != "" {
			region = r
		}
	}
	return fmt.Sprintf("aws ec2 modify-instance-attribute --region %s --instance-id %s --instance-initiated-shutdown-behavior %s",
		region, instance, b)
}
