// Package shutdownbehavior decides what a shutdown from inside a spore does to
// it: stop it, which is EC2's default, or terminate it (#1695).
//
// EC2 applies an instance's InstanceInitiatedShutdownBehavior only to a
// shutdown its operating system starts (`shutdown -h now`, `poweroff`,
// Windows' `shutdown /s`). StopInstances, TerminateInstances and hibernation
// do not consult it, so it never changes what spored, `spawn stop`,
// `spawn hibernate` or `spawn start` do. It decides what happens when a spore
// cannot end itself through the EC2 API and shuts down instead (the
// bootstrap's spawn_fatal_retire, a Spot replacement's retirement), and when
// someone shuts it down from a shell.
//
// spawn used to set it nowhere, so every such shutdown stopped the instance.
// A stopped instance's volumes bill until someone terminates it, which is a
// resource left behind (leave no trace, spore-host#752). The launch now sets
// terminate whenever the spore's lifecycle ends in terminate, and keeps EC2's
// stop where stopping is part of the lifecycle:
//
//	lifecycle                                          OS shutdown
//	--on-complete terminate                            terminate
//	an idle timeout whose action is terminate          terminate
//	  (spawn service, pool workers, spawn burst)
//	no idle timeout and no on-complete action          terminate
//	  (a --ttl alone, --no-timeout)
//	an idle timeout whose action is stop               stop
//	  (the 1h default when there is no --ttl; --on-idle stop)
//	an idle timeout whose action is hibernate          stop
//	--on-complete stop or hibernate                    stop
//	configured for hibernation (--hibernate)           stop
//
// The TTL and the cost limit always terminate (#72), so they never make
// stopping part of a lifecycle and are not inputs here.
package shutdownbehavior

import (
	"fmt"
	"strings"

	"github.com/spore-host/spawn/pkg/ttl"
)

// Behavior is an InstanceInitiatedShutdownBehavior value, spelled as EC2
// spells it.
type Behavior string

const (
	// Stop is EC2's default: the instance stops and its volumes keep billing.
	Stop Behavior = "stop"
	// Terminate ends the instance, and the volumes it deletes on termination.
	Terminate Behavior = "terminate"
)

// Action is something spored does to its instance when a lifecycle trigger
// fires: the spawn:on-complete value, or what an idle timeout does.
type Action string

// The actions. Every one is a case in classify; TestEveryActionIsClassified
// fails when one is added here and not classified there.
const (
	// ActionNone: the trigger is not armed (no on-complete action, no idle
	// timeout).
	ActionNone Action = ""
	// ActionTerminate ends the instance.
	ActionTerminate Action = "terminate"
	// ActionStop stops it through StopInstances.
	ActionStop Action = "stop"
	// ActionHibernate hibernates it through StopInstances(Hibernate).
	ActionHibernate Action = "hibernate"
	// ActionExit is the local provider's on-complete action: spored exits and
	// the machine runs on (pkg/agent checkCompletion).
	ActionExit Action = "exit"
)

// ParseAction reads an action as spored compares it: case-insensitive, with
// surrounding space ignored. A value this build does not know is returned as
// it is; see [Known].
func ParseAction(s string) Action {
	return Action(strings.ToLower(strings.TrimSpace(s)))
}

// classify reports whether a stops (or hibernates) the instance, which needs
// the instance to survive a stop, and whether this build knows a at all. An
// action it does not know counts as stopping: EC2's default is kept, so
// nothing is terminated on a guess.
func classify(a Action) (stops, known bool) {
	switch a {
	case ActionNone, ActionTerminate:
		return false, true
	case ActionExit:
		// spored exits and the instance keeps running; nothing stops it.
		return false, true
	case ActionStop, ActionHibernate:
		return true, true
	}
	return true, false
}

// Known reports whether a is an action this build classifies.
func Known(a Action) bool {
	_, known := classify(a)
	return known
}

// IdleAction is what spored does when an armed idle timeout runs out, in the
// order pkg/agent idleTimeoutReached applies: terminate-on-idle wins, then
// hibernate-on-idle, else stop. ActionNone when no idle timeout is armed.
func IdleAction(armed, terminateOnIdle, hibernateOnIdle bool) Action {
	switch {
	case !armed:
		return ActionNone
	case terminateOnIdle:
		return ActionTerminate
	case hibernateOnIdle:
		return ActionHibernate
	default:
		return ActionStop
	}
}

// Lifecycle is what spored will do to an instance, as far as the shutdown
// behaviour depends on it.
type Lifecycle struct {
	// OnComplete is spawn:on-complete, what spored does when the workload
	// signals completion.
	OnComplete Action
	// Idle is what spored does when the idle timeout runs out; ActionNone when
	// there is none ([IdleAction]).
	Idle Action
	// Hibernate: the instance is configured for hibernation (--hibernate, or
	// implied by a hibernate action), so `spawn hibernate` can use it.
	Hibernate bool
}

// Behavior is what a shutdown from inside an instance with this lifecycle
// should do: [Stop] when stopping or hibernating is part of it, else
// [Terminate].
func (l Lifecycle) Behavior() Behavior {
	if l.Stops() {
		return Stop
	}
	return Terminate
}

// Stops reports whether stopping or hibernating is part of the lifecycle.
func (l Lifecycle) Stops() bool {
	if l.Hibernate {
		return true
	}
	onComplete, _ := classify(l.OnComplete)
	idle, _ := classify(l.Idle)
	return onComplete || idle
}

// String names the lifecycle for a log line.
func (l Lifecycle) String() string {
	name := func(a Action) string {
		if a == ActionNone {
			return "none"
		}
		return string(a)
	}
	return fmt.Sprintf("on-complete %s, idle %s, hibernation %t", name(l.OnComplete), name(l.Idle), l.Hibernate)
}

// The launch tags a lifecycle is read from: what buildTags (pkg/aws) writes
// and spored reads (pkg/provider configFromTags).
const (
	onCompleteTag      = "spawn:on-complete"
	idleTimeoutTag     = "spawn:idle-timeout"
	terminateOnIdleTag = "spawn:terminate-on-idle"
	hibernateOnIdleTag = "spawn:hibernate-on-idle"
)

// FromTags is the lifecycle an instance launched with tags gives spored, read
// as spored reads it: the idle timeout is armed when it parses to more than
// zero, and the two idle switches are on when "true". Hibernation configured
// at launch is not a tag; the caller sets Hibernate.
func FromTags(tags map[string]string) Lifecycle {
	d, err := ttl.ParseDuration(tags[idleTimeoutTag])
	return Lifecycle{
		OnComplete: ParseAction(tags[onCompleteTag]),
		Idle:       IdleAction(err == nil && d > 0, tags[terminateOnIdleTag] == "true", tags[hibernateOnIdleTag] == "true"),
	}
}
