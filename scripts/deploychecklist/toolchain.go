package main

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// The Go toolchain is a compiled input of every Lambda, and not one `go list`
// can see: the same files, modules and go directive built by Go 1.27.4 and by
// 1.27.5 are different binaries, with a different standard library linked in.
// v0.172.0 moved from 1.27.4 to 1.27.5 for stdlib advisories that every Lambda
// called, and this tool reported six Lambdas unchanged, so their vulnerable
// binaries stayed deployed (#1717).
//
// WHICH pin. Several workflows pin go-version: ci.yml, security.yml, the pin
// jobs, release.yaml's goreleaser job (the CLI binaries, not the Lambdas) and
// deploy-checklist job (this tool, which only runs `go list`), and
// deploy-lambdas.yaml's plan job (this tool again). The one that decides what is
// in a deployed Lambda is the job that runs scripts/deploylambdas: its goBuild
// runs the `go` on PATH, which that job's actions/setup-go step installs. So the
// job is found by that invocation, in any workflow file, rather than by a file
// or job name; release.yaml reaches it only through `uses:`, with no steps of
// its own. The manual deploy mechanisms build with whatever Go the operator has,
// which no ref pins, so the CI deploy job's pin is the only one there is.
//
// A pin this cannot read refuses the checklist: an unreadable pin compared as
// "unchanged" is the bug. So does one that floats ('1.27', 'stable', an
// expression): setup-go resolves those at run time, so the toolchain could move
// with no change between the refs to compare. So does a tree that holds the
// deployer when no job this can read runs it: a layout the reader misses must
// fail, not hide the toolchain at both refs and compare as nothing (#1746
// review). Only a tree with no deployer at all, from before #1445 (v0.151.0
// and earlier), has no toolchain to read.
//
// GOTOOLCHAIN. setup-go exports GOTOOLCHAIN=local, so the Go it installs is
// the Go that builds: a toolchain line in a Lambda's go.mod cannot switch it.
// A GOTOOLCHAIN the workflow sets itself (its env, the job's, a step's, or an
// export or $GITHUB_ENV line in a run) could, and changes how setup-go reads a
// go.mod go-version-file, so it refuses.

// Toolchain is the Go the CI deploy job builds the Lambdas with, at one ref.
type Toolchain struct {
	Go       string `json:"go"`       // the exact version setup-go installs, e.g. 1.27.5
	Workflow string `json:"workflow"` // the workflow file holding the deploy job
	Job      string `json:"job"`      // the job that runs scripts/deploylambdas
	Input    string `json:"input"`    // the setup-go input: go-version or go-version-file
	// Source is the file the version is read from: the workflow, or the file
	// its go-version-file names.
	Source string `json:"source"`
}

// pin says where a toolchain comes from, for a reader; code wraps each name
// (backticks for the markdown, nothing for an error).
func (c *Toolchain) pin(code func(string) string) string {
	input := code("go-version")
	if c.Input == "go-version-file" {
		input = code("go-version-file: " + c.Source)
	}
	return fmt.Sprintf("%s in job %s of %s", input, code(c.Job), code(c.Workflow))
}

func plain(s string) string { return s }

const toolchainNotCompared = "not-compared"

// ToolchainReport compares the deploy job's toolchain between the two refs.
type ToolchainReport struct {
	Status string     `json:"status"` // changed, unchanged, or not-compared
	From   *Toolchain `json:"from,omitempty"`
	To     *Toolchain `json:"to,omitempty"`
	Note   string     `json:"note,omitempty"`
}

// change is the toolchain line every Lambda's changes carry when it moved.
func (r ToolchainReport) change() *Change {
	if r.Status != StatusChanged {
		return nil
	}
	return &Change{Path: r.To.Source, Class: ClassToolchain, Change: "modified", Detail: r.From.Go + " -> " + r.To.Go}
}

