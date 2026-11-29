package review

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	git "github.com/abxengg/codist-git"
	"github.com/abxengg/codist-review/store"
)

// Some model claims can be settled exactly, without asking the model again: what a line compares, or whether the
// thing a claim calls missing is in another file of the same commit. A claim the facts contradict is kept as a note
// with the reason, never dropped, so a person can still see it. These run before the second look, which a small
// model can also get wrong (it confirmed "strings compared with ==" on two int key codes).

var (
	// "strings compared with ==", "compares the string by reference", "use equals instead of =="
	claimStringEq = regexp.MustCompile(`(?i)(strings?|text)\b[^.]{0,60}(==|!=|identity|reference|same object)|` +
		`compar\w*\s+(the\s+)?strings?|(==|!=)[^.]{0,40}strings?|equals\(?\)?\s+(method\s+)?instead`)
	// "not implemented", "is missing", "never called", "no code that handles", and the wider forms a model writes
	// when another file of the commit does the thing: "missing event publication", "no implementation of the new
	// command builders", "removes the publishing of", "no longer published" (step 3 in the wild, 2026-11-29)
	claimMissing = regexp.MustCompile(`(?i)\b(not\s+(yet\s+)?(implemented|handled|wired|called|used|hooked|invoked|registered|published|fired|emitted|triggered)|` +
		`(is|are)\s+missing|missing\s+(the\s+)?(call|handling|implementation|code|logic|key)|never\s+(called|used|invoked|registered|published)|` +
		`no\s+(code|call|handling)\b|` +
		`missing\s+(\w+\s+){1,3}?(calls?|implementations?|publication|publishing|registration|builders?|events?|wiring|invocation)\b|` +
		`no\s+(\w+\s+){0,2}?(implementations?|registrations?|publication|invocation)\b|` +
		`no\s+longer\s+(published|called|sent|registered|invoked|fired|emitted|triggered|handled)|` +
		`(removes|removed|drops|dropped)\s+(the\s+)?(\w+\s+)?(publishing|publication|calls?|registration|invocation|sending)\s+(of|to)\b)`)
	// A missing check, argument or parameter is about this file's own code, not about work another file does: on the
	// 118 real bugs "Missing argument in method call" was a real one.
	claimMissingOwn = regexp.MustCompile(`(?i)\b(null|checks?|validation|validate|arguments?|parameters?|bounds|range)\b`)
	backticked      = regexp.MustCompile("`([A-Za-z_][A-Za-z0-9_]*)(?:\\(\\))?`")
	quotedCode      = regexp.MustCompile("`([^`]+)`")
	identifier      = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
	constantName    = regexp.MustCompile(`\b[A-Z][A-Z0-9_]{2,}\b`)
	// "a new required parameter breaks callers", "mandatory constructor argument breaks backward compatibility"
	claimNewParam     = regexp.MustCompile(`(?i)\b(new|added|adds|required|mandatory|extra|additional)\s+(\w+\s+){0,2}?(parameter|argument)s?\b`)
	claimBreaksCaller = regexp.MustCompile(`(?i)\b(break|breaks|breaking|broke)\b[^.]{0,80}\b(callers?|backwards?\s+compatib\w*|existing\s+(code|calls|callers|usages?|clients?))|` +
		`\bcallers?\b[^.]{0,80}\b(not\s+shown|do\s+not\s+pass|don't\s+pass|will\s+(fail|break)|must\s+(be\s+updated|change))|\bcompil\w*\s+(will\s+)?fail`)
	declared = regexp.MustCompile(`^\s*(?:@\w+\s+)*(?:(?:public|protected|private|static|final|synchronized|abstract|default|native)\s+)*` +
		`(?:<[^>]+>\s+)?[\w.<>\[\], ?]+\s+(\w+)\s*\(`)
)

// contradict checks the model's findings on one file against exact facts, and turns the contradicted ones into notes.
// codeOnce gives the project's main code at the commit, read the first time a claim needs it; it may be nil.
func (r *Reviewer) contradict(sha string, ch git.FileChange, f Parsed, others []git.FileChange, got []store.Finding, codeOnce func() *code) []store.Finding {
	var main []git.FileChange // the other files' evidence counts only from main code: a test may test what is absent
	for _, o := range others {
		if l := r.langOf(o.Path); l == nil || !l.IsTest(o.Path) {
			main = append(main, o)
		}
	}
	for i, fd := range got {
		if fd.Doubt != "" {
			continue
		}
		why := r.stringEqWrong(ch.Path, f, fd)
		if why == "" {
			why = doneElsewhere(f, ch, main, fd)
		}
		if why == "" && codeOnce != nil {
			why = callersFine(f, fd, codeOnce)
		}
		if why == "" {
			continue
		}
		logger().Debug("model claim contradicted", "sha", sha[:min(7, len(sha))], "path", ch.Path, "line", fd.Line, "title", fd.Title, "why", why)
		got[i].Doubt = why
		got[i].Severity = "low"
		r.trail.step(fd.Key, "exact check", "contradicted", "%s", why)
	}
	return got
}

