package main

import (
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
)

// TestMemberKeepsTheCLIsTeamAndUserTags is #1356's Lambda half: the
// `spawn launch --tag` and `--team` tags the CLI renders into a detached
// member's spawn_tags (TestSweepMembersCarryTagAndTeamFlags in cmd/) are the
// member's, unchanged. Only the tags this Lambda owns are overridden.
func TestMemberKeepsTheCLIsTeamAndUserTags(t *testing.T) {
	flags := map[string]string{
		"project":         "p1",
		"cost-center":     "cc",
		"spawn:team-id":   "team-1",
		"spawn:team-name": "Team One",
	}
	state := &SweepRecord{SweepID: "sw-20261026", SweepName: "sw"}
	tags, err := memberTags(state, map[string]interface{}{tagsParam: cliTags(flags)}, 3, time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, tg := range tags {
		got[awssdk.ToString(tg.Key)] = awssdk.ToString(tg.Value)
	}
	for k, v := range flags {
		if got[k] != v {
			t.Errorf("member tag %s = %q, want the CLI's %q", k, got[k], v)
		}
	}
}

// spawn#1658: a member is spawn's only when tagged spore-host:managed-by=spawn.
// Params a CLI before v0.168.0 stored (a recurring schedule's) render no
// spore-host:* tags, and their members carried spawn:managed alone; the
// Lambda fills the ownership tag in. A CLI's own value is kept, once.
func TestMemberIsTaggedManagedBySpawn(t *testing.T) {
	state := &SweepRecord{SweepID: "sw-20261026", SweepName: "sw"}
	now := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	for name, flags := range map[string]map[string]string{
		"an older CLI's params":  {"spawn:ttl": "1h"},
		"an empty managed-by":    {"spawn:ttl": "1h", "spore-host:managed-by": ""},
		"a current CLI's params": {"spawn:ttl": "1h", "spore-host:managed-by": "spawn"},
	} {
		raw := cliTags(nil)
		delete(raw, "spore-host:managed-by")
		for k, v := range flags {
			raw[k] = v
		}
		tags, err := memberTags(state, map[string]interface{}{tagsParam: raw}, 0, now)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		n := 0
		for _, tg := range tags {
			if awssdk.ToString(tg.Key) == "spore-host:managed-by" {
				n++
				if v := awssdk.ToString(tg.Value); v != "spawn" {
					t.Errorf("%s: spore-host:managed-by = %q, want spawn", name, v)
				}
			}
		}
		if n != 1 {
			t.Errorf("%s: %d spore-host:managed-by tag(s), want exactly 1", name, n)
		}
	}
}
