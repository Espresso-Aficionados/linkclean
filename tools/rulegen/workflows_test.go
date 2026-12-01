package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestWorkflowSecrets keeps the Pushover credentials, which live in Actions
// secrets, out of reach of anything a pull request or an alert's text
// controls. The one other holder is the dep-review gate: dep-review.yaml
// passes them, with the gate app's key, to sadbox/dep-review's reusable
// workflow at a pinned commit, and nothing else (gate-caller below).
// It is a line scan with no YAML dependency: it understands the
// workflow shapes this repository writes (block mappings, flow collections
// on one key's line, block-scalar run: bodies) and reports anything else it
// cannot place, such as anchors, aliases and tags (at the start of a value
// or anywhere in a flow collection) or run: inside a flow collection, as a
// violation, so an unusual form fails instead of slipping past. The rules,
// one id each:
//
//   - secrets-outside-alert: only rules-alert.yml may mention the secrets
//     context, in any form (secrets.X, secrets['X'], toJSON(secrets)),
//     apart from the gate call's lines (gate-caller below); .yml and .yaml
//     files are both workflows.
//   - secrets-inherit, tojson-secrets: never, in any workflow.
//   - secrets-not-step-env, secrets-in-run: secrets appear only in a
//     step-level env: (a key of a jobs.<id>.steps item, the item's "- "
//     line included), never in a workflow- or job-level env:, with:, if: or
//     run: text.
//   - secrets-with-uses: a step holding secrets runs a script, not an
//     action.
//   - run-expression: ${{ }} in run: text (single-line, or any block scalar
//     |, >, |-, >-, |+, >+, with or without an indentation indicator) may
//     reference only matrix.* and github.event_name, with literals and
//     operators.
//   - matrix-expression: no ${{ }} under a job's strategy:, so a matrix
//     holds literals only and matrix.* in run: text inlines nothing a
//     workflow input or event controls.
//   - xtrace: no set -x (or an option cluster with x), bash -x or xtrace in
//     run: or shell: text, quoted (eval "set -x", sh -c 'set -x') or not;
//     xtrace nowhere.
//   - secret-output: in a step holding secrets, a credential variable is
//     referenced only inside the V=$(curl ...) capture, nothing dumps the
//     environment (leading redirections and assignments do not hide the
//     command), curl runs only inside that capture and without -v or
//     --trace, and the response V is used only as
//     echo "$V" | jq ... >/dev/null or grep -q... <<<"$V".
//   - trigger-forbidden: no pull_request_target trigger, and no
//     workflow_run trigger outside dep-review.yaml.
//   - alert-trigger: rules-alert.yml's only trigger is workflow_dispatch.
//   - gate-caller: dep-review.yaml, the dep-review gate's caller, has
//     exactly that caller's shape (see gate): top-level permissions: {},
//     triggers workflow_run on workflows: [dep-review-trigger] plus
//     schedule and workflow_dispatch, and one job calling sadbox/dep-review's
//     gate.yml at a 40-hex commit SHA. Its secrets: mapping, and only its
//     DEP_REVIEW_APP_KEY, DEP_REVIEW_REBASE_TOKEN, PUSHOVER_APP_TOKEN and
//     PUSHOVER_USER_KEY lines of the form NAME: ${{ secrets.NAME }}, are
//     exempt from
//     secrets-outside-alert and secrets-not-step-env; every other rule
//     still applies there, and .yml is not that file.
//   - on-unparsed, yaml-unsupported: a form the scan cannot read.
//
// The package directory is tools/rulegen, so the repository's workflows are
// at ../../.github/workflows. The negatives are testdata/workflows/*.txtar.
func TestWorkflowSecrets(t *testing.T) {
	t.Run("real", func(t *testing.T) {
		dir := filepath.Join("..", "..", ".github", "workflows")
		files := wfReadDir(t, dir)
		for _, name := range []string{"ci.yml", "fuzz.yml", wfAlertFile, wfGateFile, "dep-review-trigger.yaml"} {
			if _, ok := files[name]; !ok {
				t.Fatalf("%s: %s missing", dir, name)
			}
		}
		if vs := wfCheck(files); len(vs) > 0 {
			t.Errorf("the repository's workflows break the credential rules:\n\t%s", wfJoin(vs))
		}

		// The scan must understand the real gate caller: its exemption
		// covers the secrets: key and one line per gate secret, no more.
		exempt, names, _ := wfParse(wfGateFile, files[wfGateFile]).gate()
		if slices.Sort(names); !slices.Equal(names, wfGateSecrets) || len(exempt) != len(wfGateSecrets)+1 {
			t.Errorf("%s: gate secrets = %q on %d exempt lines, want %q on %d", wfGateFile, names, len(exempt), wfGateSecrets, len(wfGateSecrets)+1)
		}

		// The scan must understand the real alert workflow: exactly one step
		// holds the credentials, and it is the one that calls curl.
		alert := wfParse(wfAlertFile, files[wfAlertFile])
		var holders []string
		for _, s := range alert.steps() {
			if s.secret {
				holders = append(holders, s.script())
			}
		}
		if len(holders) != 1 || !strings.Contains(holders[0], "curl") {
			t.Errorf("%s: steps holding secrets = %q, want the one pushover step", wfAlertFile, holders)
		}
	})

	// ci.yml's two run: > bodies are scanned: an inputs.body expression on
	// the last line of each is reported there.
	t.Run("real_ci_folded_bodies_scanned", func(t *testing.T) {
		files := wfReadDir(t, filepath.Join("..", "..", ".github", "workflows"))
		ci := wfParse("ci.yml", files["ci.yml"])
		var folded []int // last body line of each run: > body
		for _, s := range ci.steps() {
			for i, l := range s.run {
				if !l.content && strings.TrimSpace(wfStripComment(l.value)) == ">" {
					last := 0
					for _, b := range s.run[i+1:] {
						if strings.TrimSpace(b.text) != "" {
							last = b.n
						}
					}
					folded = append(folded, last)
				}
			}
		}
		if len(folded) != 2 || slices.Contains(folded, 0) {
			t.Fatalf("ci.yml: last lines of the run: > bodies = %v, want two", folded)
		}
		lines := strings.Split(string(files["ci.yml"]), "\n")
		var want []string
		for _, n := range folded {
			lines[n-1] += " ${{ inputs.body }}"
			want = append(want, fmt.Sprintf("ci.yml:%d %s", n, wfRuleRunExpr))
		}
		files["ci.yml"] = []byte(strings.Join(lines, "\n"))
		if got := wfKeys(wfCheck(files)); !slices.Equal(got, want) {
			t.Errorf("got\n\t%s\nwant\n\t%s", strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
		}
	})

	fixtures, err := filepath.Glob(filepath.Join("testdata", "workflows", "*.txtar"))
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, fx := range fixtures {
		name := strings.TrimSuffix(filepath.Base(fx), ".txtar")
		have[name] = true
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(fx)
			if err != nil {
				t.Fatal(err)
			}
			sections := wfTxtar(data)
			wantText, ok := sections["want"]
			if !ok {
				t.Fatal("no -- want -- section")
			}
			delete(sections, "want")
			dir := t.TempDir()
			for p, b := range sections {
				if err := os.WriteFile(filepath.Join(dir, p), b, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var want []string
			for _, w := range strings.Split(string(wantText), "\n") {
				if w = strings.TrimSpace(w); w != "" {
					want = append(want, w)
				}
			}
			slices.Sort(want)
			vs := wfCheck(wfReadDir(t, dir))
			if got := wfKeys(vs); !slices.Equal(got, want) {
				t.Errorf("got\n\t%s\nwant\n\t%s", wfJoin(vs), strings.Join(want, "\n\t"))
			}
		})
	}
	// The negatives the design lists for this test must all be present.
	for _, name := range []string{
		"secrets_in_ci_yml",
		"tojson_secrets",
		"secrets_index_syntax",
		"secrets_inherit",
		"secrets_job_env",
		"secrets_in_run",
		"inputs_body_single_line_run",
		"inputs_body_folded_run",
		"inputs_body_literal_strip_run",
		"set_euxo_pipefail",
		"trigger_pull_request_target",
		"trigger_workflow_run",
		"alert_second_trigger",
		"secrets_in_yaml_workflow",
		"ok_dep_review_gate",
		"dep_review_second_workflow_run",
		"dep_review_extra_secret",
		"dep_review_ref_not_sha",
		"dep_review_shape",
	} {
		if !have[name] {
			t.Errorf("fixture testdata/workflows/%s.txtar missing", name)
		}
	}
}

// TestFuzzMatrix keeps fuzz.yml's matrix in step with the fuzz targets:
// every top-level func FuzzX( in a *_test.go file of the root module has
// exactly one {target: FuzzX, pkg: ./dir} row, and every row names such a
// target. Directories with their own go.mod (the tools module), testdata
// directories and directories go ignores (leading '.' or '_') are skipped.
func TestFuzzMatrix(t *testing.T) {
	t.Run("real", func(t *testing.T) {
		root := filepath.Join("..", "..")
		yml, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "fuzz.yml"))
		if err != nil {
			t.Fatal(err)
		}
		if errs := wfFuzzMatrix(t, root, yml); len(errs) > 0 {
			t.Errorf("fuzz.yml's matrix and the fuzz targets disagree:\n\t%s", strings.Join(errs, "\n\t"))
		}
	})
	t.Run("negatives", func(t *testing.T) {
		root := t.TempDir()
		for p, src := range map[string]string{
			"go.mod":                 "module m\n",
			"a_test.go":              "package m\nfunc FuzzA(f *testing.F) {}\nfunc FuzzB(f *testing.F) {}\n",
			"sub/b_test.go":          "package sub\nfunc FuzzC(f *testing.F) {}\n",
			"sub/testdata/x_test.go": "package x\nfunc FuzzT(f *testing.F) {}\n",
			"tools/go.mod":           "module t\n",
			"tools/y_test.go":        "package t\nfunc FuzzTool(f *testing.F) {}\n",
			"sub/c.go":               "package sub\nfunc FuzzNotATest(f *testing.F) {}\n",
			"_ignored/z_test.go":     "package z\nfunc FuzzZ(f *testing.F) {}\n",
			"sub/method_test.go":     "package sub\nfunc (x) FuzzM(f *testing.F) {}\n",
		} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, p), []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		yml := "jobs:\n  fuzz:\n    strategy:\n      matrix:\n        include:\n" +
			"          - {target: FuzzA, pkg: .}\n" +
			"          - {target: FuzzA, pkg: .}\n" +
			"          - {target: FuzzC, pkg: .}\n" +
			"          - {target: FuzzGone, pkg: ./sub}\n" +
			"          - target: FuzzC\n"
		want := []string{
			`fuzz.yml:10: cannot read the matrix row "- target: FuzzC"`,
			"FuzzA in .: 2 matrix rows",
			"FuzzB in .: no matrix row",
			"FuzzC in ./sub: no matrix row",
			"fuzz.yml: row {target: FuzzC, pkg: .} names no fuzz target",
			"fuzz.yml: row {target: FuzzGone, pkg: ./sub} names no fuzz target",
		}
		if got := wfFuzzMatrix(t, root, []byte(yml)); !slices.Equal(got, want) {
			t.Errorf("got\n\t%s\nwant\n\t%s", strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
		}
	})
}