// stringEqWrong refutes "strings compared with ==" when the language's own type-aware check finds no string
// comparison by == or != on the lines the claim names.
func (r *Reviewer) stringEqWrong(path string, f Parsed, fd store.Finding) string {
	if !claimStringEq.MatchString(fd.Title + " " + fd.Detail) {
		return ""
	}
	lang := r.langOf(path)
	if lang == nil || lang.Name() != "java" {
		return ""
	}
	lines := f.Lines()
	on := map[int]bool{}
	for l := fd.Line; l <= max(fd.Line, fd.EndLine); l++ {
		if l >= 1 && l <= len(lines) && strings.Contains(lines[l-1], "==") || l >= 1 && l <= len(lines) && strings.Contains(lines[l-1], "!=") {
			on[l] = true
		}
	}
	if len(on) == 0 {
		return "" // the claim is about another line; nothing to check here
	}
	for _, is := range lang.Check(f, on, nil) {
		if is.Rule == "string-identity" {
			return ""
		}
	}
	return "Codist checked the types on this line: nothing here compares strings with == or !=."
}

// doneElsewhere refutes "this is not implemented / never called" when another file of the same commit uses the
// method the claim is about, a name the claim quotes, or a name this file's change declares near the claim.
func doneElsewhere(f Parsed, ch git.FileChange, others []git.FileChange, fd store.Finding) string {
	text := fd.Title + " " + fd.Detail
	if len(others) == 0 || !missingClaim(fd.Title, fd.Detail) {
		return ""
	}
	// Most specific first: what the claim quotes, then what this change declares, then the method the claim is in.
	var names []string
	seen := map[string]bool{}
	add := func(ns ...string) {
		sort.Strings(ns)
		for _, n := range ns {
			if n != "" && !seen[n] {
				seen[n] = true
				names = append(names, n)
			}
		}
	}
	var quoted []string
	for _, m := range backticked.FindAllStringSubmatch(text, -1) {
		if len(m[1]) > 2 {
			quoted = append(quoted, m[1])
		}
	}
	add(append(quoted, keys(quotedNames(text))...)...)
	add(keys(newNames(ch, fd))...)
	add(memberAt(f, fd.Line))
	for _, n := range names {
		re := regexp.MustCompile(`\b` + regexp.QuoteMeta(n) + `\b`)
		for _, o := range others {
			for _, l := range strings.Split(o.Patch, "\n") {
				if !strings.HasPrefix(l, "+") || strings.HasPrefix(l, "+++") {
					continue
				}
				code := strings.TrimSpace(l[1:])
				if strings.HasPrefix(code, "//") || strings.HasPrefix(code, "*") || strings.HasPrefix(code, "/*") ||
					strings.HasPrefix(code, "import ") || strings.HasPrefix(code, "package ") {
					continue // a comment or an import does nothing
				}
				if re.MatchString(code) && !declares(code, n) {
					return fmt.Sprintf("This commit does it in another file: %s uses %s (`%s`).", o.Path, n, code)
				}
			}
		}
	}
	return ""
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// missingClaim says a claim calls something missing that another file could be doing, and is not about a check,
// argument or parameter. The title and the sentence that says what is missing are both read for that: Paper 682b09d
// in the wild titled "Missing validation for positive distance limit" and wrote only "but is missing here".
func missingClaim(title, detail string) bool {
	if claimMissingOwn.MatchString(title) {
		return false
	}
	text := title + " " + detail
	for _, at := range claimMissing.FindAllStringIndex(text, -1) {
		if !claimMissingOwn.MatchString(sentenceAt(text, at[0], at[1])) {
			return true
		}
	}
	return false
}

// sentenceAt is the sentence of text that holds text[from:to].
func sentenceAt(text string, from, to int) string {
	start := strings.LastIndex(text[:from], ". ")
	if start < 0 {
		start = 0
	} else {
		start += 2
	}
	end := strings.Index(text[to:], ". ")
	if end < 0 {
		return text[start:]
	}
	return text[start : to+end]
}

// declares says a line only declares name (a class, a method or a constructor of that name): declaring a thing does
// not do what a claim says is missing (Paper 682b09d: a constructor of CraftFishHook was taken as its validation).
func declares(line, name string) bool {
	if m := declared.FindStringSubmatch(line); m != nil && m[1] == name {
		return true
	}
	return regexp.MustCompile(`\b(class|interface|enum|record)\s+` + regexp.QuoteMeta(name) + `\b`).MatchString(line)
}

// generic names say nothing about which code a claim means.
var generic = map[string]bool{"String": true, "Object": true, "Integer": true, "Long": true, "Boolean": true, "Double": true,
	"List": true, "Map": true, "Set": true, "Optional": true, "Collection": true, "Exception": true, "RuntimeException": true,
	"get": true, "set": true, "add": true, "put": true, "of": true, "equals": true, "hashCode": true, "toString": true,
	"build": true, "apply": true, "accept": true, "run": true, "call": true, "size": true, "isEmpty": true, "orElse": true,
	"this": true, "null": true, "new": true, "return": true, "true": true, "false": true, "void": true}

// quotedNames are the specific names in the code a claim quotes: methods it calls and types it names, as in
// `publisher.publishEvent(new AppNamespaceDeletionEvent(appNamespace))`.
func quotedNames(text string) map[string]bool {
	names := map[string]bool{}
	for _, q := range quotedCode.FindAllStringSubmatch(text, -1) {
		for _, at := range identifier.FindAllStringIndex(q[1], -1) {
			n := q[1][at[0]:at[1]]
			call := strings.HasPrefix(strings.TrimSpace(q[1][at[1]:]), "(")
			typ := n[0] >= 'A' && n[0] <= 'Z' && strings.ToUpper(n) != n
			if len(n) > 3 && !generic[n] && (call || typ) {
				names[n] = true
			}
		}
	}
	return names
}

// newNames are the names this file's change declares near the claim's lines, or anywhere when the change adds
// at most 10 lines: constants such as an enum's new commands, and declared methods. A claim that what they serve
// is missing is answered when another file of the commit uses them.
func newNames(ch git.FileChange, fd store.Finding) map[string]bool {
	added, removed := patchLines(ch.Patch)
	old := strings.Join(removed, "\n")
	near := len(added) <= 10
	names := map[string]bool{}
	for _, a := range added {
		if !near && (a.line < fd.Line-3 || a.line > max(fd.Line, fd.EndLine)+3) {
			continue
		}
		code, _, _ := strings.Cut(a.text, "//")
		var found []string
		found = append(found, constantName.FindAllString(code, -1)...)
		if hit := declared.FindStringSubmatch(code); hit != nil {
			found = append(found, hit[1])
		}
		for _, n := range found {
			if !generic[n] && !regexp.MustCompile(`\b`+regexp.QuoteMeta(n)+`\b`).MatchString(old) {
				names[n] = true
			}
		}
	}
	return names
}

type patchLine struct {
	line int
	text string
}

// patchLines are a patch's added lines with their line numbers in the file after it, and its removed lines.
func patchLines(patch string) (added []patchLine, removed []string) {
	n := 0
	for _, l := range strings.Split(patch, "\n") {
		switch {
		case strings.HasPrefix(l, "@@"):
			if m := hunkStart.FindStringSubmatch(l); m != nil {
				n, _ = strconv.Atoi(m[1])
			}
		case strings.HasPrefix(l, "+++") || strings.HasPrefix(l, "---"):
		case strings.HasPrefix(l, "+"):
			added = append(added, patchLine{n, l[1:]})
			n++
		case strings.HasPrefix(l, "-"):
			removed = append(removed, l[1:])
		default:
			n++
		}
	}
	return added, removed
}

var hunkStart = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)`)

// callersFine refutes "a new required parameter breaks callers" when every call of the method in the project
// passes as many values as a declaration of it takes. It reads the project's main code, so it runs only for such
// claims. A method nothing in the project calls is left alone: callers outside it may exist.
func callersFine(f Parsed, fd store.Finding, codeOnce func() *code) string {
	text := fd.Title + " " + fd.Detail
	if !claimNewParam.MatchString(text) || !claimBreaksCaller.MatchString(text) {
		return ""
	}
	name := memberAt(f, fd.Line)
	if name == "" {
		return ""
	}
	c := codeOnce()
	if c == nil || c.ix == nil {
		return ""
	}
	type takes struct {
		n       int
		varargs bool
	}
	var decls []takes
	for _, t := range c.ix.Types {
		for _, m := range t.Methods {
			if m.Name == name {
				va := len(m.Params) > 0 && strings.Contains(m.Params[len(m.Params)-1].Type, "...")
				decls = append(decls, takes{len(m.Params), va})
			}
		}
	}
	if len(decls) == 0 {
		return ""
	}
	accepts := func(n int) bool {
		for _, d := range decls {
			if n == d.n || d.varargs && n >= d.n-1 {
				return true
			}
		}
		return false
	}
	calls, where := 0, map[string]bool{}
	for path, src := range c.sources {
		for _, n := range callArities(string(src), name) {
			if !accepts(n) {
				return ""
			}
			calls++
			where[path[strings.LastIndex(path, "/")+1:]] = true
		}
	}
	if calls == 0 {
		return ""
	}
	files := make([]string, 0, len(where))
	for w := range where {
		files = append(files, w)
	}
	sort.Strings(files)
	return fmt.Sprintf("Codist checked the callers: each of the %d call%s of %s in the project (%s) passes as many values as %s declaration takes.",
		calls, plural1(calls), name, strings.Join(files, ", "), map[bool]string{true: "its", false: "a"}[len(decls) == 1])
}

// callArities is the number of values each call of name in src passes. Declarations and comments are skipped.
func callArities(src, name string) []int {
	re := regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\s*\(`)
	var out []int
	for _, at := range re.FindAllStringIndex(src, -1) {
		lineStart := strings.LastIndexByte(src[:at[0]], '\n') + 1
		before := strings.TrimSpace(src[lineStart:at[0]])
		if t := strings.TrimSpace(src[lineStart:]); strings.HasPrefix(t, "//") || strings.HasPrefix(t, "*") || strings.HasPrefix(t, "/*") {
			continue
		}
		if declaration(before) {
			continue
		}
		if n, ok := arity(src[at[1]-1:]); ok {
			out = append(out, n)
		}
	}
	return out
}

