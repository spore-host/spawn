package sporetags

import (
	"testing"

	"github.com/spore-host/libs/tags"
)

// OtherOwner is spore-host:managed-by naming a tool other than spawn
// (spawn#1800), and nothing else: spawn's legacy tags beside it are no claim,
// and another tool's legacy tag alone is not read.
func TestOtherOwner(t *testing.T) {
	for _, c := range []struct {
		name string
		t    map[string]string
		want tags.Tool
		ok   bool
	}{
		{"nil", nil, "", false},
		{"untagged", map[string]string{"Name": "x"}, "", false},
		{"empty managed-by", map[string]string{tags.ManagedBy: ""}, "", false},
		{"spawn's", map[string]string{tags.ManagedBy: "spawn", "spawn:managed": "true"}, "", false},
		{"spawn's legacy tags alone", map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn"}, "", false},
		{"calque's", map[string]string{tags.ManagedBy: "calque"}, tags.ToolCalque, true},
		// calque's real-run role, made through spawn's library before #1800.
		{"calque's, with spawn's legacy pair", map[string]string{tags.ManagedBy: "calque", "calque:managed": "true",
			"spawn:managed": "true", "spawn:created-by": "spawn"}, tags.ToolCalque, true},
		{"lagotto's, with spawn's legacy pair", map[string]string{tags.ManagedBy: "lagotto", "lagotto:managed": "instance-profile",
			"spawn:managed": "true", "spawn:created-by": "spawn"}, tags.ToolLagotto, true},
		{"the shared table", map[string]string{tags.ManagedBy: string(tags.ToolShared)}, tags.ToolShared, true},
		{"another tool's legacy tag alone", map[string]string{"calque:managed": "true"}, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok := OtherOwner(c.t)
			if got != c.want || ok != c.ok {
				t.Errorf("OtherOwner = %q, %v; want %q, %v", got, ok, c.want, c.ok)
			}
		})
	}
}

// ClaimedByOther is another tool's spore-host:managed-by, or another tool's
// legacy ownership tag as libs#87 reads them (lagotto:managed with any value,
// calque:managed=true); never spawn's own legacy tags (spawn#1811).
func TestClaimedByOther(t *testing.T) {
	for _, c := range []struct {
		name string
		t    map[string]string
		want tags.Tool
		key  string
		ok   bool
	}{
		{"nil", nil, "", "", false},
		{"spawn's legacy tags alone", map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn"}, "", "", false},
		{"spawn's managed-by", map[string]string{tags.ManagedBy: "spawn"}, "", "", false},
		{"calque's managed-by", map[string]string{tags.ManagedBy: "calque"}, tags.ToolCalque, tags.ManagedBy, true},
		{"the shared table", map[string]string{tags.ManagedBy: string(tags.ToolShared)}, tags.ToolShared, tags.ManagedBy, true},
		{"lagotto's legacy tag", map[string]string{"lagotto:managed": "instance-profile", "spawn:managed": "true"}, tags.ToolLagotto, "lagotto:managed", true},
		{"lagotto's legacy tag, empty", map[string]string{"lagotto:managed": ""}, "", "", false},
		{"calque's legacy tag", map[string]string{"calque:managed": "true"}, tags.ToolCalque, "calque:managed", true},
		{"calque's legacy tag, not true", map[string]string{"calque:managed": "false"}, "", "", false},
		// managed-by first, as libs#87 reads both.
		{"both", map[string]string{tags.ManagedBy: "lagotto", "calque:managed": "true"}, tags.ToolLagotto, tags.ManagedBy, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, key, ok := ClaimedByOther(c.t)
			if got != c.want || key != c.key || ok != c.ok {
				t.Errorf("ClaimedByOther = %q, %q, %v; want %q, %q, %v", got, key, ok, c.want, c.key, c.ok)
			}
		})
	}
}