var (
	wfFuzzFuncRe = regexp.MustCompile(`(?m)^func (Fuzz\w*)\(`)
	wfFuzzRowRe  = regexp.MustCompile(`^\s*-\s*\{\s*target:\s*(Fuzz\w*)\s*,\s*pkg:\s*(\.(?:/[^\s,}]+)?)\s*\}\s*(?:#.*)?$`)
)

// wfFuzzMatrix compares fuzz.yml's matrix rows with the fuzz targets of
// the module rooted at root and returns the disagreements, unreadable rows
// first, then targets by package and name, then stale rows.
func wfFuzzMatrix(t *testing.T, root string, yml []byte) []string {
	t.Helper()
	type key struct{ target, pkg string }
	targets := map[key]bool{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if rel == "." {
				return nil
			}
			if n := d.Name(); n == "testdata" || strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		pkg := "."
		if dir := filepath.ToSlash(filepath.Dir(rel)); dir != "." {
			pkg = "./" + dir
		}
		for _, m := range wfFuzzFuncRe.FindAllStringSubmatch(string(src), -1) {
			targets[key{m[1], pkg}] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var errs []string
	rows := map[key]int{}
	var order []key
	for i, line := range strings.Split(string(yml), "\n") {
		if !strings.Contains(line, "target:") {
			continue
		}
		m := wfFuzzRowRe.FindStringSubmatch(line)
		if m == nil {
			errs = append(errs, fmt.Sprintf("fuzz.yml:%d: cannot read the matrix row %q", i+1, strings.TrimSpace(line)))
			continue
		}
		k := key{m[1], m[2]}
		if rows[k] == 0 {
			order = append(order, k)
		}
		rows[k]++
	}
	for _, k := range slices.SortedFunc(maps.Keys(targets), func(a, b key) int {
		return strings.Compare(a.pkg+" "+a.target, b.pkg+" "+b.target)
	}) {
		switch n := rows[k]; n {
		case 1:
		case 0:
			errs = append(errs, fmt.Sprintf("%s in %s: no matrix row", k.target, k.pkg))
		default:
			errs = append(errs, fmt.Sprintf("%s in %s: %d matrix rows", k.target, k.pkg, n))
		}
	}
	for _, k := range order {
		if !targets[k] {
			errs = append(errs, fmt.Sprintf("fuzz.yml: row {target: %s, pkg: %s} names no fuzz target", k.target, k.pkg))
		}
	}
	return errs
}

const wfAlertFile = "rules-alert.yml"

const (
	wfRuleOutsideAlert = "secrets-outside-alert"
	wfRuleInherit      = "secrets-inherit"
	wfRuleToJSON       = "tojson-secrets"
	wfRuleNotStepEnv   = "secrets-not-step-env"
	wfRuleInRun        = "secrets-in-run"
	wfRuleWithUses     = "secrets-with-uses"
	wfRuleRunExpr      = "run-expression"
	wfRuleMatrixExpr   = "matrix-expression"
	wfRuleXtrace       = "xtrace"
	wfRuleOutput       = "secret-output"
	wfRuleTrigger      = "trigger-forbidden"
	wfRuleAlertTrigger = "alert-trigger"
	wfRuleGate         = "gate-caller"
	wfRuleOn           = "on-unparsed"
	wfRuleYAML         = "yaml-unsupported"
)

type wfViolation struct {
	file string
	line int
	rule string
	msg  string
}

func (v wfViolation) key() string { return fmt.Sprintf("%s:%d %s", v.file, v.line, v.rule) }

// wfKeys returns the sorted, de-duplicated "file:line rule" keys of vs.
func wfKeys(vs []wfViolation) []string {
	var ks []string
	for _, v := range vs {
		ks = append(ks, v.key())
	}
	slices.Sort(ks)
	return slices.Compact(ks)
}

func wfJoin(vs []wfViolation) string {
	var b strings.Builder
	for i, v := range vs {
		if i > 0 {
			b.WriteString("\n\t")
		}
		fmt.Fprintf(&b, "%s: %s", v.key(), v.msg)
	}
	return b.String()
}

// wfReadDir reads every *.yml and *.yaml file directly in dir, keyed by
// base name: the files GitHub runs as workflows.
func wfReadDir(t testing.TB, dir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, e := range entries {
		if ext := path.Ext(e.Name()); e.IsDir() || ext != ".yml" && ext != ".yaml" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = b
	}
	return files
}

// wfTxtar splits a txtar archive into its files; the leading comment is
// dropped.
func wfTxtar(data []byte) map[string][]byte {
	files := map[string][]byte{}
	var name string
	var cur []byte
	inFile := false
	for line := range bytes.Lines(data) {
		s := strings.TrimRight(string(line), "\r\n")
		if strings.HasPrefix(s, "-- ") && strings.HasSuffix(s, " --") && len(s) > 6 {
			if inFile {
				files[name] = cur
			}
			name, cur, inFile = strings.TrimSpace(s[3:len(s)-3]), nil, true
			continue
		}
		if inFile {
			cur = append(cur, line...)
		}
	}
	if inFile {
		files[name] = cur
	}
	return files
}

// wfNode is one level of a line's place in the document: a mapping key or
// a sequence item.
type wfNode struct {
	col  int    // column of the key, or of the item's "-"
	key  string // "" for a sequence item
	item bool
	open bool // a key with nothing after the colon: its children follow
	line int  // the line the node starts on, which identifies it
}

// wfLine is one line the scan placed. YAML comment lines and blank lines
// outside a value are dropped.
type wfLine struct {
	n       int
	text    string
	path    []wfNode // outermost first; the last node is the key or item the line belongs to
	content bool     // a block-scalar body line or a continuation of the last node's value
	value   string   // on the node's own line: everything after "key:" (or "- "), comment included
}

// own reports whether l is the line its last node starts on.
func (l wfLine) own() bool { return !l.content && len(l.path) > 0 && l.path[len(l.path)-1].line == l.n }

type wfFile struct {
	name  string
	lines []wfLine
	bad   []wfViolation
}

var (
	wfKeyRe     = regexp.MustCompile(`^("(?:[^"\\]|\\.)*"|'(?:[^']|'')*'|[A-Za-z0-9_$][A-Za-z0-9_$.\-]*)[ \t]*:(?:[ \t]+(.*))?$`)
	wfBlockRe   = regexp.MustCompile(`^[|>](?:[1-9][+-]?|[+-][1-9]?)?$`)
	wfSecretsRe = regexp.MustCompile(`(?i)\bsecrets\b`)
	wfInheritRe = regexp.MustCompile(`(?i)\bsecrets\s*:\s*inherit\b`)
	wfToJSONRe  = regexp.MustCompile(`(?i)\btojson\s*\(\s*secrets\s*\)`)
	wfXtraceRe  = regexp.MustCompile(`(?i)\bxtrace\b`)
	wfFlowRunRe = regexp.MustCompile(`[{,]\s*["']?(?:run|shell)["']?\s*:`)
	wfEnvKeyRe  = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)["']?\s*:\s*["']?\$\{\{[^}]*\b(?i:secrets)\b`)
)

func (f *wfFile) unsupported(n int, msg string) {
	f.bad = append(f.bad, wfViolation{f.name, n, wfRuleYAML, msg})
}

// wfParse places every line of a workflow by indentation. A key with a
// value on its line owns the following lines indented deeper than the key
// (a block-scalar body, or a plain or flow value continued); a key with no
// value has children.
func wfParse(name string, src []byte) *wfFile {
	f := &wfFile{name: name}
	var stack []wfNode
	contentCol := -1
	flow := false // the content lines continue a flow collection
	started := false
	for i, raw := range strings.Split(string(src), "\n") {
		n := i + 1
		text := strings.TrimSuffix(raw, "\r")
		trimmed := strings.TrimSpace(text)
		indent := len(text) - len(strings.TrimLeft(text, " "))
		if contentCol >= 0 {
			if trimmed == "" || indent > contentCol {
				f.lines = append(f.lines, wfLine{n: n, text: text, path: slices.Clone(stack), content: true})
				if flow && wfFlowProps(wfStripComment(trimmed), true) {
					f.unsupported(n, "anchor, alias or tag in a flow collection")
				}
				continue
			}
			contentCol = -1
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if indent < len(text) && text[indent] == '\t' {
			f.unsupported(n, "tab in indentation")
			continue
		}
		if trimmed == "---" && !started {
			continue
		}
		if trimmed == "---" || trimmed == "..." || strings.HasPrefix(trimmed, "--- ") || strings.HasPrefix(trimmed, "%") {
			f.unsupported(n, "document marker or directive")
			continue
		}
		started = true

		rest, col := text[indent:], indent
		dash := wfIsDash(rest)
		for len(stack) > 0 {
			top := stack[len(stack)-1]
			if top.col < col || top.col == col && dash && !top.item && top.open {
				break
			}
			stack = stack[:len(stack)-1]
		}
		items := 0
		for dash {
			stack = append(stack, wfNode{col: col, item: true, open: true, line: n})
			items++
			rest = rest[1:]
			sp := len(rest) - len(strings.TrimLeft(rest, " "))
			col += 1 + sp
			rest = rest[sp:]
			dash = wfIsDash(rest)
		}
		if rest == "" {
			f.lines = append(f.lines, wfLine{n: n, text: text, path: slices.Clone(stack)})
			continue
		}
		m := wfKeyRe.FindStringSubmatch(rest)
		if m == nil {
			if items == 0 {
				f.unsupported(n, "not a mapping key or a sequence item")
				continue
			}
			// A scalar or flow-collection item.
			stack[len(stack)-1].open = false
			f.lines = append(f.lines, wfLine{n: n, text: text, path: slices.Clone(stack), value: rest})
			v := wfStripComment(rest)
			f.props(n, v)
			contentCol, flow = stack[len(stack)-1].col, wfIsFlow(v)
			continue
		}
		key, value := wfUnquote(m[1]), m[2]
		v := wfStripComment(value)
		stack = append(stack, wfNode{col: col, key: key, open: v == "", line: n})
		f.lines = append(f.lines, wfLine{n: n, text: text, path: slices.Clone(stack), value: value})
		if v != "" {
			f.props(n, v)
			contentCol, flow = col, wfIsFlow(v)
		}
	}
	return f
}

// props reports an anchor, alias or tag in the value v of line n: at its
// start, or starting any node of a flow collection.
func (f *wfFile) props(n int, v string) {
	switch {
	case v != "" && strings.ContainsAny(v[:1], "&*!"):
		f.unsupported(n, "anchor, alias or tag")
	case wfIsFlow(v) && wfFlowProps(v, false):
		f.unsupported(n, "anchor, alias or tag in a flow collection")
	}
}

func wfIsFlow(v string) bool { return v != "" && (v[0] == '{' || v[0] == '[') }

// wfFlowProps reports an &, * or ! starting a node of a flow collection:
// outside a quoted scalar, with nothing but blanks between it and the
// "{", "[", "," or ":" before it (or the start of the line, if start is
// set: a continued collection). Inside a plain scalar (a glob, a
// background job, a && b) they are text.
func wfFlowProps(v string, start bool) bool {
	node := start
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c == ' ' || c == '\t':
		case node && (c == '"' || c == '\''):
			j := i + 1
			for ; j < len(v); j++ {
				if c == '"' && v[j] == '\\' {
					j++
				} else if v[j] == c {
					if c == '\'' && j+1 < len(v) && v[j+1] == '\'' {
						j++
						continue
					}
					break
				}
			}
			i, node = j, false
		case node && (c == '&' || c == '*' || c == '!'):
			return true
		default:
			node = strings.IndexByte("{[,:", c) >= 0
		}
	}
	return false
}

func wfIsDash(s string) bool { return s == "-" || strings.HasPrefix(s, "- ") }

func wfUnquote(k string) string {
	if len(k) >= 2 && (k[0] == '"' || k[0] == '\'') && k[len(k)-1] == k[0] {
		return k[1 : len(k)-1]
	}
	return k
}

// wfStripComment drops a trailing YAML comment from a value and trims it.
// Quotes are honoured only where YAML gives them meaning: in a quoted
// scalar or a flow collection.
func wfStripComment(v string) string {
	v = strings.TrimSpace(v)
	quoting := v != "" && strings.ContainsRune(`"'{[`, rune(v[0]))
	var q byte
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case q != 0:
			if c == '\\' && q == '"' {
				i++
			} else if c == q {
				q = 0
			}
		case quoting && (c == '"' || c == '\''):
			q = c
		case c == '#' && (i == 0 || v[i-1] == ' ' || v[i-1] == '\t'):
			return strings.TrimSpace(v[:i])
		}
	}
	return v
}

