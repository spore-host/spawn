package reaperdeploy

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/spore-host/spawn/pkg/reaperconfig"
)

// A reaper that has REAPER_ACCOUNT_IDLE=reap from before #1657, when reap
// only reported, is not upgraded to a reaper whose reap deletes unless the
// command line says what the sweep does. The refusal comes before anything
// is written.
func TestDeployRefusesToCarryAnUnconfirmedReap(t *testing.T) {
	existing := map[string]string{
		"REAPER_SCAN_SELF":          "true",
		"REAPER_DRY_RUN":            "false",
		"REAPER_REGIONS":            "us-east-1",
		reaperconfig.EnvAccountIdle: "reap",
	}
	lamF := &fakeLambda{exists: true, env: existing}
	iamF := &fakeIAM{roleExists: true}
	evF := &fakeEvents{}
	s3F := &fakeS3{bucketExists: true}
	d := newTestDeployer(iamF, lamF, evF, s3F)
	d.UpdatePoll = -1
	_, err := d.Deploy(context.Background(), Options{
		AccountID: "1", Region: "us-east-1", Version: "0.136.0", Artifact: "/tmp/x.zip",
		DefaultRegions: "us-east-1",
	})
	if err == nil {
		t.Fatal("a deploy carrying an unconfirmed reap must be refused")
	}
	for _, want := range []string{"REAPER_ACCOUNT_IDLE=reap", "--account-idle reap", "--account-idle report", "Nothing was changed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal should say %q: %v", want, err)
		}
	}
	if !slices.Equal(lamF.calls, []string{"GetFunction"}) {
		t.Errorf("the refusal must come before any Lambda write: %v", lamF.calls)
	}
	if len(iamF.calls) != 0 || len(evF.calls) != 0 || lamF.lastEnv != nil {
		t.Errorf("the refusal must come before any write: iam %v, events %v", iamF.calls, evF.calls)
	}
}

// A confirmation that confirms nothing (reaperconfig.ReapConfirmed) does not
// pass the gate: the reaper would run the reap as report anyway.
func TestARefusingConfirmationDoesNotPassTheGate(t *testing.T) {
	for _, conf := range []string{" ", "false", "0", "off"} {
		existing := map[string]string{
			"REAPER_SCAN_SELF":                       "true",
			"REAPER_REGIONS":                         "us-east-1",
			reaperconfig.EnvAccountIdle:              "reap",
			reaperconfig.EnvAccountIdleReapConfirmed: conf,
		}
		if _, _, err := redeploy(t, existing, Options{DefaultRegions: "us-east-1"}); err == nil {
			t.Errorf("confirmation %q passed the gate", conf)
		}
	}
}

// Another setting on the command line is not an answer about the sweep: a
// carried, unconfirmed reap deployed with --empty-buckets reap (and no
// --account-idle) is refused as a plain deploy is, before any write.
func TestAnotherSettingDoesNotPassTheGate(t *testing.T) {
	existing := map[string]string{
		"REAPER_SCAN_SELF":          "true",
		"REAPER_DRY_RUN":            "false",
		"REAPER_REGIONS":            "us-east-1",
		reaperconfig.EnvAccountIdle: "reap",
	}
	for _, settings := range []map[string]string{
		{reaperconfig.EnvEmptyBuckets: "reap"},
		{reaperconfig.EnvEmptyBuckets: "reap", reaperconfig.EnvAccountIdleGrace: "30d", reaperconfig.EnvSelfRemoval: "report"},
	} {
		lamF, _, err := redeploy(t, existing, Options{DefaultRegions: "us-east-1", Settings: settings})
		if err == nil || !strings.Contains(err.Error(), "--account-idle reap") {
			t.Errorf("settings %v carried an unconfirmed reap: %v", settings, err)
		}
		if !slices.Equal(lamF.calls, []string{"GetFunction"}) || lamF.lastEnv != nil {
			t.Errorf("settings %v: the refusal must come before any write: %v", settings, lamF.calls)
		}
	}
}

// What the command line says wins, and an explicit reap is recorded, so the
// next plain deploy carries it.
func TestAnExplicitAccountIdleSettingPassesTheGate(t *testing.T) {
	existing := map[string]string{
		"REAPER_SCAN_SELF":          "true",
		"REAPER_DRY_RUN":            "false",
		"REAPER_REGIONS":            "us-east-1",
		reaperconfig.EnvAccountIdle: "reap",
	}
	for _, tc := range []struct {
		setting, wantMode string
		confirmed         bool
	}{
		{"reap", "reap", true},
		{"REAP", "REAP", true}, // the reaper parses case-insensitively
		{"report", "report", false},
		{"off", "off", false},
		{"", "", false}, // removed: the reaper's default, report
	} {
		lamF, res, err := redeploy(t, existing, Options{
			DefaultRegions: "us-east-1",
			Settings:       map[string]string{reaperconfig.EnvAccountIdle: tc.setting},
		})
		if err != nil {
			t.Fatalf("--account-idle %q: %v", tc.setting, err)
		}
		if got := lamF.lastEnv[reaperconfig.EnvAccountIdle]; got != tc.wantMode {
			t.Errorf("--account-idle %q: REAPER_ACCOUNT_IDLE = %q", tc.setting, got)
		}
		_, ok := lamF.lastEnv[reaperconfig.EnvAccountIdleReapConfirmed]
		if ok != tc.confirmed {
			t.Errorf("--account-idle %q: confirmation written = %v, want %v (%v)", tc.setting, ok, tc.confirmed, lamF.lastEnv)
		}
		flagged := strings.Contains(strings.Join(res.Actions, "\n"), "!!! REAPER_ACCOUNT_IDLE=reap: the account-idle sweep DELETES")
		if flagged != tc.confirmed {
			t.Errorf("--account-idle %q: a live reap flagged = %v, want %v: %v", tc.setting, flagged, tc.confirmed, res.Actions)
		}

		if !tc.confirmed {
			continue
		}
		// The next plain deploy carries the confirmed reap, still flagged.
		next, res, err := redeploy(t, lamF.lastEnv, Options{DefaultRegions: "us-east-1"})
		if err != nil {
			t.Fatalf("a plain deploy after --account-idle %q: %v", tc.setting, err)
		}
		if next.lastEnv[reaperconfig.EnvAccountIdleReapConfirmed] != "0.136.0" {
			t.Errorf("the confirmation should be carried: %v", next.lastEnv)
		}
		if !strings.Contains(strings.Join(res.Actions, "\n"), "!!! REAPER_ACCOUNT_IDLE=reap") {
			t.Errorf("a carried reap should still be flagged: %v", res.Actions)
		}
	}
}

