// Keeping the OS-shutdown behaviour in step with the lifecycle (#1695).

package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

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
// spored decides at its first config load and at every load that finds the
// lifecycle changed. Each decision compares what the lifecycle calls for with
// the attribute as EC2 has it, read with DescribeInstanceAttribute (cached for
// shutdownReadTTL, dropped after a set), and sets it only when they differ.
// Reading it, rather than trusting the launch, covers a restart after a stop,
// an instance launched before #1695 and a member a not yet redeployed
// orchestrator launched. A role that may not read it (the spored baselines,
// #1706) degrades: spored takes the launch's value from the lifecycle it
// booted with, and says so once.
type shutdownSync struct {
	mu sync.Mutex
	// seen: launch and current hold lifecycles.
	seen bool
	// launch is the first load's lifecycle, from which the launch's value is
	// taken when the attribute cannot be read; current is the last decided.
	// Both as the tags give them.
	launch, current shutdownbehavior.Lifecycle
	// applied is the value EC2 last accepted from this spored, "" before a
	// set: what the attribute is when it cannot be read.
	applied shutdownbehavior.Behavior
	// read and readAt cache the last read of the attribute.
	read   shutdownbehavior.Behavior
	readAt time.Time
	// refused is the value EC2 last refused to set (a role without the
	// grant). It is not asked for again until the lifecycle calls for another
	// one; a new spored, after a restart, asks again.
	refused shutdownbehavior.Behavior
	// The log lines that are said once.
	factsFailed, readFailed, spotLogged bool
	// now is the clock (nil means time.Now; tests only).
	now func() time.Time

	// running and again serialize the sync off the monitor loop
	// (requestShutdownSync); run starts it (nil means `go`) and timeout bounds
	// it (0 means shutdownSyncTimeout); both for tests.
	runMu   sync.Mutex
	running bool
	again   bool
	run     func(func())
	timeout time.Duration
}

// shutdownReadTTL is how long a read of the attribute is trusted: long enough
// for a burst of reloads to share one, short enough that a change made
// outside spored is seen at the next decision.
const shutdownReadTTL = 2 * time.Minute

// shutdownSyncTimeout bounds one sync: at most a DescribeInstances, a
// DescribeInstanceAttribute and a ModifyInstanceAttribute, each bounded by
// pkg/provider's own timeout.
const shutdownSyncTimeout = 60 * time.Second

func (st *shutdownSync) clock() time.Time {
	if st.now != nil {
		return st.now()
	}
	return time.Now()
}

// shutdownVerb is what a shutdown from inside the instance does with b, for a
// log line.
func shutdownVerb(b shutdownbehavior.Behavior) string {
	if b == shutdownbehavior.Terminate {
		return "terminates"
	}
	return "stops"
}

// requestShutdownSync runs syncShutdownBehavior off the monitor loop, with its
// own timeout. It makes up to three AWS calls, and neither the loop (#65) nor a
// reload's marker (#1278), which `spored config set` waits for, may wait on
// them. Requests coalesce: one sync runs at a time, and requests made while it
// runs are served by one more run after it.
func (a *Agent) requestShutdownSync(ctx context.Context) {
	if _, ok := a.provider.(provider.ShutdownBehaviorSetter); !ok {
		return
	}
	st := &a.shutdownSync
	st.runMu.Lock()
	if st.running {
		st.again = true
		st.runMu.Unlock()
		return
	}
	st.running = true
	st.runMu.Unlock()
	start := st.run
	if start == nil {
		start = func(f func()) { go f() }
	}
	timeout := st.timeout
	if timeout <= 0 {
		timeout = shutdownSyncTimeout
	}
	start(func() {
		for {
			sctx, cancel := context.WithTimeout(ctx, timeout)
			a.syncShutdownBehavior(sctx)
			if errors.Is(sctx.Err(), context.DeadlineExceeded) {
				log.Printf("Warning: the shutdown-behaviour check ran out of its %v; it runs again at the next config load", timeout)
			}
			cancel()
			st.runMu.Lock()
			if !st.again {
				st.running = false
				st.runMu.Unlock()
				return
			}
			st.again = false
			st.runMu.Unlock()
		}
	})
}

// syncShutdownBehavior sets the instance's shutdown behaviour to what its
// lifecycle calls for, at the first config load and when a load finds the
// lifecycle changed. Run through requestShutdownSync. A decision cut short by
// ctx records nothing, so the next load makes it again.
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
	if st.seen && lc == st.current {
		return
	}
	decided := func() { st.seen, st.current = true, lc }

	facts, err := setter.ShutdownFacts(ctx)
	if err != nil {
		if !st.factsFailed && ctx.Err() == nil {
			st.factsFailed = true
			log.Printf("Warning: could not read this instance's hibernation and Spot settings, so its shutdown "+
				"behaviour is left as it is for now: %v", err)
		}
		return
	}
	if !st.seen {
		st.launch = lc
	}
	if facts.Spot {
		decided()
		if !st.spotLogged {
			st.spotLogged = true
			log.Printf("Spot instance: EC2 does not let its shutdown behaviour change after launch, so a shutdown " +
				"from inside it does what the launch set (#1695)")
		}
		return
	}
	want := shutdownbehavior.Lifecycle{OnComplete: lc.OnComplete, Idle: lc.Idle, Hibernate: facts.Hibernation}.Behavior()
	have, ok := a.currentShutdownBehavior(ctx, setter, facts)
	if !ok {
		return
	}
	if want == have {
		decided()
		st.refused = ""
		return
	}
	if want == st.refused {
		decided()
		return
	}
	if err := setter.SetShutdownBehavior(ctx, want); err != nil {
		if ctx.Err() != nil {
			return
		}
		decided()
		st.refused = want
		log.Printf("Warning: could not set this instance to %s on a shutdown from inside it, as its lifecycle (%s) "+
			"calls for, so a shutdown still %s it: %v. With credentials that may, run: %s",
			want, lc, shutdownVerb(have), err, shutdownBehaviorCommand(a.identity, want))
		return
	}
	decided()
	st.applied, st.refused, st.readAt = want, "", time.Time{}
	log.Printf("A shutdown from inside this instance now %s it (lifecycle: %s, hibernation %t; #1695)",
		shutdownVerb(want), lc, facts.Hibernation)
}

// currentShutdownBehavior is the attribute as EC2 has it: the cached read, or
// a new one. When it cannot be read it is what this spored last set, or else
// the launch's, from the lifecycle spored booted with. ok is false when ctx
// ended first. Called with st.mu held.
func (a *Agent) currentShutdownBehavior(ctx context.Context, setter provider.ShutdownBehaviorSetter, facts provider.ShutdownFacts) (b shutdownbehavior.Behavior, ok bool) {
	st := &a.shutdownSync
	if !st.readAt.IsZero() && st.clock().Sub(st.readAt) < shutdownReadTTL {
		return st.read, true
	}
	b, err := setter.ShutdownBehavior(ctx)
	if err == nil {
		st.read, st.readAt = b, st.clock()
		return b, true
	}
	if ctx.Err() != nil {
		return "", false
	}
	launch := st.launch
	launch.Hibernate = facts.Hibernation
	assumed := launch.Behavior()
	if st.applied != "" {
		assumed = st.applied
	}
	if !st.readFailed {
		st.readFailed = true
		log.Printf("Warning: could not read this instance's shutdown behaviour (%v); taking it to be what the launch "+
			"set from the lifecycle spored started with (a shutdown %s it). A role built from the spored baseline "+
			"may not read it (#1706)", err, shutdownVerb(assumed))
	}
	return assumed, true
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