// wfStep places a line inside a job step: the step item's line, and the
// key directly under the item ("" on the item's own scalar line).
func wfStep(path []wfNode) (step int, key string, ok bool) {
	if len(path) < 4 || path[0].key != "jobs" || path[1].item || path[2].key != "steps" || !path[3].item {
		return 0, "", false
	}
	if len(path) > 4 {
		key = path[4].key
	}
	return path[3].line, key, true
}

type wfStepInfo struct {
	line   int
	secret bool     // its env: mentions secrets
	vars   []string // env names whose value mentions secrets
	uses   int      // line of its uses:, 0 if none
	run    []wfLine // its run: key line and body
}

// script returns the step's run: text with body lines in order; the key
// line contributes its value unless that is a block indicator.
func (s *wfStepInfo) script() string {
	var b strings.Builder
	for _, l := range wfScriptLines(s.run) {
		b.WriteString(l.s)
		b.WriteByte('\n')
	}
	return b.String()
}

func (f *wfFile) steps() []*wfStepInfo {
	byLine := map[int]*wfStepInfo{}
	var order []*wfStepInfo
	for _, l := range f.lines {
		id, key, ok := wfStep(l.path)
		if !ok {
			continue
		}
		s := byLine[id]
		if s == nil {
			s = &wfStepInfo{line: id}
			byLine[id] = s
			order = append(order, s)
		}
		switch key {
		case "env":
			if wfSecretsRe.MatchString(l.text) {
				s.secret = true
				for _, m := range wfEnvKeyRe.FindAllStringSubmatch(l.text, -1) {
					s.vars = append(s.vars, m[1])
				}
			}
		case "uses":
			if l.own() && len(l.path) == 5 {
				s.uses = l.n
			}
		case "run":
			s.run = append(s.run, l)
		}
	}
	return order
}