// declaration says the text before a name on its line makes it a declaration: a type comes right before it.
func declaration(before string) bool {
	if before == "" {
		return false
	}
	last := before[len(before)-1]
	if last != '>' && last != ']' && !(last == '_' || last == '$' || last >= '0' && last <= '9' || last >= 'a' && last <= 'z' || last >= 'A' && last <= 'Z') {
		return false // after ".", "=", "(", ",", "!" and the like it is a call
	}
	words := strings.Fields(before)
	switch words[len(words)-1] {
	case "new", "return", "throw", "else", "case", "yield", "assert":
		return false
	}
	return true
}

// arity counts the values in the argument list that src starts with, at "(": commas outside nested brackets,
// strings and generic type arguments.
func arity(src string) (int, bool) {
	depth, generic, commas, any := 0, 0, 0, false
	for i := 0; i < len(src); i++ {
		ch := src[i]
		switch {
		case ch == '"' || ch == '\'':
			for j := i + 1; j < len(src); j++ {
				if src[j] == '\\' {
					j++
					continue
				}
				if src[j] == ch {
					i = j
					break
				}
			}
			any = true
		case ch == '(' || ch == '[' || ch == '{':
			depth++
			if depth > 1 {
				any = true
			}
		case ch == ')' || ch == ']' || ch == '}':
			depth--
			if depth == 0 {
				if !any {
					return 0, true
				}
				return commas + 1, true
			}
		case ch == '<' && i > 0 && i+1 < len(src) && isWord(src[i-1]) && (src[i+1] >= 'A' && src[i+1] <= 'Z' || src[i+1] == '?' || src[i+1] == '>'):
			generic++
		case ch == '>' && generic > 0:
			generic--
		case ch == ',' && depth == 1 && generic == 0:
			commas++
		case ch != ' ' && ch != '\t' && ch != '\n' && ch != '\r':
			any = true
		}
	}
	return 0, false
}

func isWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// memberAt is the name of the method or constructor holding line, from its declaration.
func memberAt(f Parsed, line int) string {
	lines := f.Lines()
	for _, u := range f.Units() {
		for _, m := range u.Members {
			if line < m[0] || line > m[1] {
				continue
			}
			for l := m[0]; l <= m[1] && l <= len(lines); l++ {
				if hit := declared.FindStringSubmatch(lines[l-1]); hit != nil {
					return hit[1]
				}
			}
		}
	}
	return ""
}

// otherChanges is the rest of a commit's changed files, which the model sees in brief so it does not call missing
// what another file of the same commit adds.
func otherChanges(changes []git.FileChange, self string) []git.FileChange {
	var out []git.FileChange
	for _, c := range changes {
		if c.Path != self && c.Status != "deleted" {
			out = append(out, c)
		}
	}
	return out
}

const (
	maxOtherPatch = 1500 // characters of each other file's diff
	maxOthers     = 4000 // in all
)

// othersSection is the prompt section with the commit's other changes.
func othersSection(others []git.FileChange) string {
	if len(others) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n## Other files this commit changes (for context; report problems only in the file under review)\n")
	for _, o := range others {
		if b.Len() > maxOthers {
			b.WriteString("… (more files)\n")
			break
		}
		fmt.Fprintf(&b, "### %s\n```diff\n%s\n```\n", o.Path, clip(o.Patch, maxOtherPatch))
	}
	return b.String()
}
