package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"
	fp "github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lastmile"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/tags"

	spawnaws "github.com/spore-host/spawn/pkg/aws"
	spawnconfig "github.com/spore-host/spawn/pkg/config"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/lastmilespawn"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
	"github.com/spore-host/spawn/pkg/scheduler"
)

// The lazy CLI last mile (libs#78, part of leave-no-trace
// spore-host/spore-host#752). After a command succeeds, the root command's
// post-run hook spends at most lastMileBudget checking, with the caller's own
// credentials, whether spawn left something behind that no backstop will
// remove: a teardown whose holder died (a stale spore-host-lifecycle lease),
// the self-hosted reaper's teardown residue once no spawn lifecycle item is
// left (the jobs' invoke role and schedule group, spawn#1655), and an empty
// spore-host-lifecycle table.
//
// It only reports, and never gets in the way of the command:
//
//   - It changes nothing. libs/lastmile runs in report mode (SPORE_LASTMILE=reap
//     still reports: lastMileReapEnabled is off), and on top of that the lifecycle client it
//     is given refuses every DynamoDB write and its Deleter refuses Delete
//     (pkg/lastmilespawn).
//   - It writes nothing to stdout, and nothing at all unless --verbose, when
//     its lines go to stderr prefixed "debug: ". A read the caller is not
//     allowed is one such line, never a warning, and the first refusal stops
//     the asking.
//   - It cannot change the exit status: the hook always returns nil, recovers
//     any panic, and runs only after the command itself succeeded (cobra runs
//     no post-run after a failure).
//   - It cannot hold the command past lastMileBudget (+ lastMileSlack): the
//     work runs in a goroutine the hook stops waiting for.
//   - It makes no STS call: the account is the one the command's own
//     GetCallerIdentity reported (callerAccounts, installed by Execute); a
//     command that made none skips it. And between checks (every 6 h per
//     account) it makes no AWS call at all: lastMileMaybeDue reads the
//     rate-limit state first. A check the budget cut off resumes an hour
//     later, not on the next command (lastMileRetryAfter).
//
// It lives here, in cmd, and nowhere in pkg/: lagotto, calque and
// spore-host-mcp import spawn's packages, and the last mile must not run
// inside their processes.
//
// Regions are every region enabled for the account (ec2:DescribeRegions):
// the residue may be judged removable only when no spawn item is left in any
// region spawn can have used, and `spawn footprint --all-regions` reads the
// same set. The cost, once per 6 h per account, is one DescribeRegions and
// about three DynamoDB reads per region; the residue re-check, when no spawn
// item is left anywhere, two IAM reads and one Scheduler read per region; and
// a footprint of every region only when a stale lease is found.

// lastMileSkip are the top-level commands after which the last mile does not
// run, and why. Hidden top-level commands (gen-docs, bootstrap-body,
// awscli-pin, spored-signing-key: release and docs plumbing) are skipped
// too, by lastMileSkipped, without being listed.
var lastMileSkip = map[string]string{
	"completion":                    "shell completion must stay silent and fast",
	cobra.ShellCompRequestCmd:       "shell completion must stay silent and fast",
	cobra.ShellCompNoDescRequestCmd: "shell completion must stay silent and fast",
	"help":                          "help text needs no AWS",
	"version":                       "version needs no AWS",
	"footprint":                     "it is spawn's own inventory",
	"teardown":                      "it is spawn's own teardown",
	"doctor":                        "its report must hold only what its own checks read",
	"cleanup":                       "it is spawn's own cleanup, and says what it found itself",
	"reaper":                        "it deploys, inspects and removes the reaper, whose residue the last mile reports",
	"gen-docs":                      "it builds the command reference offline (make check-docs)",
}

// The account the command's own GetCallerIdentity calls reported. Execute
// adds its middleware to every config built for the caller's account.
var callerAccounts = &lastmilespawn.AccountObserver{}