// wfRunText is the part of a run: line that is script text.
func wfRunText(l wfLine) string {
	if l.content {
		return l.text
	}
	if l.own() {
		return l.value
	}
	return l.text
}

func wfCheck(files map[string][]byte) []wfViolation {
	var out []wfViolation
	for _, name := range slices.Sorted(maps.Keys(files)) {
		f := wfParse(name, files[name])
		out = append(out, f.bad...)
		out = append(out, f.check()...)
	}
	return out
}

func (f *wfFile) check() []wfViolation {
	var out []wfViolation
	add := func(n int, rule, format string, args ...any) {
		out = append(out, wfViolation{f.name, n, rule, fmt.Sprintf(format, args...)})
	}
	var gateLines map[int]bool // the gate call's secrets lines, exempt below
	if f.name == wfGateFile {
		var vs []wfViolation
		gateLines, _, vs = f.gate()
		out = append(out, vs...)
	}
	for _, l := range f.lines {
		_, key, inStep := wfStep(l.path)
		isRun := inStep && key == "run"
		last := l.path[len(l.path)-1]
		if wfSecretsRe.MatchString(l.text) && !gateLines[l.n] {
			if f.name != wfAlertFile {
				add(l.n, wfRuleOutsideAlert, "secrets mentioned outside %s", wfAlertFile)
			}
			switch {
			case isRun:
				add(l.n, wfRuleInRun, "secrets in run: text")
			case !inStep || key != "env":
				add(l.n, wfRuleNotStepEnv, "secrets outside a step-level env:")
			}
		}
		if wfInheritRe.MatchString(l.text) {
			add(l.n, wfRuleInherit, "secrets: inherit")
		}
		if wfToJSONRe.MatchString(l.text) {
			add(l.n, wfRuleToJSON, "toJSON(secrets)")
		}
		if wfXtraceRe.MatchString(l.text) {
			add(l.n, wfRuleXtrace, "xtrace")
		}
		if wfInStrategy(l.path) && strings.Contains(l.text, "${{") {
			add(l.n, wfRuleMatrixExpr, "${{ }} under strategy: (matrix values must be literals)")
		}
		switch {
		case isRun:
			text := wfRunText(l)
			for _, e := range wfExprs(text) {
				if e.err != "" {
					add(l.n, wfRuleRunExpr, "%s", e.err)
				} else if !wfExprAllowed(e.expr) {
					add(l.n, wfRuleRunExpr, "${{%s}} in run: text: only matrix.* and github.event_name may be inlined", e.expr)
				}
			}
			if wfTraces(text) {
				add(l.n, wfRuleXtrace, "shell tracing in run: text")
			}
		case last.key == "shell":
			if wfTraces(l.text) {
				add(l.n, wfRuleXtrace, "shell tracing in shell:")
			}
		case wfFlowRunRe.MatchString(l.text):
			add(l.n, wfRuleYAML, "run: or shell: inside a flow collection")
		}
	}

	out = append(out, f.checkOn()...)

	for _, s := range f.steps() {
		if !s.secret {
			continue
		}
		if s.uses != 0 {
			add(s.uses, wfRuleWithUses, "a step holding secrets runs an action")
		}
		for _, v := range wfOutput(s) {
			add(v.line, wfRuleOutput, "%s", v.msg)
		}
	}
	return out
}