// The confirmation belongs to the reap that was confirmed: a reaper switched
// to report (here by hand) loses it, so a later hand-set reap is refused again.
func TestTheConfirmationFollowsTheSwitch(t *testing.T) {
	existing := map[string]string{
		"REAPER_SCAN_SELF":                       "true",
		"REAPER_DRY_RUN":                         "false",
		"REAPER_REGIONS":                         "us-east-1",
		reaperconfig.EnvAccountIdle:              "report",
		reaperconfig.EnvAccountIdleReapConfirmed: "0.135.0",
	}
	lamF, _, err := redeploy(t, existing, Options{DefaultRegions: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := lamF.lastEnv[reaperconfig.EnvAccountIdleReapConfirmed]; ok {
		t.Errorf("a reaper reporting keeps no confirmation: %q", v)
	}

	// Not refused: no reap to carry; the fresh reaper default is report.
	for _, env := range []map[string]string{nil, {"REAPER_SCAN_SELF": "true", "REAPER_REGIONS": "us-east-1"}} {
		lamF := &fakeLambda{exists: env != nil, env: env}
		d := newTestDeployer(&fakeIAM{roleExists: env != nil}, lamF, &fakeEvents{}, &fakeS3{bucketExists: env != nil})
		d.UpdatePoll = -1
		if _, err := d.Deploy(context.Background(), Options{
			AccountID: "1", Region: "us-east-1", Version: "0.136.0", Artifact: "/tmp/x.zip", DefaultRegions: "us-east-1",
		}); err != nil {
			t.Errorf("no reap to carry (function exists: %v): %v", env != nil, err)
		}
	}
}

// calque's confirmation follows calque's switch, which a deploy cannot set:
// kept while REAPER_CALQUE_IDLE is reap (set by hand, with it), dropped when
// it is not.
func TestTheCalqueConfirmationFollowsItsSwitch(t *testing.T) {
	for _, tc := range []struct {
		calque string
		kept   bool
	}{{"reap", true}, {"report", false}, {"", false}} {
		existing := map[string]string{
			"REAPER_SCAN_SELF":                      "true",
			"REAPER_REGIONS":                        "us-east-1",
			calqueIdleEnv:                           tc.calque,
			reaperconfig.EnvCalqueIdleReapConfirmed: "0.179.0",
		}
		lamF, _, err := redeploy(t, existing, Options{DefaultRegions: "us-east-1"})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := lamF.lastEnv[reaperconfig.EnvCalqueIdleReapConfirmed]; ok != tc.kept {
			t.Errorf("REAPER_CALQUE_IDLE=%q: confirmation kept %v, want %v", tc.calque, ok, tc.kept)
		}
	}
}

// What `spawn reaper status` reads as the sweep's mode is what the reaper
// runs: an unconfirmed reap is report.
func TestStatusReadsAnUnconfirmedReapAsReport(t *testing.T) {
	for _, tc := range []struct {
		conf, want string
	}{{"", reaperconfig.ModeReport}, {"false", reaperconfig.ModeReport}, {"0.180.0", reaperconfig.ModeReap}} {
		env := map[string]string{reaperconfig.EnvAccountIdle: "reap", reaperconfig.EnvAccountIdleReapConfirmed: tc.conf}
		if got, _ := accountIdleSettings(env); got != tc.want {
			t.Errorf("confirmation %q: mode %q, want %q", tc.conf, got, tc.want)
		}
	}
}

// An unarmed reaper's reap deletes nothing until `spawn reaper arm`, and the
// flag says so.
func TestAnUnarmedReapIsFlaggedForTheArm(t *testing.T) {
	lamF := &fakeLambda{}
	d := newTestDeployer(&fakeIAM{}, lamF, &fakeEvents{}, &fakeS3{})
	res, err := d.Deploy(context.Background(), Options{
		AccountID: "1", Region: "us-east-1", Version: "0.136.0", Artifact: "/tmp/x.zip",
		DefaultRegions: "us-east-1",
		Settings:       map[string]string{reaperconfig.EnvAccountIdle: "reap"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if lamF.lastEnv[reaperconfig.EnvAccountIdleReapConfirmed] != "0.136.0" {
		t.Errorf("a fresh explicit reap is confirmed: %v", lamF.lastEnv)
	}
	if !strings.Contains(strings.Join(res.Actions, "\n"), "will delete, once `spawn reaper arm` arms the reaper,") {
		t.Errorf("an unarmed reap should be flagged for the arm: %v", res.Actions)
	}
}