// lastMileReapEnabled is the switch that would let spawn's last mile reap
// (spore-host/libs#79). It is off. Since libs#79, libs/lastmile reaps under
// SPORE_LASTMILE=reap, a variable every spore.host tool reads, and spawn's
// last mile is not ready for that: its lifecycle client refuses every write
// and its Deleter deletes nothing (pkg/lastmilespawn), so a reap could do
// nothing it set out to, and the guards would be all that kept it from it.
// So while it is off, SPORE_LASTMILE=reap runs as report, and the debug log
// says so.
const lastMileReapEnabled = false

// Seams. Tests replace them; production uses the values here.
var (
	// lastMileReap is lastMileReapEnabled, for the tests of either setting.
	lastMileReap      = lastMileReapEnabled
	lastMileRun       = lastmile.Run
	lastMileBudget    = lastmile.DefaultBudget
	lastMileAccount   = callerAccounts.Account
	lastMileStatePath = lastmile.DefaultStatePath
	lastMileNow       = time.Now
	// lastMileConfig is the caller's AWS config, resolved as every command's
	// (--profile, --region and the shared config).
	lastMileConfig = func(ctx context.Context) (sdkaws.Config, error) { return loadAWSConfig(ctx, "") }
	// lastMileRegions lists the regions enabled for the account.
	lastMileRegions = func(ctx context.Context, cfg sdkaws.Config) ([]string, error) {
		return spawnaws.NewClientFromConfig(cfg).GetEnabledRegions(ctx)
	}
	// lastMileTables is the DynamoDB client of each region's lifecycle table.
	lastMileTables = lastmilespawn.RegionalTables
	// lastMileFootprintOf is `spawn footprint --all-regions -o json`, and
	// the listings it could not complete (spawn#1689).
	lastMileFootprintOf = func(ctx context.Context, cfg sdkaws.Config, account string, regions []string, now time.Time) (*fp.Report, []spawnaws.FootprintGap) {
		return spawnaws.NewClientFromConfig(cfg).AccountFootprintWithGaps(ctx, account, regions, now)
	}
	// lastMileDeleter re-checks a plan and deletes nothing.
	lastMileDeleter = func(cfg sdkaws.Config, account string, now func() time.Time) fp.Deleter {
		return lastmilespawn.NewReportOnlyDeleter(cfg, account, now)
	}
	// lastMileActivity would read spawn's activity signals for lastmile's own
	// idle check (Options.Activity). It is nil: see lastMileVisibility.
	lastMileActivity func(cfg sdkaws.Config, account string) func(ctx context.Context, scope string) (bool, error)
	// lastMileInfraReadable reports whether the caller can read the infra
	// account's activity tables.
	lastMileInfraReadable = func(ctx context.Context) error {
		cfg, err := spawnconfig.LoadInfraAWSConfig(ctx, scheduler.TableRegion)
		if err != nil {
			return err
		}
		return lastmilespawn.InfraSignalsReadableIn(ctx, cfg)
	}
)

// lastMileSlack is how much longer than its budget the hook waits before it
// stops waiting.
const lastMileSlack = 250 * time.Millisecond

// lastMileHook is the root command's PersistentPostRunE. It always returns
// nil.
func lastMileHook(cmd *cobra.Command, _ []string) error {
	runLastMile(cmd)
	return nil
}

// lastMileTop is the top-level command cmd belongs to (`completion` for
// `completion bash`).
func lastMileTop(cmd *cobra.Command) *cobra.Command {
	for cmd.HasParent() && cmd.Parent().HasParent() {
		cmd = cmd.Parent()
	}
	return cmd
}

// lastMileSkipped reports whether the last mile does not run after cmd: a
// command in lastMileSkip, a subcommand of one, or a hidden top-level
// command (internal plumbing). The experimental chat group (notify) is
// hidden only until opted in, and un-hidden by Execute when it is.
//
// No command is skipped. That is checked here, not left to runLastMile's
// recover. A nil dereference is a hardware fault, and on windows/amd64 hosts
// with a large CPU extended state (AVX-512, AMX), Windows writes the exception
// frame below a small goroutine stack. Go 1.27.5 turns that into a fatal
// "exception dispatched below goroutine stack bottom" instead of a panic
// (golang/go#81238, #1713).
func lastMileSkipped(cmd *cobra.Command) bool {
	if cmd == nil {
		return true
	}
	top := lastMileTop(cmd)
	if _, skip := lastMileSkip[top.Name()]; skip {
		return true
	}
	return top != cmd.Root() && top.Hidden
}