// wfInStrategy reports a line under a job's strategy: key, its own line
// included.
func wfInStrategy(path []wfNode) bool {
	return len(path) >= 3 && path[0].key == "jobs" && !path[1].item && path[2].key == "strategy"
}

// checkOn reads the top-level on: key in each form (scalar, flow sequence,
// flow mapping, block mapping, block sequence).
func (f *wfFile) checkOn() []wfViolation {
	var out []wfViolation
	add := func(n int, rule, format string, args ...any) {
		out = append(out, wfViolation{f.name, n, rule, fmt.Sprintf(format, args...)})
	}
	type trigger struct {
		name string
		line int
	}
	var triggers []trigger
	onLine := 0
	var inline strings.Builder
	for _, l := range f.lines {
		if len(l.path) == 0 || l.path[0].key != "on" || l.path[0].item {
			continue
		}
		if l.own() && len(l.path) == 1 {
			if onLine != 0 {
				add(l.n, wfRuleOn, "on: repeated")
			}
			onLine = l.n
			inline.WriteString(wfStripComment(l.value))
			continue
		}
		if len(l.path) == 1 && l.content {
			inline.WriteString(" " + wfStripComment(l.text))
			continue
		}
		if len(l.path) == 2 && l.own() {
			if nd := l.path[1]; nd.item {
				triggers = append(triggers, trigger{wfUnquote(wfStripComment(l.value)), l.n})
			} else {
				triggers = append(triggers, trigger{nd.key, l.n})
			}
		}
	}
	if onLine == 0 {
		return append(out, wfViolation{f.name, 1, wfRuleOn, "no top-level on:"})
	}
	if v := strings.TrimSpace(inline.String()); v != "" {
		if len(triggers) > 0 {
			add(onLine, wfRuleOn, "on: has both a value and children")
		}
		names, ok := wfFlowNames(v)
		if !ok {
			add(onLine, wfRuleOn, "cannot read on: %s", v)
		}
		for _, nm := range names {
			triggers = append(triggers, trigger{nm, onLine})
		}
	}
	if len(triggers) == 0 {
		add(onLine, wfRuleOn, "on: names no trigger")
	}
	for _, tr := range triggers {
		gate := f.name == wfGateFile
		switch {
		case tr.name == "pull_request_target" || tr.name == "workflow_run" && !gate:
			add(tr.line, wfRuleTrigger, "%s trigger", tr.name)
		case gate && !slices.Contains([]string{"workflow_run", "schedule", "workflow_dispatch"}, tr.name):
			add(tr.line, wfRuleGate, "%s trigger: %s runs on workflow_run, schedule and workflow_dispatch only", tr.name, wfGateFile)
		}
	}
	if f.name == wfAlertFile && (len(triggers) != 1 || triggers[0].name != "workflow_dispatch") {
		add(onLine, wfRuleAlertTrigger, "%s must have workflow_dispatch as its only trigger", wfAlertFile)
	}
	return out
}

