// Package reaperconfig is the ttl-reaper's environment contract: the names of
// the settings a deployment may set and the values the reaper accepts for them.
//
// It exists so the reaper and `spawn reaper deploy` share one definition
// (spawn#1154). The reaper (lambda/ttl-reaper, a separate Go module) parses its
// environment with these functions, and the CLI validates its flags with the
// same ones, so a value the CLI accepts is by construction a value the reaper
// understands. Before this, the CLI could not set these at all, and a value
// typed by hand was checked by nothing until the reaper silently fell back to
// its default.
//
// It deliberately imports nothing but pkg/ttl: the reaper links it, and a Lambda
// should not pull in a deploy tool's AWS clients to parse four variables.
package reaperconfig

import (
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/spore-host/spawn/pkg/ttl"
)

// The settings `spawn reaper deploy` can set.
const (
	EnvSpotRequests = "REAPER_SPOT_REQUESTS"
	EnvNetResources = "REAPER_NET_RESOURCES"
	EnvElasticIPs   = "REAPER_ELASTIC_IPS"
	EnvMaxAge       = "REAPER_MAX_AGE"
	EnvNotifyURL    = "REAPER_NOTIFY_URL"
	EnvTTLGrace     = "REAPER_TTL_GRACE"
	// EnvEmptyBuckets is the empty spawn-staging / spawn-results bucket sweep
	// (#1301): off|report|reap, default report.
	EnvEmptyBuckets = "REAPER_EMPTY_BUCKETS"
	// EnvInstanceRoles is the per-task spawn-instance-* IAM role sweep
	// (#1300). Unset means report, not reap: it is new deletion behaviour.
	EnvInstanceRoles = "REAPER_INSTANCE_ROLES"
	// EnvPoolQueues is the abandoned pool queue and staged-spec sweep
	// (#1351). Unset means report, not reap: it is new deletion behaviour.
	EnvPoolQueues = "REAPER_POOL_QUEUES"
	// EnvScheduleParams is the orphaned schedule params sweep (#1398).
	// Unset means report, not reap: it is new deletion behaviour.
	EnvScheduleParams = "REAPER_SCHEDULE_PARAMS"
	// EnvLaunchConfigs is the unreferenced launch config object sweep
	// (#1359). Unset means report, not reap: it is new deletion behaviour.
	EnvLaunchConfigs = "REAPER_LAUNCH_CONFIGS"
	// EnvAccountIdle is the account-idle sweep (#1654): off|report|reap,
	// default report. Reap (#1657) deletes spawn's footprint in a scope idle
	// past the grace; calque's has its own switch (EnvCalqueIdle).
	EnvAccountIdle = "REAPER_ACCOUNT_IDLE"
	// EnvCalqueIdle is calque's part of the account-idle sweep (calque#229):
	// report|reap (CalqueModes), default report. Reap deletes calque's
	// footprint once calque has been idle past the grace. calque has no off
	// of its own: REAPER_ACCOUNT_IDLE=off turns the whole sweep off, calque's
	// part with it, so off is not a value here (#1761).
	EnvCalqueIdle = "REAPER_CALQUE_IDLE"
	// EnvAccountIdleGrace is how long a scope must be idle before the
	// account-idle sweep plans its teardown (DefaultAccountIdleGrace).
	EnvAccountIdleGrace = "REAPER_ACCOUNT_IDLE_GRACE"
	// EnvSelfRemoval is the self-hosted reaper's removal of itself once
	// every scope it scans is idle past the grace (#1655): off|report|reap,
	// default report. Only the reaper `spawn reaper deploy` made reads it.
	// Reap (#1761) removes the reaper, and acts only while it is confirmed
	// (EnvSelfRemovalReapConfirmed) and the account-idle sweep reaps too
	// (EnvAccountIdle=reap, confirmed, not a dry run): #1657's account-idle
	// reap does not arm it.
	EnvSelfRemoval = "REAPER_SELF_REMOVAL"
)

// The confirmations of a reap (spawn#1657). Before spawn#1657 the
// account-idle sweep's reap only reported, so a reaper may carry
// REAPER_ACCOUNT_IDLE=reap from a deploy that never meant it to delete. The
// reaper therefore runs a reap switch as report unless its confirmation is
// set (ConfirmedMode), and only a deploy that asked for reap writes one:
// `spawn reaper deploy --account-idle reap` or `--calque-idle reap` (its
// version), and `make deploy ACCOUNT_IDLE=reap` or `CALQUE_IDLE=reap` (template parameters
// AccountIdleReapConfirmed and CalqueIdleReapConfirmed, which the deploy
// derives and never inherits). A code-only deploy onto a function that still
// carries an old reap therefore cannot start deleting. None is settable on
// its own.
//
// EnvSelfRemovalReapConfirmed is the same for REAPER_SELF_REMOVAL=reap
// (spawn#1761): before it the self-removal's reap only reported, and `spawn
// reaper deploy --self-removal reap` alone writes it. The SAM template has
// no self-removal: only `spawn reaper deploy`'s reaper removes itself.
const (
	EnvAccountIdleReapConfirmed = "REAPER_ACCOUNT_IDLE_REAP_CONFIRMED"
	EnvCalqueIdleReapConfirmed  = "REAPER_CALQUE_IDLE_REAP_CONFIRMED"
	EnvSelfRemovalReapConfirmed = "REAPER_SELF_REMOVAL_REAP_CONFIRMED"
)