// runLastMile runs the last mile after cmd, unless cmd is one it skips or
// SPORE_LASTMILE=off, and waits for it at most lastMileBudget+lastMileSlack.
func runLastMile(cmd *cobra.Command) {
	defer func() { _ = recover() }() // nothing here may fail the command
	if lastMileSkipped(cmd) {
		return
	}
	mode, asked := lastMileMode()
	if mode == lastmile.ModeOff {
		return
	}
	log := &lastMileLog{}
	if spawnVerbose {
		log.w = cmd.ErrOrStderr()
	}
	defer log.close()

	budget := lastMileBudget
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if p := recover(); p != nil {
				log.printf("lastmile: internal error (recovered): %v", p)
			}
		}()
		if asked != mode {
			log.printf("lastmile: %s=%s runs as %s: spawn's last mile does not reap (lastMileReapEnabled is off, spore-host/libs#79)", lastmile.EnvVar, asked, mode)
		}
		lastMile(ctx, mode, log.printf)
	}()
	timer := time.NewTimer(budget + lastMileSlack)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		log.printf("lastmile: not finished within its %s budget; not waiting for it", budget)
	}
}

// lastMileMode is the mode the last mile runs in, and the one SPORE_LASTMILE
// asked for: reap runs as report while lastMileReap is off. An unknown value
// is report (lastmile.ModeFromEnv): a typo never reaps.
func lastMileMode() (mode, asked lastmile.Mode) {
	asked = lastmile.ModeFromEnv()
	if asked == lastmile.ModeReap && !lastMileReap {
		return lastmile.ModeReport, asked
	}
	return asked, asked
}

// lastMile is the work: build the options and run lastmile.Run.
func lastMile(ctx context.Context, mode lastmile.Mode, logf func(string, ...any)) {
	account := lastMileAccount()
	switch account {
	case "":
		logf("lastmile: skipped: this command resolved no AWS account, and the last mile makes no STS call of its own")
		return
	case fs.InfraAccountID:
		logf("lastmile: skipped: %s is spore.host's infra account, where no teardown ever runs", account)
		return
	}
	statePath, err := lastMileStatePath()
	if err != nil {
		logf("lastmile: skipped: %v", err)
		return
	}
	if !lastMileMaybeDue(statePath, account, lastMileNow()) {
		logf("lastmile: skipped: rate-limited (checked within the last %s, or cut off by its budget within the last %s)",
			lastmile.DefaultMinInterval, lastMileRetryAfter)
		return
	}
	cfg, err := lastMileConfig(ctx)
	if err != nil {
		logf("lastmile: skipped: load AWS config: %v", err)
		return
	}
	if cfg.Region == "" {
		cfg.Region = lastMileControlRegion
	}
	regions, err := lastMileRegions(ctx, cfg)
	if err != nil {
		logf("lastmile: skipped: list the account's regions: %v", err)
		return
	}
	lc, _, err := lastmilespawn.NewLifecycleReader(lastMileTables(cfg), lastMileNow)
	if err != nil {
		logf("lastmile: skipped: %v", err)
		return
	}
	o, live := lastMileOptions(cfg, account, regions, lc)
	o.FullVisibility, o.Activity = lastMileVisibility(ctx, cfg, account, logf)
	o.Mode, o.StatePath, o.Logf, o.Now = mode, statePath, holdingLogf(ctx, live, logf), lastMileNow
	if deadline, ok := ctx.Deadline(); ok {
		o.Budget = time.Until(deadline)
		if o.Budget <= 0 {
			logf("lastmile: skipped: no budget left")
			return
		}
	}
	res := holdResult(lastMileRun(ctx, o), live)
	logf("%s", res.Summary())
}

// lastMileControlRegion is the region holding the global scope's lifecycle
// item, where spawn's creators write it (pkg/lifecyclemark), and the region
// the regions are listed from when none is configured.
const lastMileControlRegion = lifecyclemark.ControlRegion