// wfGateFile is the dep-review gate's caller: the one workflow that may
// use workflow_run and pass secrets to a called workflow.
const wfGateFile = "dep-review.yaml"

// wfGateSecrets are the secrets the gate call may pass, each as
// NAME: ${{ secrets.NAME }}.
var wfGateSecrets = []string{"DEP_REVIEW_APP_KEY", "DEP_REVIEW_REBASE_TOKEN", "PUSHOVER_APP_TOKEN", "PUSHOVER_USER_KEY"}

// wfGateUsesRe is the gate's reusable workflow, pinned by commit.
var wfGateUsesRe = regexp.MustCompile(`^sadbox/dep-review/\.github/workflows/gate\.yml@[0-9a-f]{40}$`)

// wfGateJobPerms are the gate job's permissions, all of them optional.
var wfGateJobPerms = map[string]string{"contents": "read", "pull-requests": "read", "id-token": "write"}

// gate checks wfGateFile against the gate's caller shape, reading only
// the block forms that shape uses and reporting anything else:
//
//   - top-level keys name, on, permissions, concurrency and jobs, with
//     permissions exactly {};
//   - on: a block mapping of workflow_run (exactly workflows:
//     [dep-review-trigger] and types: [completed]), optionally schedule
//     (- cron: entries) and workflow_dispatch (no inputs); checkOn reports
//     any other trigger;
//   - one job, whose keys are uses: (sadbox/dep-review's gate.yml at a
//     40-hex commit), permissions: (a subset of wfGateJobPerms), secrets:
//     and with: (literals only).
//
// It returns the lines the secrets rules exempt: the job's secrets: key
// and each NAME: ${{ secrets.NAME }} line for a name in wfGateSecrets
// (the first of each), only while the job's uses: is the pinned gate. Any
// other line naming secrets, in this file too, gets the usual rules.
// names are the secrets the exempt lines pass.
func (f *wfFile) gate() (exempt map[int]bool, names []string, out []wfViolation) {
	add := func(n int, format string, args ...any) {
		out = append(out, wfViolation{f.name, n, wfRuleGate, fmt.Sprintf(format, args...)})
	}
	type secretLine struct {
		job, name string // name is "" for the secrets: key line
		n         int
	}
	var (
		secretLines []secretLine
		jobs        []string
		jobLine     = map[string]int{}
		usesOK      = map[string]bool{}
		hasUses     = map[string]bool{}
		permsLine   int
		wrLine      int
		wr          = map[string]string{} // on.workflow_run's keys and values
		wrKeyLine   = map[string]int{}
	)
	for _, l := range f.lines {
		if l.content && strings.TrimSpace(l.text) == "" {
			continue // a blank line after a value
		}
		p := l.path
		own := l.own()
		v := ""
		if own {
			v = wfStripComment(l.value)
		}
		if p[0].item {
			add(l.n, "not a mapping")
			continue
		}
		switch p[0].key {
		case "name", "concurrency":
		case "permissions":
			if len(p) == 1 && own {
				permsLine = l.n
				if v != "{}" {
					add(l.n, "top-level permissions: %q, want {}", v)
				}
			} else {
				add(l.n, "top-level permissions: must be {}")
			}
		case "on":
			if len(p) == 1 || p[1].item {
				continue // checkOn reads the names; workflow_run then has no block and is reported below
			}
			switch p[1].key {
			case "workflow_run":
				switch {
				case len(p) == 2 && own:
					wrLine = l.n
					if v != "" {
						add(l.n, "workflow_run: must be a block mapping")
					}
				case len(p) == 3 && own && !p[2].item:
					if _, dup := wr[p[2].key]; dup {
						add(l.n, "workflow_run: %s repeated", p[2].key)
					}
					wr[p[2].key], wrKeyLine[p[2].key] = v, l.n
				default:
					add(l.n, "workflow_run: holds only workflows: and types: flow values")
				}
			case "schedule":
				switch {
				case len(p) == 2 && own && v == "":
				case len(p) == 4 && p[2].item && p[3].key == "cron" && own && !strings.Contains(l.text, "${{"):
				default:
					add(l.n, "schedule: holds only - cron: entries")
				}
			case "workflow_dispatch":
				if len(p) != 2 || !own || v != "" && v != "{}" {
					add(l.n, "workflow_dispatch: takes no inputs")
				}
			}
		case "jobs":
			if len(p) == 1 {
				if !own || v != "" {
					add(l.n, "jobs: must be a block mapping")
				}
				continue
			}
			if p[1].item {
				add(l.n, "jobs: must be a block mapping")
				continue
			}
			id := p[1].key
			if len(p) == 2 {
				if own && v == "" {
					jobs, jobLine[id] = append(jobs, id), l.n
				} else {
					add(l.n, "job %s must be a block mapping", id)
				}
				continue
			}
			if p[2].item {
				add(l.n, "job %s must be a block mapping", id)
				continue
			}
			switch k := p[2].key; k {
			case "uses":
				hasUses[id] = true
				if len(p) == 3 && own && wfGateUsesRe.MatchString(v) {
					usesOK[id] = true
				} else {
					add(l.n, "uses: %q is not sadbox/dep-review/.github/workflows/gate.yml pinned to a 40-hex commit SHA", strings.TrimSpace(wfStripComment(wfRunText(l))))
				}
			case "permissions":
				switch {
				case len(p) == 3 && own && v == "":
				case len(p) == 4 && own && !p[3].item && wfGateJobPerms[p[3].key] != "" && v == wfGateJobPerms[p[3].key]:
				default:
					add(l.n, "job permissions: only a block mapping of contents: read, pull-requests: read, id-token: write")
				}
			case "secrets":
				switch {
				case len(p) == 3 && own && v == "":
					secretLines = append(secretLines, secretLine{id, "", l.n})
				case len(p) == 3:
					add(l.n, "secrets: must be a block mapping of %s", strings.Join(wfGateSecrets, ", "))
				case len(p) == 4 && own && !p[3].item:
					if nm := p[3].key; slices.Contains(wfGateSecrets, nm) && v == "${{ secrets."+nm+" }}" {
						secretLines = append(secretLines, secretLine{id, nm, l.n})
					} // anything else is left to the secrets rules
				default:
					add(l.n, "secrets: holds only NAME: ${{ secrets.NAME }} lines")
				}
			case "with":
				if strings.Contains(l.text, "${{") {
					add(l.n, "with: takes literals only")
				}
			default:
				if len(p) == 3 && own {
					add(l.n, "job key %s: the gate job has only uses:, permissions:, secrets: and with:", k)
				}
			}
		default:
			if len(p) == 1 && own {
				add(l.n, "top-level key %s: %s has only name, on, permissions, concurrency and jobs", p[0].key, wfGateFile)
			}
		}
	}

	if permsLine == 0 {
		add(1, "no top-level permissions: {}")
	}
	if wrLine == 0 {
		add(1, "no on.workflow_run: block naming workflows: [dep-review-trigger]")
	} else {
		for k, want := range map[string]string{"workflows": "dep-review-trigger", "types": "completed"} {
			v, ok := wr[k]
			if !ok {
				add(wrLine, "workflow_run: has no %s: [%s]", k, want)
				continue
			}
			if got, ok := wfFlowNames(v); v == "" || !ok || !slices.Equal(got, []string{want}) {
				add(wrKeyLine[k], "workflow_run: %s: %s, want [%s]", k, v, want)
			}
		}
		for k, n := range wrKeyLine {
			if k != "workflows" && k != "types" {
				add(n, "workflow_run: %s: is not part of the gate's trigger", k)
			}
		}
	}
	switch {
	case len(jobs) == 0:
		add(1, "no gate job")
	case len(jobs) > 1:
		for _, id := range jobs[1:] {
			add(jobLine[id], "job %s: %s holds one job, the gate call", id, wfGateFile)
		}
	}
	for _, id := range jobs {
		if !hasUses[id] {
			add(jobLine[id], "job %s has no uses: of the gate", id)
		}
	}

	exempt = map[int]bool{}
	seen := map[string]bool{}
	for _, s := range secretLines {
		if len(jobs) != 1 || s.job != jobs[0] || !usesOK[s.job] || seen[s.name] {
			continue
		}
		exempt[s.n], seen[s.name] = true, true
		if s.name != "" {
			names = append(names, s.name)
		}
	}
	return exempt, names, out
}