var (
	// The deployer run at a command position: a line start (a `run: |` block),
	// after `run:` (an inline run), or after a shell operator or `(`. A
	// comment, a step name or prose naming the tool does not count (CLAUDE.md
	// "Writing a gate", rule 3). Whole-line comments are dropped before this.
	// A key, bare or quoted (a job id may be quoted: "deploy":).
	yamlKeyRe = regexp.MustCompile(`^(?:"([^"]+)"|'([^']+)'|([A-Za-z_][A-Za-z0-9_-]*)):(?:\s+(.*))?$`)
	setupGoRe = regexp.MustCompile(`^actions/setup-go(?:@|$)`)
	// The deployer as a `go run` package argument: the directory, with or
	// without a trailing slash, or files in it.
	deployerPkgRe = regexp.MustCompile(`^(?:\S*/)?deploylambdas(?:/(?:[^/\s]*\.go)?)?$`)
	// A shell word that is a variable assignment, before the command.
	assignWordRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	// GOTOOLCHAIN set: a YAML env key, or a shell assignment or export,
	// including `echo GOTOOLCHAIN=… >> "$GITHUB_ENV"` and `go env -w`.
	goToolchainSetRe = regexp.MustCompile(`\bGOTOOLCHAIN\s*[:=]|\bexport\s+GOTOOLCHAIN\b`)
	// An exact release: the only form that names one toolchain.
	exactGoRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	// setup-go's own reading of a go-version-file: a go.mod or go.work's
	// toolchain directive, else its go directive; a .tool-versions' golang
	// line.
	toolchainDirectiveRe = regexp.MustCompile(`(?m)^toolchain\s+go(\S+)`)
	goDirectiveRe        = regexp.MustCompile(`(?m)^go\s+(\S+)`)
	toolVersionsGoRe     = regexp.MustCompile(`(?m)^golang\s+([^\n#]+)`)
)

// prefixWords run the rest of a simple command as the command: a shell
// keyword before it, or a wrapper.
var prefixWords = map[string]bool{"exec": true, "time": true, "command": true, "env": true, "then": true, "do": true, "else": true, "if": true, "while": true, "until": true, "!": true, "{": true}

// goValueFlags are the go build flags that take their value as the next word.
var goValueFlags = map[string]bool{"C": true, "p": true, "asmflags": true, "buildmode": true, "compiler": true, "gccgoflags": true, "gcflags": true, "installsuffix": true, "ldflags": true, "mod": true, "modfile": true, "overlay": true, "pgo": true, "pkgdir": true, "tags": true, "toolexec": true, "exec": true, "o": true, "coverpkg": true, "covermode": true}

type yamlLine struct {
	n      int // 1-based line number
	indent int
	text   string // trimmed; a sequence item keeps its "- "
}

// yamlLines is a workflow's lines without blanks and whole-line comments (in a
// `run: |` block those are shell comments, which must not count either).
func yamlLines(raw []byte) []yamlLine {
	var out []yamlLine
	for i, l := range strings.Split(string(raw), "\n") {
		l = strings.TrimRight(l, " \t\r")
		t := strings.TrimLeft(l, " ")
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		out = append(out, yamlLine{n: i + 1, indent: len(l) - len(t), text: t})
	}
	return out
}

// children is the block of lines under lines[at], up to the next line indented
// no deeper than it.
func children(lines []yamlLine, at int) []yamlLine {
	end := at + 1
	for end < len(lines) && lines[end].indent > lines[at].indent {
		end++
	}
	return lines[at+1 : end]
}

// yamlKey splits a `key: value` line. The value has a trailing comment removed
// and its quotes stripped.
func yamlKey(text string) (key, value string, ok bool) {
	m := yamlKeyRe.FindStringSubmatch(text)
	if m == nil {
		return "", "", false
	}
	return m[1] + m[2] + m[3], yamlScalar(m[4]), true
}