// lastMileOptions are the lastmile.Options for spawn in account: everything
// but FullVisibility, Activity, the mode, state path, logger, clock and
// budget. And the run's footprint, whose holds (spawn#1689) the caller
// applies to the run's log and result (holdingLogf, holdResult).
func lastMileOptions(cfg sdkaws.Config, account string, regions []string, lc *lifecycle.Client) (lastmile.Options, *lastMileFootprint) {
	live := &lastMileFootprint{load: func(ctx context.Context) (*fp.Report, []spawnaws.FootprintGap) {
		return lastMileFootprintOf(ctx, cfg, account, regions, lastMileNow())
	}}
	residue := lastmilespawn.Residue(account, regions)
	return lastmile.Options{
		Tool:      tags.ToolSpawn,
		Account:   account,
		Regions:   regions,
		Lifecycle: lc,
		Footprint: live.get,
		Deleter:   lastmilespawn.HoldingDeleter{Deleter: lastMileDeleter(cfg, account, lastMileNow), Held: live.heldIfRead, Residue: residue},
		Patterns:  lastmilespawn.Patterns(),
		Residue:   residue,
	}, live
}

// lastMileVisibility decides FullVisibility and Activity: whether lastmile
// may judge spawn idle itself, in an account with no backstop.
//
// Both conditions must hold. The CLI must read every activity signal the
// reaper's account-idle sweep reads, and the sweeps, pipelines and
// schedules among them live in spore.host's infra account, so the caller has
// to be able to read those tables (spawnconfig.LoadInfraAWSConfig, then a
// read of each). And it needs the sweep's own verdict code to read them
// with, since a second opinion of "is spawn active" is how a teardown
// deletes what one of the two could not see.
//
// That code is not reusable from here: the verdict (accountVerdict and its
// signal readers) is package main of lambda/ttl-reaper, a separate module,
// and it imports calque's footprint for calque's activity, which spawn's own
// module does not. So lastMileActivity is nil and FullVisibility is false,
// and the infra tables are not even read. In report mode that loses
// nothing: lastmile never calls Observe, so without the reaper's sweep no
// scope is ever recorded idle, and FullVisibility could only ever say
// "Observe would start the grace now". Moving the verdict into a pkg/ the
// reaper and the CLI share is the precondition for setting it, with reap
// mode (libs#79).
func lastMileVisibility(ctx context.Context, cfg sdkaws.Config, account string, logf func(string, ...any)) (bool, func(ctx context.Context, scope string) (bool, error)) {
	if lastMileActivity == nil {
		return false, nil
	}
	if err := lastMileInfraReadable(ctx); err != nil {
		logf("lastmile: idle check off: the infra account's sweep, pipeline and schedule tables could not be read, "+
			"so not every activity signal is visible: %v", err)
		return false, nil
	}
	return true, lastMileActivity(cfg, account)
}

// The last mile holds a scope whose footprint has a gap (spawn#1689), as the
// reaper's account-idle sweep does (incompleteHold) and `spawn teardown
// --plan` refuses the plan: a listing that failed where its rows can keep a
// resource leaves a plan blind to what it would have kept. A gap holds its
// own region and the global scope. lastmile (libs) has no hold of its own, so
// spawn applies it around Run:
//
//   - the footprint lastmile plans from has no resource of a held scope
//     (completeFootprint), and a warning naming the held scopes and why;
//   - a held scope's resume-teardown and idle-teardown would-dos are dropped
//     from the result (holdResult) and logged as held (holdingLogf), and its
//     "no lifecycle item and nothing in the footprint" note says it is held,
//     not empty;
//   - the residue is planned under the global scope, which every gap holds:
//     its re-check fails as held (lastmilespawn.HoldingDeleter), so none of
//     it is a would-do. The residue check reads no footprint of its own: it is held
//     when this run's footprint, read for a scope's plan, has a gap.

