package doctor

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// RenderText writes a human-readable report and returns nothing; the caller
// decides the exit code from Report.OK().
func RenderText(w io.Writer, r *Report) {
	for _, c := range r.Checks {
		line := fmt.Sprintf("%s %s", c.Status.Symbol(), oneLine(c.Name))
		if c.Detail != "" {
			line += ": " + oneLine(c.Detail)
		}
		fmt.Fprintln(w, line)
		if (c.Status == Warn || c.Status == Fail) && c.Fix != "" {
			fmt.Fprintf(w, "    → %s\n", oneLine(c.Fix))
		}
	}
	pass, warn, fail, skip := r.Counts()
	fmt.Fprintf(w, "\n%d passed, %d warning(s), %d failed", pass, warn, fail)
	if skip > 0 {
		fmt.Fprintf(w, ", %d skipped", skip)
	}
	fmt.Fprintln(w)
	// A failed check is often a permission the account's administrator
	// grants: say who to send it to, above the verdict (#1699 third review).
	if _, _, fail, _ := r.Counts(); fail > 0 {
		fmt.Fprintln(w, "\nOn an institution-managed account, send the ✗ checks above and the IAM baseline (docs: reference/iam-permissions)\n"+
			"to your cloud administrator.")
	}
	// Exactly one summary line, last (#1699).
	fmt.Fprintln(w, "\n"+r.Verdict())
}

// oneLine folds a multi-line value onto one line. Every line of the text report
// before the summary is a check (status symbol first) or its fix ("    → "),
// which is what a reader, or a script, relies on; a detail carrying its own
// newlines broke that (truffle's three-line --version, #1140).
func oneLine(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return s
	}
	var parts []string
	for _, l := range strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if l = strings.TrimSpace(l); l != "" {
			parts = append(parts, l)
		}
	}
	return strings.Join(parts, "; ")
}

// RenderJSON writes the report as JSON for automation.
func RenderJSON(w io.Writer, r *Report) error {
	type jsonCheck struct {
		Name                string `json:"name"`
		Status              string `json:"status"`
		Detail              string `json:"detail,omitempty"`
		Fix                 string `json:"fix,omitempty"`
		BlocksDefaultLaunch bool   `json:"blocks_default_launch,omitempty"`
		SetupAccount        bool   `json:"setup_account,omitempty"`
		Unverified          string `json:"unverified,omitempty"`
	}
	pass, warn, fail, skip := r.Counts()
	blockers := r.Blockers()
	if blockers == nil {
		blockers = []Blocker{}
	}
	out := struct {
		OK bool `json:"ok"`
		// ReadyToLaunch is nothing blocking a default launch (#1691, #1699);
		// Verdict is the text report's last line, Blockers what it names.
		ReadyToLaunch bool           `json:"ready_to_launch"`
		Verdict       string         `json:"verdict"`
		Blockers      []Blocker      `json:"blockers"`
		Summary       map[string]int `json:"summary"`
		Checks        []jsonCheck    `json:"checks"`
	}{
		OK:            r.OK(),
		ReadyToLaunch: len(blockers) == 0,
		Verdict:       r.Verdict(),
		Blockers:      blockers,
		Summary:       map[string]int{"pass": pass, "warn": warn, "fail": fail, "skip": skip},
	}
	for _, c := range r.Checks {
		out.Checks = append(out.Checks, jsonCheck{Name: c.Name, Status: c.Status.String(), Detail: c.Detail, Fix: c.Fix,
			BlocksDefaultLaunch: c.BlocksDefaultLaunch, SetupAccount: c.SetupAccount, Unverified: c.Unverified})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}