// ReapConfirmed reports whether v, a reap confirmation's value, confirms
// the reap: set, and not a value that reads as a refusal ("false", "0",
// "no", "off"). Its value is otherwise not checked: it records which deploy
// confirmed it.
func ReapConfirmed(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "false", "0", "no", "off":
		return false
	}
	return true
}

// ConfirmedMode is a sweep mode as the reaper runs it: ModeReap only when
// confirmation confirms it (ReapConfirmed), ModeReport for an unconfirmed
// reap, and any other mode unchanged.
func ConfirmedMode(mode, confirmation string) string {
	if mode == ModeReap && !ReapConfirmed(confirmation) {
		return ModeReport
	}
	return mode
}

// DefaultAccountIdleGrace is the account-idle sweep's grace: the
// leave-no-trace epic's 24 h (spore-host/spore-host#752).
const DefaultAccountIdleGrace = 24 * time.Hour

// ParseAccountIdleGrace parses REAPER_ACCOUNT_IDLE_GRACE: a positive pkg/ttl
// duration ("24h", "2d").
func ParseAccountIdleGrace(v string) (time.Duration, error) {
	d, err := ttl.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		return 0, err
	}
	if d <= 0 {
		return 0, fmt.Errorf("account-idle grace must be positive, got %s", d)
	}
	return d, nil
}

// The three states of a sweep that can be previewed before it is allowed to
// delete: REAPER_SPOT_REQUESTS, REAPER_NET_RESOURCES, REAPER_ELASTIC_IPS,
// REAPER_EMPTY_BUCKETS, REAPER_INSTANCE_ROLES, REAPER_POOL_QUEUES,
// REAPER_SCHEDULE_PARAMS, REAPER_LAUNCH_CONFIGS and REAPER_ACCOUNT_IDLE.
// REAPER_CALQUE_IDLE takes report and reap only (CalqueModes).
const (
	// ModeOff skips the sweep entirely.
	ModeOff = "off"
	// ModeReport logs what the sweep WOULD reclaim and changes nothing. The
	// reaper's default, and what any unrecognised value becomes.
	ModeReport = "report"
	// ModeReap lets the sweep act. Explicit opt-in.
	ModeReap = "reap"
)

// Modes lists the accepted sweep modes, for help text and error messages.
func Modes() []string { return []string{ModeOff, ModeReport, ModeReap} }

// CalqueModes lists the modes REAPER_CALQUE_IDLE accepts: Modes without
// ModeOff, which calque does not have (EnvCalqueIdle).
func CalqueModes() []string { return []string{ModeReport, ModeReap} }

// ParseCalqueMode is ParseMode for REAPER_CALQUE_IDLE: ok only for one of
// CalqueModes. The reaper runs anything else as ModeReport, off included,
// and the CLI rejects it, so that `--calque-idle off` is not accepted as a
// value that turns nothing off.
func ParseCalqueMode(v string) (mode string, ok bool) {
	m, ok := ParseMode(v)
	if !ok || m == ModeOff {
		return "", false
	}
	return m, true
}

// ParseMode maps a sweep-mode value onto its canonical form. ok is false for
// anything unrecognised, including the empty string; the reaper treats that as
// ModeReport (a typo must neither arm a sweep nor silently disable it), and the
// CLI rejects it, because a value typed at a prompt can be corrected and one in
// a Lambda environment cannot.
func ParseMode(v string) (mode string, ok bool) {
	switch m := strings.ToLower(strings.TrimSpace(v)); m {
	case ModeOff, ModeReport, ModeReap:
		return m, true
	}
	return "", false
}

// ParseMaxAge parses REAPER_MAX_AGE: a pkg/ttl duration ("72h", "3d") that must
// be positive.
func ParseMaxAge(v string) (time.Duration, error) {
	d, err := ttl.ParseDuration(v)
	if err != nil {
		return 0, err
	}
	if d <= 0 {
		return 0, fmt.Errorf("max age must be positive, got %s", d)
	}
	return d, nil
}

// DefaultTTLGrace is how long past spawn:ttl-deadline the reaper waits before
// reaping a running instance whose spored is still checking in (#1186).
//
// spored enforces the deadline itself and runs the task flush hook on the way
// out, which takes up to 45 s plus a warning delay. A reaper run that lands in
// that window used to terminate the instance under spored's feet, and the
// task's command.log and completion record were lost with it. A fresh
// spawn:last-heartbeat is the evidence that spored is alive to do the job.
const DefaultTTLGrace = 10 * time.Minute