// completeFootprint is rep, less the resources of every scope a gap holds,
// with a warning naming them; and the held scopes, each with why. Nil held
// when there is no gap.
func completeFootprint(rep *fp.Report, gaps []spawnaws.FootprintGap) (*fp.Report, map[string]string) {
	if len(gaps) == 0 || rep == nil {
		return rep, nil
	}
	why := map[string][]string{}
	for _, g := range gaps {
		why[g.Region] = append(why[g.Region], g.Warning)
		if g.Region != fs.RegionGlobal {
			why[fs.RegionGlobal] = append(why[fs.RegionGlobal], g.Warning)
		}
	}
	held := map[string]string{}
	scopes := make([]string, 0, len(why))
	for sc, ws := range why {
		held[sc] = "the footprint is incomplete, so its plan is held: " + strings.Join(ws, "; ")
		scopes = append(scopes, sc)
	}
	sort.Strings(scopes)
	out := *rep
	out.Resources = nil
	for _, r := range rep.Resources {
		if held[r.Region] == "" {
			out.Resources = append(out.Resources, r)
		}
	}
	var all []string
	for _, g := range gaps {
		all = append(all, g.Warning)
	}
	out.Warnings = append(append([]string(nil), rep.Warnings...), fmt.Sprintf("the footprint is incomplete, so no plan is made for %s: %s",
		strings.Join(scopes, ", "), strings.Join(all, "; ")))
	return &out, held
}

// lastMileFootprint is spawn's footprint of every region, read at most once
// per run, and the scopes its gaps hold.
//
// A mutex, not a sync.Once: the IAM inventory's call graph (internal/
// iamcoverage) merges every function passed to sync.Once.Do, so a Once here
// would charge the footprint's reads to every command that uses one.
type lastMileFootprint struct {
	load func(ctx context.Context) (*fp.Report, []spawnaws.FootprintGap)
	mu   sync.Mutex
	done bool
	rep  *fp.Report
	held map[string]string
}

func (l *lastMileFootprint) loadOnce(ctx context.Context) {
	if !l.done {
		l.done = true
		l.rep, l.held = completeFootprint(l.load(ctx))
	}
}

func (l *lastMileFootprint) get(ctx context.Context) (*fp.Report, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadOnce(ctx)
	return l.rep, nil
}

// heldScopes are the scopes held, reading the footprint if it is not read.
func (l *lastMileFootprint) heldScopes(ctx context.Context) map[string]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadOnce(ctx)
	return l.held
}

// heldIfRead are the scopes held, or nil when the footprint has not been
// read: then nothing is known to be held.
func (l *lastMileFootprint) heldIfRead() map[string]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held
}

// scopeOfKey is the scope of a lifecycle item key (lifecycle.ItemKey:
// tool#<tool>#<scope>).
func scopeOfKey(key string) string { return key[strings.LastIndexByte(key, '#')+1:] }

// teardownKind reports whether a would-do is a scope's teardown.
func teardownKind(k lastmile.Kind) bool {
	return k == lastmile.KindResumeTeardown || k == lastmile.KindIdleTeardown
}

// holdingLogf is logf for lastmile.Run, with each held scope's teardown
// would-do and empty-scope note logged as held instead. A teardown would-do
// is about to be planned from the footprint, so reading it here to learn the
// holds costs no extra read.
func holdingLogf(ctx context.Context, live *lastMileFootprint, logf func(string, ...any)) func(string, ...any) {
	return func(format string, args ...any) {
		if len(args) == 1 {
			switch a := args[0].(type) {
			case lastmile.Action:
				if teardownKind(a.Kind) {
					if why := live.heldScopes(ctx)[a.Scope]; why != "" {
						logf("lastmile: %s: held, no teardown would be made: %s", a.Target, why)
						return
					}
				}
			case string:
				if key, ok := strings.CutSuffix(a, emptyScopeNote); ok {
					if why := live.heldIfRead()[scopeOfKey(key)]; why != "" {
						logf("lastmile: %s: held: %s", key, why)
						return
					}
				}
			}
		}
		logf(format, args...)
	}
}

// emptyScopeNote is how lastmile ends its note for a scope with no
// lifecycle item and no footprint resources.
const emptyScopeNote = ": no lifecycle item and nothing in the footprint"