func yamlScalar(v string) string {
	v = strings.TrimSpace(v)
	// Nothing but a comment (`jobs: # …`) is no value.
	if v == "" || strings.HasPrefix(v, "#") {
		return ""
	}
	if q := v[0]; q == '\'' || q == '"' {
		if i := strings.IndexByte(v[1:], q); i >= 0 {
			return v[1 : i+1]
		}
		return v
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	return v
}

// workflowJob is one job of a workflow, as lines.
type workflowJob struct {
	name  string
	lines []yamlLine
}

// workflowJobs splits a workflow into its jobs.
func workflowJobs(lines []yamlLine) []workflowJob {
	var jobs []workflowJob
	for i, l := range lines {
		if k, v, ok := yamlKey(l.text); !ok || l.indent != 0 || k != "jobs" || v != "" {
			continue
		}
		body := children(lines, i)
		for j := 0; j < len(body); j++ {
			if body[j].indent != body[0].indent {
				continue
			}
			if k, _, ok := yamlKey(body[j].text); ok {
				jobs = append(jobs, workflowJob{name: k, lines: children(body, j)})
			}
		}
	}
	return jobs
}

// steps splits a job's `steps:` sequence into its items. In each item the
// leading "- " is removed and the line re-indented to its key's column, so an
// item's keys all sit at one indent.
func (j workflowJob) steps() [][]yamlLine {
	var out [][]yamlLine
	for i, l := range j.lines {
		if l.indent != j.lines[0].indent {
			continue
		}
		if k, v, ok := yamlKey(l.text); !ok || k != "steps" || v != "" {
			continue
		}
		// A sequence may sit at its key's indent or deeper.
		var seq []yamlLine
		for _, s := range j.lines[i+1:] {
			if s.indent < l.indent || (s.indent == l.indent && !strings.HasPrefix(s.text, "- ")) {
				break
			}
			seq = append(seq, s)
		}
		if len(seq) == 0 {
			return nil
		}
		item := seq[0].indent
		for _, s := range seq {
			if s.indent == item && strings.HasPrefix(s.text, "- ") {
				rest := strings.TrimLeft(s.text[2:], " ")
				s = yamlLine{n: s.n, indent: s.indent + len(s.text) - len(rest), text: rest}
				out = append(out, []yamlLine{s})
				continue
			}
			if len(out) > 0 {
				out[len(out)-1] = append(out[len(out)-1], s)
			}
		}
	}
	return out
}

// runsDeployer is whether a job runs scripts/deploylambdas: whether a simple
// command of a step's `run:` script is `go run` of it. Only run scripts are
// read, so a step name or a `with:` value never counts, and they are split as
// a shell would, so neither does a comment or an echo's argument (CLAUDE.md
// "Writing a gate", rule 3).
func (j workflowJob) runsDeployer() bool {
	for _, s := range j.steps() {
		for _, cmd := range shellCommands(stepScript(s)) {
			if runsDeployer(cmd) {
				return true
			}
		}
	}
	return false
}

// stepScript is a step's `run:` script, or "" for a step with none.
func stepScript(step []yamlLine) string {
	for i, l := range step {
		if l.indent != step[0].indent {
			continue
		}
		k, v, ok := yamlKey(l.text)
		if !ok || k != "run" {
			continue
		}
		var lines []string
		for _, c := range children(step, i) {
			lines = append(lines, c.text)
		}
		switch {
		case strings.HasPrefix(v, "|"):
			return strings.Join(lines, "\n")
		case strings.HasPrefix(v, ">"):
			// Folded: the lines are one line.
			return strings.Join(lines, " ")
		}
		// A plain or quoted scalar, folded across any continuation lines.
		return strings.Join(append([]string{v}, lines...), " ")
	}
	return ""
}

// shellCommands splits a script into simple commands, each a list of words
// with quotes removed. A command ends at a newline, ;, &, |, (, ), $( or a
// backquote outside quotes; a word starting with # comments out the rest of
// the line; a backslash-newline joins lines. That is enough for the forms a
// workflow's run scripts use, and anything it misreads is not found, which
// refuses (deployToolchain), never compares as unchanged.
func shellCommands(script string) [][]string {
	var cmds [][]string
	var words []string
	var cur strings.Builder
	inWord := false
	var quote byte
	endWord := func() {
		if inWord {
			words = append(words, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	endCmd := func() {
		endWord()
		if len(words) > 0 {
			cmds = append(cmds, words)
			words = nil
		}
	}
	for i := 0; i < len(script); i++ {
		c := script[i]
		if quote != 0 {
			switch {
			case c == quote:
				quote = 0
			case quote == '"' && c == '\\' && i+1 < len(script):
				i++
				cur.WriteByte(script[i])
			default:
				cur.WriteByte(c)
			}
			continue
		}
		switch {
		case c == '\\' && i+1 < len(script):
			i++
			if script[i] != '\n' {
				cur.WriteByte(script[i])
				inWord = true
			}
		case c == '\'' || c == '"':
			quote, inWord = c, true
		case c == '#' && !inWord:
			for i+1 < len(script) && script[i+1] != '\n' {
				i++
			}
		case c == ' ' || c == '\t':
			endWord()
		case c == '$' && i+1 < len(script) && script[i+1] == '(':
			i++
			endCmd()
		case strings.IndexByte("\n;&|()`", c) >= 0:
			endCmd()
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	endCmd()
	return cmds
}

// runsDeployer is whether one simple command is `go run` of the deployer:
// after any assignments (GOFLAGS=-trimpath) and prefix words (exec, env, if),
// `go`, its -C, `run`, any build flags, then the deployer's package.
func runsDeployer(words []string) bool {
	i := 0
	for i < len(words) && (assignWordRe.MatchString(words[i]) || prefixWords[words[i]]) {
		i++
	}
	if i >= len(words) || words[i] != "go" {
		return false
	}
	for i++; i < len(words) && words[i] != "run"; i++ {
		switch {
		case words[i] == "-C":
			i++
		case strings.HasPrefix(words[i], "-C="):
		default:
			return false // another subcommand
		}
	}
	for i++; i < len(words); i++ {
		w := words[i]
		if w == "--" {
			i++
			break
		}
		if !strings.HasPrefix(w, "-") {
			break
		}
		if name := strings.TrimLeft(w, "-"); !strings.Contains(name, "=") && goValueFlags[name] {
			i++
		}
	}
	return i < len(words) && deployerPkgRe.MatchString(words[i])
}

// hasDeployer is whether a tree holds the deployer's code.
func hasDeployer(t *Tree) bool {
	for _, rel := range t.Files {
		if path.Base(path.Dir(rel)) == "deploylambdas" && path.Ext(rel) == ".go" && !strings.HasSuffix(rel, "_test.go") {
			return true
		}
	}
	return false
}

// goToolchainSet is the first line in lines that sets GOTOOLCHAIN, or nil.
func goToolchainSet(lines []yamlLine) *yamlLine {
	for i := range lines {
		if goToolchainSetRe.MatchString(lines[i].text) {
			return &lines[i]
		}
	}
	return nil
}

// topLevel is the block under a top-level key of a workflow, or nil.
func topLevel(lines []yamlLine, key string) []yamlLine {
	for i, l := range lines {
		if k, v, ok := yamlKey(l.text); ok && l.indent == 0 && k == key && v == "" {
			return children(lines, i)
		}
	}
	return nil
}

// setupGoInputs reads a setup-go step's go-version and go-version-file. It
// reports ok=false for a step that is not setup-go.
func setupGoInputs(step []yamlLine) (inputs map[string]yamlLine, ok bool) {
	keyIndent := step[0].indent
	for i, l := range step {
		if l.indent != keyIndent {
			continue
		}
		k, v, isKey := yamlKey(l.text)
		if !isKey {
			continue
		}
		switch {
		case k == "uses" && setupGoRe.MatchString(v):
			ok = true
		case k == "with" && v == "":
			with := children(step, i)
			for _, w := range with {
				if w.indent != with[0].indent {
					continue
				}
				if wk, _, isKey := yamlKey(w.text); isKey && (wk == "go-version" || wk == "go-version-file") {
					if inputs == nil {
						inputs = map[string]yamlLine{}
					}
					inputs[wk] = w
				}
			}
		}
	}
	return inputs, ok
}

// deployToolchain finds the job that runs scripts/deploylambdas, in any
// workflow, and reads the Go its setup-go step installs. It returns nil and no
// error only for a tree with no deployer and no job running one: the refs
// before #1445 had no CI deploy, and checklist() decides what that means for a
// pair of refs.
func deployToolchain(t *Tree) (*Toolchain, error) {
	type found struct {
		workflow string
		job      workflowJob
		env      []yamlLine // the workflow's top-level env
	}
	var deployJobs []found
	for _, rel := range t.Files {
		if path.Dir(rel) != ".github/workflows" || (path.Ext(rel) != ".yml" && path.Ext(rel) != ".yaml") {
			continue
		}
		raw, err := t.read(rel)
		if err != nil {
			return nil, err
		}
		lines := yamlLines(raw)
		for _, j := range workflowJobs(lines) {
			if j.runsDeployer() {
				deployJobs = append(deployJobs, found{rel, j, topLevel(lines, "env")})
			}
		}
	}
	switch len(deployJobs) {
	case 0:
		if hasDeployer(t) {
			return nil, fmt.Errorf("the tree holds scripts/deploylambdas, but no workflow job this tool can read runs it (a step whose run: script runs `go run` of it), so the Go toolchain that builds the deployed Lambdas cannot be read; refusing rather than comparing it as unchanged (#1717)")
		}
		return nil, nil
	case 1:
	default:
		var where []string
		for _, f := range deployJobs {
			where = append(where, fmt.Sprintf("job %s of %s", f.job.name, f.workflow))
		}
		return nil, fmt.Errorf("%d workflow jobs run scripts/deploylambdas (%s); cannot tell which one's Go toolchain builds the deployed Lambdas", len(deployJobs), strings.Join(where, ", "))
	}
	wf, job := deployJobs[0].workflow, deployJobs[0].job
	where := fmt.Sprintf("job %s of %s", job.name, wf)
	for _, block := range [][]yamlLine{deployJobs[0].env, job.lines} {
		if l := goToolchainSet(block); l != nil {
			return nil, fmt.Errorf("%s:%d sets GOTOOLCHAIN for %s (%q), which can override the setup-go pin and changes how setup-go reads a go-version-file; setup-go already exports GOTOOLCHAIN=local, so drop it, or teach deploychecklist to read it (#1717)", wf, l.n, where, l.text)
		}
	}

	var setups []map[string]yamlLine
	var setupLines []int
	for _, s := range job.steps() {
		if in, ok := setupGoInputs(s); ok {
			setups = append(setups, in)
			setupLines = append(setupLines, s[0].n)
		}
	}
	switch len(setups) {
	case 0:
		return nil, fmt.Errorf("%s runs scripts/deploylambdas but has no actions/setup-go step, so the Lambdas would be built with the runner image's Go, which no ref pins", where)
	case 1:
	default:
		return nil, fmt.Errorf("%s has %d actions/setup-go steps (lines %v); cannot tell which Go builds the deployed Lambdas", where, len(setups), setupLines)
	}

	tc := &Toolchain{Workflow: wf, Job: job.name}
	input := func(k string) (string, int) {
		if l, ok := setups[0][k]; ok {
			_, v, _ := yamlKey(l.text)
			return v, l.n
		}
		return "", 0
	}
	// As setup-go reads them: a non-empty go-version wins over go-version-file.
	raw, _ := input("go-version")
	if raw != "" {
		tc.Input, tc.Source = "go-version", wf
	} else if file, n := input("go-version-file"); file != "" {
		v, src, err := versionFromFile(t, file)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: go-version-file: %w", wf, n, err)
		}
		tc.Input, tc.Source, raw = "go-version-file", src, v
	} else {
		return nil, fmt.Errorf("%s: its setup-go step (line %d) sets neither go-version nor go-version-file in a `with:` block this tool can read", where, setupLines[0])
	}
	if !exactGoRe.MatchString(raw) {
		return nil, fmt.Errorf("%s pins Go %q in %s, which is not an exact X.Y.Z release: setup-go resolves anything else when the job runs, so the toolchain could change with nothing in the repo changing", where, raw, tc.Source)
	}
	tc.Go = raw
	return tc, nil
}

// versionFromFile reads a go-version-file the way setup-go (v7) does: from a
// go.mod or go.work, the toolchain directive, else the go directive; from a
// .tool-versions, its golang line; from any other file, its whole content.
// setup-go skips the toolchain directive when GOTOOLCHAIN=local is already
// set, which deployToolchain refuses before this is read. The path is the
// repo-relative one the workflow names (the checkout is the workspace root).
func versionFromFile(t *Tree, file string) (version, source string, err error) {
	if file == "" || strings.Contains(file, "${{") || path.IsAbs(file) {
		return "", "", fmt.Errorf("%q is not a repo path this tool can read", file)
	}
	rel := path.Clean(strings.TrimPrefix(file, "./"))
	if !t.has(rel) {
		return "", "", fmt.Errorf("%s does not exist", rel)
	}
	raw, err := t.read(rel)
	if err != nil {
		return "", "", err
	}
	switch path.Base(rel) {
	case "go.mod", "go.work":
		if m := toolchainDirectiveRe.FindSubmatch(raw); m != nil {
			return string(m[1]), rel, nil
		}
		if m := goDirectiveRe.FindSubmatch(raw); m != nil {
			return string(m[1]), rel, nil
		}
		return "", "", fmt.Errorf("%s has no toolchain or go directive", rel)
	case ".tool-versions":
		if m := toolVersionsGoRe.FindSubmatch(raw); m != nil {
			return strings.TrimSpace(string(m[1])), rel, nil
		}
		return "", "", fmt.Errorf("%s has no golang line", rel)
	}
	return strings.TrimSpace(string(raw)), rel, nil
}

// compareToolchains is the toolchain line of the report. A deploy job at one
// ref and not the other is a refusal, not "unchanged": the job moved, was
// rewritten past what deployToolchain reads, or this is the release that
// added it, and in none of those can the toolchain be compared.
func compareToolchains(fromRef, toRef string, a, b *Toolchain) (ToolchainReport, error) {
	r := ToolchainReport{From: a, To: b}
	switch {
	case a == nil && b == nil:
		r.Status = toolchainNotCompared
		r.Note = "neither ref has a workflow job that runs scripts/deploylambdas (the CI deploy, #1445), so neither pins the Go toolchain that builds the Lambdas"
		return r, nil
	case a == nil || b == nil:
		has, lacks, tc := fromRef, toRef, a
		if a == nil {
			has, lacks, tc = toRef, fromRef, b
		}
		return r, fmt.Errorf("%s builds the Lambdas with Go %s (%s), but no workflow job at %s runs scripts/deploylambdas, so whether the toolchain changed cannot be told; every Lambda's binary depends on it (#1717)", has, tc.Go, tc.pin(plain), lacks)
	}
	r.Status = StatusUnchanged
	if a.Go != b.Go {
		r.Status = StatusChanged
	}
	return r, nil
}