// wfFlowNames reads a scalar, a flow sequence of scalars or the top-level
// keys of a flow mapping.
func wfFlowNames(v string) ([]string, bool) {
	if v[0] != '[' && v[0] != '{' {
		if strings.ContainsAny(v, ",:[]{}") {
			return nil, false
		}
		return []string{wfUnquote(v)}, true
	}
	closer := map[byte]byte{'[': ']', '{': '}'}[v[0]]
	if v[len(v)-1] != closer {
		return nil, false
	}
	var names []string
	for _, part := range wfSplitTop(v[1 : len(v)-1]) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if v[0] == '{' {
			k, _, ok := strings.Cut(part, ":")
			if !ok {
				return nil, false
			}
			part = strings.TrimSpace(k)
		}
		if strings.ContainsAny(part, "[]{}:,") {
			return nil, false
		}
		names = append(names, wfUnquote(part))
	}
	return names, true
}

// wfSplitTop splits s at commas outside quotes and brackets.
func wfSplitTop(s string) []string {
	var parts []string
	depth, start := 0, 0
	var q byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case q != 0:
			if c == q {
				q = 0
			}
		case c == '"' || c == '\'':
			q = c
		case c == '[' || c == '{':
			depth++
		case c == ']' || c == '}':
			depth--
		case c == ',' && depth == 0:
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	return append(parts, s[start:])
}

type wfExpr struct{ expr, err string }

// wfExprs returns every ${{ }} expression in s.
func wfExprs(s string) []wfExpr {
	var out []wfExpr
	for {
		i := strings.Index(s, "${{")
		if i < 0 {
			return out
		}
		j := strings.Index(s[i+3:], "}}")
		if j < 0 {
			return append(out, wfExpr{err: "unterminated ${{ in run: text"})
		}
		out = append(out, wfExpr{expr: s[i+3 : i+3+j]})
		s = s[i+3+j+2:]
	}
}

var (
	wfIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*(?:\.[A-Za-z0-9_*-]+)*`)
	wfNumRe   = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?`)
)

// wfExprAllowed reports whether an expression references only matrix.*
// and github.event_name, with string, number and boolean literals,
// comparison and logical operators and parentheses. Function calls and
// index syntax are refused.
func wfExprAllowed(e string) bool {
	for i := 0; i < len(e); {
		c := e[i]
		switch {
		case c == ' ' || c == '\t' || c == '(' || c == ')':
			i++
		case c == '\'':
			j := i + 1
			for {
				k := strings.IndexByte(e[j:], '\'')
				if k < 0 {
					return false
				}
				j += k + 1
				if j < len(e) && e[j] == '\'' {
					j++
					continue
				}
				break
			}
			i = j
		case strings.HasPrefix(e[i:], "==") || strings.HasPrefix(e[i:], "!=") ||
			strings.HasPrefix(e[i:], "<=") || strings.HasPrefix(e[i:], ">=") ||
			strings.HasPrefix(e[i:], "&&") || strings.HasPrefix(e[i:], "||"):
			i += 2
		case c == '!' || c == '<' || c == '>':
			i++
		case wfNumRe.MatchString(e[i:]):
			i += len(wfNumRe.FindString(e[i:]))
		default:
			id := wfIdentRe.FindString(e[i:])
			if id == "" {
				return false
			}
			i += len(id)
			rest := strings.TrimLeft(e[i:], " \t")
			if strings.HasPrefix(rest, "(") || strings.HasPrefix(rest, "[") {
				return false
			}
			switch {
			case id == "github.event_name", id == "true", id == "false", id == "null":
			case strings.HasPrefix(id, "matrix.") && len(id) > len("matrix."):
			default:
				return false
			}
		}
	}
	return true
}

// wfTraces reports shell tracing: set with an option cluster holding x, or
// a shell (sh, bash, dash, ksh, zsh) started with one. Quote characters
// are dropped from the tokens first, so set -x inside a quoted string run
// by eval or sh -c counts too.
func wfTraces(s string) bool {
	var toks []string
	for _, t := range wfShellTokens(s) {
		if t = strings.Trim(t, `"'`); t != "" {
			toks = append(toks, t)
		}
	}
	for i, t := range toks {
		switch {
		case t == "set":
			for _, a := range toks[i+1:] {
				if a == "--" || wfSeparator(a) {
					break
				}
				if wfXCluster(a) {
					return true
				}
			}
		case slices.Contains([]string{"sh", "bash", "dash", "ksh", "zsh"}, path.Base(t)):
			for _, a := range toks[i+1:] {
				if !strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "+") {
					break
				}
				if wfXCluster(a) {
					return true
				}
			}
		}
	}
	return false
}