// holdResult is res without the would-dos of a held scope's teardown and the
// held residue (HoldingDeleter fails its re-check, so it has none), and with
// a held scope's empty-scope note saying it is held.
func holdResult(res lastmile.Result, live *lastMileFootprint) lastmile.Result {
	held := live.heldIfRead()
	if len(held) == 0 {
		return res
	}
	var would []lastmile.Action
	for _, a := range res.WouldDo {
		if teardownKind(a.Kind) && held[a.Scope] != "" {
			res.Notes = append(res.Notes, fmt.Sprintf("%s: held, no teardown would be made: %s", a.Target, held[a.Scope]))
			continue
		}
		would = append(would, a)
	}
	res.WouldDo = would
	for i, n := range res.Notes {
		if key, ok := strings.CutSuffix(n, emptyScopeNote); ok && held[scopeOfKey(key)] != "" {
			res.Notes[i] = key + ": held: " + held[scopeOfKey(key)]
		}
	}
	return res
}

// lastMileRetryAfter is how long after a run the budget cut off the next one
// waits. lastmile.Run alone would retry on the very next invocation, so an
// account whose check never fits the budget would hold every command for the
// whole budget; this bounds that to one wait an hour.
const lastMileRetryAfter = time.Hour

// lastMileMaybeDue reports whether lastmile.Run could have anything to check
// for spawn in account, from the rate-limit state file alone, so that a run
// that is not due costs no AWS call (not even the DescribeRegions Regions
// needs). It reads the format libs/lastmile documents (version 1).
//
// It is not due within lastMileRetryAfter of a run the budget cut off (the
// scope it was in is marked incomplete, with the attempt's time). Otherwise
// it is due unless the global scope, which every run checks last, was checked
// to the end within the minimum interval; a region that falls due before it
// waits at most until then. Anything it cannot read is due, and lastmile.Run
// makes the exact decision.
func lastMileMaybeDue(path, account string, now time.Time) bool {
	f, err := os.Open(path) // #nosec G304 -- the caller's own lastmile state file
	if err != nil {
		return true
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return true
	}
	var st struct {
		Version int `json:"version"`
		Runs    map[string]struct {
			LastRun     time.Time `json:"last_run"`
			LastAttempt time.Time `json:"last_attempt"`
			Incomplete  string    `json:"incomplete"`
		} `json:"runs"`
	}
	if json.Unmarshal(b, &st) != nil || st.Version != 1 {
		return true
	}
	prefix := string(tags.ToolSpawn) + "/" + account + "/"
	for key, rec := range st.Runs {
		if strings.HasPrefix(key, prefix) && rec.Incomplete != "" &&
			!rec.LastAttempt.After(now) && now.Sub(rec.LastAttempt) < lastMileRetryAfter {
			return false
		}
	}
	rec, ok := st.Runs[prefix+lifecycle.ScopeGlobal]
	if !ok || rec.Incomplete != "" || rec.LastRun.IsZero() || rec.LastRun.After(now) {
		return true
	}
	return now.Sub(rec.LastRun) >= lastmile.DefaultMinInterval
}

// lastMileLog writes the last mile's lines to w (stderr under --verbose, else
// nowhere), each prefixed "debug: ". After close it drops them, so a run the
// hook stopped waiting for cannot write once the command has moved on.
type lastMileLog struct {
	mu     sync.Mutex
	w      io.Writer
	closed bool
}

func (l *lastMileLog) printf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.w == nil || l.closed {
		return
	}
	msg := strings.TrimRight(fmt.Sprintf(format, args...), "\n")
	if strings.Contains(msg, lastmilespawn.NotAsked) {
		return // the first refusal was logged; the rest repeat it
	}
	if lastmilespawn.NotPermitted(msg) {
		// What the caller's identity does not grant is expected: a debug
		// note, not a warning.
		msg = strings.Replace(msg, "lastmile: warning: ", "lastmile: not permitted, skipped: ", 1)
	}
	_, _ = fmt.Fprintf(l.w, "debug: %s\n", msg)
}

func (l *lastMileLog) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
}