// MaxTTLGrace caps REAPER_TTL_GRACE. The grace only applies while the
// instance's own heartbeat is fresh, and that tag is instance-writable, so a
// large grace would let an instance extend its life past its deadline by
// asserting it is alive. An hour bounds that.
const MaxTTLGrace = time.Hour

// ParseTTLGrace parses REAPER_TTL_GRACE: a pkg/ttl duration from 0 (no grace:
// reap at the deadline, as before #1186) to MaxTTLGrace.
func ParseTTLGrace(v string) (time.Duration, error) {
	d, err := ttl.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		return 0, err
	}
	if d < 0 || d > MaxTTLGrace {
		return 0, fmt.Errorf("TTL grace must be between 0 and %s, got %s", MaxTTLGrace, d)
	}
	return d, nil
}

// ValidateNotifyURL checks REAPER_NOTIFY_URL, which the reaper POSTs its
// notifications to. The URL is a secret (it is usually a webhook whose path is
// the credential), so no error here ever contains it.
func ValidateNotifyURL(v string) error {
	u, err := url.Parse(strings.TrimSpace(v))
	if err != nil {
		return errors.New("notify URL does not parse")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return errors.New("notify URL must be http:// or https://")
	}
	if u.Host == "" {
		return errors.New("notify URL has no host")
	}
	return nil
}

// Validate checks a value for one of the settable variables. An empty value is
// valid for every one of them: it means "remove the variable", which returns
// the reaper to its own default.
func Validate(name, value string) error {
	if strings.TrimSpace(value) == "" {
		if _, ok := settable[name]; ok {
			return nil
		}
	}
	switch name {
	case EnvSpotRequests, EnvNetResources, EnvElasticIPs, EnvEmptyBuckets, EnvInstanceRoles, EnvPoolQueues, EnvScheduleParams, EnvLaunchConfigs, EnvAccountIdle, EnvSelfRemoval:
		if _, ok := ParseMode(value); !ok {
			return fmt.Errorf("%s: %q is not one of %s", name, value, strings.Join(Modes(), ", "))
		}
		return nil
	case EnvMaxAge:
		if _, err := ParseMaxAge(value); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	case EnvNotifyURL:
		if err := ValidateNotifyURL(value); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	case EnvTTLGrace:
		if _, err := ParseTTLGrace(value); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	case EnvAccountIdleGrace:
		if _, err := ParseAccountIdleGrace(value); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	case EnvCalqueIdle:
		if _, ok := ParseCalqueMode(value); !ok {
			return fmt.Errorf("%s: %q is not one of %s (calque has no off of its own: %s=off turns the whole sweep off, calque's part with it)",
				name, value, strings.Join(CalqueModes(), ", "), EnvAccountIdle)
		}
		return nil
	}
	return fmt.Errorf("%s is not a setting spawn reaper deploy can set", name)
}

var settable = map[string]struct{}{
	EnvSpotRequests: {}, EnvNetResources: {}, EnvElasticIPs: {}, EnvMaxAge: {}, EnvNotifyURL: {},
	EnvTTLGrace: {}, EnvEmptyBuckets: {}, EnvInstanceRoles: {}, EnvPoolQueues: {},
	EnvScheduleParams: {}, EnvLaunchConfigs: {}, EnvAccountIdle: {}, EnvAccountIdleGrace: {},
	EnvSelfRemoval: {}, EnvCalqueIdle: {},
}

// Settable lists the variables Validate accepts, sorted. Derived from the same
// set Validate consults, so the two cannot disagree: a variable added to one
// copy and not the other was settable by `spawn reaper deploy` and missing from
// its flags and its census tests, or the reverse.
func Settable() []string {
	out := make([]string, 0, len(settable))
	for k := range settable {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Secret reports whether a variable's value must never be printed.
func Secret(name string) bool { return name == EnvNotifyURL }

// EnvRegions is the comma-separated list of regions the reaper scans.
const EnvRegions = "REAPER_REGIONS"

// DefaultRegions is the set the reaper scans when REAPER_REGIONS is unset. It
// mirrors the 11 regions the release workflow publishes spored to
// (spawn-binaries-<region>), i.e. where spawn actually operates.
//
// It lives here, not in the reaper, so the CLI's coverage check (#1157) reads
// the same answer the reaper acts on: a launch in a region the reaper does not
// scan is not covered by it, wherever the function happens to live.
func DefaultRegions() []string {
	return []string{
		"us-east-1", "us-east-2", "us-west-1", "us-west-2",
		"ca-central-1",
		"eu-west-1", "eu-west-2", "eu-central-1",
		"ap-southeast-1", "ap-southeast-2", "ap-northeast-1",
	}
}

// ParseRegions is how the reaper reads REAPER_REGIONS: comma-separated and
// trimmed, with an unset or empty value meaning DefaultRegions.
func ParseRegions(env string) []string {
	var out []string
	for _, p := range strings.Split(env, ",") {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return DefaultRegions()
	}
	return out
}