func wfXCluster(a string) bool {
	return strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a, 'x')
}

func wfSeparator(t string) bool { return strings.ContainsAny(t[:1], ";&|()`#") }

// wfShellTokens splits s at blanks, with ; & | ( ) ` and # as tokens of
// their own.
func wfShellTokens(s string) []string {
	var toks []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			toks = append(toks, cur.String())
			cur.Reset()
		}
	}
	for _, r := range s {
		switch {
		case r == ' ' || r == '\t' || r == '\n':
			flush()
		case strings.ContainsRune(";&|()`#", r):
			flush()
			toks = append(toks, string(r))
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return toks
}

type wfScriptLine struct {
	n int
	s string
}

// wfScriptLines returns a step's run: text as logical lines, backslash
// continuations joined, each with the line it starts on.
func wfScriptLines(run []wfLine) []wfScriptLine {
	var out []wfScriptLine
	cont := false
	for _, l := range run {
		s := wfRunText(l)
		if l.own() && wfBlockRe.MatchString(wfStripComment(s)) {
			continue
		}
		s = strings.TrimSpace(s)
		if cont {
			out[len(out)-1].s = strings.TrimSuffix(out[len(out)-1].s, `\`) + " " + s
		} else {
			out = append(out, wfScriptLine{l.n, s})
		}
		cont = strings.HasSuffix(s, `\`)
	}
	return out
}

// wfSegments splits a shell line at && || ; and newlines outside quotes
// and $( ), keeping pipelines whole.
func wfSegments(s string) []string {
	var segs []string
	var q byte
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && q != '\'':
			i++
		case q == '\'':
			if c == '\'' {
				q = 0
			}
		case c == '$' && i+1 < len(s) && s[i+1] == '(':
			depth++
			i++
		case c == ')' && depth > 0:
			depth--
		case q == '"':
			if c == '"' {
				q = 0
			}
		case c == '\'' || c == '"':
			q = c
		case depth > 0:
		case c == ';' || c == '\n' || (c == '&' || c == '|') && i+1 < len(s) && s[i+1] == c:
			segs = append(segs, s[start:i])
			if c != ';' && c != '\n' {
				i++
			}
			start = i + 1
		}
	}
	return append(segs, s[start:])
}

var (
	wfCurlRe     = regexp.MustCompile(`\bcurl\b`)
	wfCaptureRe  = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)=\$\(\s*curl\s(.*)\)$`)
	wfVerboseRe  = regexp.MustCompile(`(?:^|\s)(?:-[A-Za-z]*v[A-Za-z]*|--verbose|--trace(?:-ascii|-config)?)(?:[\s=]|$)`)
	wfKeywordsRe = regexp.MustCompile(`^(?:(?:!|if|then|else|elif|do|while|until|\{|\()\s+)*`)
)

var (
	wfAssignRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	wfRedirectRe = regexp.MustCompile(`^[0-9]*(?:&>>|&>|>>|>\||>&|<&|<<<|<<|<>|>|<)`)
)

// wfCommand drops the leading assignments (A=1, A="x y") and redirections
// (>&2, 2>/dev/null, > file) of a simple command's words, leaving the
// command name first.
func wfCommand(words []string) []string {
	for len(words) > 0 {
		w := words[0]
		switch {
		case wfAssignRe.MatchString(w):
			words = words[1:]
			for q := strings.Count(w, `"`)%2 + strings.Count(w, `'`)%2; q > 0 && len(words) > 0; words = words[1:] {
				q -= strings.Count(words[0], `"`)%2 + strings.Count(words[0], `'`)%2
			}
		case wfRedirectRe.MatchString(w):
			words = words[1:]
			if w == wfRedirectRe.FindString(w) && len(words) > 0 {
				words = words[1:] // the target is the next word
			}
		default:
			return words
		}
	}
	return words
}

// wfOutput applies the secret-output rule to a step that holds secrets.
func wfOutput(s *wfStepInfo) []struct {
	line int
	msg  string
} {
	var out []struct {
		line int
		msg  string
	}
	add := func(n int, msg string) {
		out = append(out, struct {
			line int
			msg  string
		}{n, msg})
	}
	ref := func(seg, v string) bool {
		return regexp.MustCompile(`\$\{?` + regexp.QuoteMeta(v) + `\b`).MatchString(seg)
	}
	var resp []string
	for _, l := range wfScriptLines(s.run) {
		for _, seg := range wfSegments(l.s) {
			seg = strings.TrimSpace(seg)
			if seg == "" {
				continue
			}
			capture := wfCurlRe.MatchString(seg) && wfCaptureRe.MatchString(seg)
			for _, v := range s.vars {
				if ref(seg, v) && !capture {
					add(l.n, "references the credential variable $"+v+" outside the curl capture")
				}
			}
			body := strings.TrimSpace(seg[len(wfKeywordsRe.FindString(seg)):])
			words := wfCommand(strings.Fields(body))
			if len(words) == 0 {
				continue
			}
			cmd := words[0]
			switch {
			case cmd == "printenv" || cmd == "env" || cmd == "set" && len(words) == 1,
				slices.Contains([]string{"declare", "typeset", "export"}, cmd) && slices.Contains(words[1:], "-p"):
				add(l.n, "dumps the environment")
			}
			if wfCurlRe.MatchString(seg) {
				m := wfCaptureRe.FindStringSubmatch(seg)
				if m == nil {
					add(l.n, "curl outside a V=$(curl ...) capture")
				} else {
					resp = append(resp, m[1])
					if wfVerboseRe.MatchString(m[2]) {
						add(l.n, "curl with -v or --trace")
					}
					continue
				}
			}
			for _, v := range resp {
				if !ref(seg, v) {
					continue
				}
				q := regexp.QuoteMeta(v)
				jq := regexp.MustCompile(`^echo\s+"?\$\{?` + q + `\}?"?\s*\|\s*jq\s.*>\s*/dev/null$`)
				grep := regexp.MustCompile(`^!?\s*grep\s+-q[A-Za-z]*\s.*<<<\s*"?\$\{?` + q + `\}?"?$`)
				if !jq.MatchString(seg) && !grep.MatchString(seg) {
					add(l.n, "the response $"+v+" is used outside jq >/dev/null or grep -q")
				}
			}
		}
	}
	return out
}
