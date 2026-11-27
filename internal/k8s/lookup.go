package k8s

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"text/template/parse"
)

// LookupWarning explains Helm's offline `lookup` behavior.
const LookupWarning = "template uses Helm's `lookup` function; kube-compose renders offline with no " +
	"Kubernetes API server, so `lookup` always returns an empty map. Guard the call " +
	"(e.g. `if not (lookup ...)`) or supply the value through values files"

// lookupRe is the fallback detector for templates that fail to parse.
var lookupRe = regexp.MustCompile(`\{\{[^}]*\blookup\b`)

// DetectLookup scans raw template sources for calls to `lookup` and
// returns one WARN diagnostic per occurrence, sorted by path.
func DetectLookup(templates map[string]string) []Diagnostic {
	paths := make([]string, 0, len(templates))
	for p := range templates {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var out []Diagnostic
	for _, p := range paths {
		for _, loc := range lookupLocations(p, templates[p]) {
			out = append(out, Diagnostic{
				Status:   Degraded,
				Severity: SeverityWarn,
				Path:     loc,
				Message:  LookupWarning,
			})
		}
	}
	return out
}

// lookupLocations returns "path:line:col" for each `lookup` identifier.
func lookupLocations(name, src string) []string {
	treeSet := map[string]*parse.Tree{}
	t := parse.New(name)
	t.Mode = parse.SkipFuncCheck | parse.ParseComments
	if _, err := t.Parse(src, "", "", treeSet); err != nil {
		if lookupRe.MatchString(src) {
			return []string{name}
		}
		return nil
	}
	names := make([]string, 0, len(treeSet))
	for n := range treeSet {
		names = append(names, n)
	}
	sort.Strings(names)
	seen := map[string]bool{}
	var locs []string
	for _, n := range names {
		tree := treeSet[n]
		walk(tree.Root, func(node parse.Node) {
			id, ok := node.(*parse.IdentifierNode)
			if !ok || id.Ident != "lookup" {
				return
			}
			loc := position(name, src, int(id.Position()))
			if !seen[loc] {
				seen[loc] = true
				locs = append(locs, loc)
			}
		})
	}
	sort.Strings(locs)
	if len(locs) == 0 && treeSet[name] == nil && lookupRe.MatchString(src) {
		locs = append(locs, name)
	}
	return locs
}

// position formats a byte offset as "name:line:col" (both 1-based).
func position(name, src string, off int) string {
	if off < 0 || off > len(src) {
		return name
	}
	before := src[:off]
	line := strings.Count(before, "\n") + 1
	col := off - strings.LastIndex(before, "\n")
	return fmt.Sprintf("%s:%d:%d", name, line, col)
}

func walk(n parse.Node, fn func(parse.Node)) {
	if n == nil {
		return
	}
	switch v := n.(type) {
	case *parse.ListNode:
		if v == nil {
			return
		}
		for _, c := range v.Nodes {
			walk(c, fn)
		}
	case *parse.ActionNode:
		walk(v.Pipe, fn)
	case *parse.PipeNode:
		if v == nil {
			return
		}
		for _, c := range v.Cmds {
			walk(c, fn)
		}
	case *parse.CommandNode:
		for _, a := range v.Args {
			walk(a, fn)
		}
	case *parse.ChainNode:
		walk(v.Node, fn)
	case *parse.IfNode:
		walkBranch(&v.BranchNode, fn)
	case *parse.RangeNode:
		walkBranch(&v.BranchNode, fn)
	case *parse.WithNode:
		walkBranch(&v.BranchNode, fn)
	case *parse.TemplateNode:
		walk(v.Pipe, fn)
	default:
		fn(n)
	}
}

func walkBranch(b *parse.BranchNode, fn func(parse.Node)) {
	walk(b.Pipe, fn)
	walk(b.List, fn)
	walk(b.ElseList, fn)
}
