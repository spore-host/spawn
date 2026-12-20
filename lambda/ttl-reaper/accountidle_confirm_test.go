package main

import (
	"strings"
	"testing"

	"github.com/spore-host/libs/lifecycle"
)

// The reaper runs a reap as report unless its confirmation confirms it
// (spawn#1657): before #1657 reap only reported, so a stack may carry one
// from a deploy that never meant it to delete, and a code-only deploy of
// this reaper onto it must not start deleting.
func TestAReapRunsOnlyWhenConfirmed(t *testing.T) {
	for _, sw := range []struct {
		name       string
		env, conf  string
		fromEnv    func() (string, string)
		wantHowTag string
	}{
		{"spawn", "REAPER_ACCOUNT_IDLE", "REAPER_ACCOUNT_IDLE_REAP_CONFIRMED", accountIdleModeFromEnv, "ACCOUNT_IDLE=reap"},
		{"calque", "REAPER_CALQUE_IDLE", "REAPER_CALQUE_IDLE_REAP_CONFIRMED", calqueIdleModeFromEnv, "CALQUE_IDLE=reap"},
	} {
		for _, tc := range []struct {
			mode, conf string
			want       string
			warned     bool
		}{
			{"reap", "", accountIdleReport, true},
			{"reap", "false", accountIdleReport, true},
			{"reap", "0.180.0", accountIdleReap, false},
			{"report", "", accountIdleReport, false},
			{"report", "0.180.0", accountIdleReport, false},
		} {
			t.Run(sw.name+"/"+tc.mode+"/"+tc.conf, func(t *testing.T) {
				t.Setenv(sw.env, tc.mode)
				t.Setenv(sw.conf, tc.conf)
				mode, warning := sw.fromEnv()
				if mode != tc.want {
					t.Errorf("%s=%s, %s=%q runs as %q, want %q", sw.env, tc.mode, sw.conf, tc.conf, mode, tc.want)
				}
				if (warning != "") != tc.warned {
					t.Fatalf("warning %q, want one: %v", warning, tc.warned)
				}
				if tc.warned {
					for _, want := range []string{"REAP NOT CONFIRMED: " + sw.env + "=reap, but " + sw.conf + " is ",
						"runs it as report and deletes nothing", sw.wantHowTag} {
						if !strings.Contains(warning, want) {
							t.Errorf("warning %q lacks %q", warning, want)
						}
					}
				}
			})
		}
	}
}

// End to end: both switches at reap with nothing confirming them delete
// nothing, report spawn's plan instead, and say why with the account's
// lines; confirmed, the same account is reaped.
func TestAnUnconfirmedReapDeletesNothing(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		name := "unconfirmed"
		if confirmed {
			name = "confirmed"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("REAPER_ACCOUNT_IDLE", "reap")
			t.Setenv("REAPER_CALQUE_IDLE", "reap")
			conf := ""
			if confirmed {
				conf = "0.180.0"
			}
			t.Setenv("REAPER_ACCOUNT_IDLE_REAP_CONFIRMED", conf)
			t.Setenv("REAPER_CALQUE_IDLE_REAP_CONFIRMED", conf)
			w, order := reapWorld(t, accountIdleReport)
			w.calque = calquePlan(w)
			var sw, cw string
			w.r.accountIdle, sw = accountIdleModeFromEnv()
			w.r.calqueIdle, cw = calqueIdleModeFromEnv()
			for _, x := range []string{sw, cw} {
				if x != "" {
					w.r.reapUnconfirmed = append(w.r.reapUnconfirmed, x)
				}
			}
			sum := w.due(reapScopes...)
			logs := w.logs.String()
			if !confirmed {
				if len(*order) != 0 || len(w.calqueDeleter.deleted) != 0 || sum.AccountIdleReaped != 0 || sum.CalqueIdleClaimed != 0 {
					t.Errorf("an unconfirmed reap deleted %v (calque %v); %+v", *order, w.calqueDeleter.deleted, sum)
				}
				if sum.AccountIdleReported != 2 {
					t.Errorf("reported %d scopes, want both, as report mode does", sum.AccountIdleReported)
				}
				wantLogs(t, logs,
					"account-idle: account="+idleAcct+": REAP NOT CONFIRMED: REAPER_ACCOUNT_IDLE=reap, but REAPER_ACCOUNT_IDLE_REAP_CONFIRMED is unset",
					"account-idle: account="+idleAcct+": REAP NOT CONFIRMED: REAPER_CALQUE_IDLE=reap, but REAPER_CALQUE_IDLE_REAP_CONFIRMED is unset",
					"account-idle REPORT account="+idleAcct+" region="+lifecycle.ScopeGlobal+" would_delete=")
				return
			}
			if len(*order) == 0 || len(w.calqueDeleter.deleted) == 0 || strings.Contains(logs, "REAP NOT CONFIRMED") {
				t.Errorf("a confirmed reap: spawn deleted %v, calque %v\n%s", *order, w.calqueDeleter.deleted, logs)
			}
		})
	}
}
