// Package tmplcheck holds static checks on html/template parse trees, run from
// the commands' tests.
package tmplcheck

import (
	"fmt"
	"html/template"
	"maps"
	"slices"
	"strings"
	"text/template/parse"
)

// NestedForms reports every <form> start tag that can be reached while another
// <form> is still open (#2142). The HTML parser drops such a nested form, so
// its buttons submit the outer form and its </form> closes the outer one early
// (#2138, #2141).
//
// It walks the parse tree from t, following {{template}} calls, instead of
// rendering: every branch is covered without fixture data. Both branches of an
// if/with and zero or one iteration of a range are taken. A condition is
// remembered only when its branch opened or closed a form, so the common
// "{{if .IsAdmin}}<form>…{{if .IsAdmin}}</form>{{end}}" pair is matched up
// instead of reported. Text inside comments, <script> and <style> is skipped.
// Each message carries the template's file:line:col.
func NestedForms(t *template.Template) []string {
	w := &walker{t: t, seen: map[string]bool{}}
	if t.Tree == nil {
		return nil
	}
	w.list([]state{{}}, t.Tree.Root, t.Tree, 0)
	return w.errs
}

const maxStates = 256

type mode uint8

const (
	mData    mode = iota
	mTagName      // reading a tag name after "<" or "</"
	mInTag        // inside a start/end tag, outside quotes
	mDQ           // inside a "…" attribute value
	mSQ           // inside a '…' attribute value
	mComment      // inside <!-- … -->
	mRaw          // inside <script>/<style> content
)

type state struct {
	mode    mode
	closing bool
	name    string // tag name being read, or the raw-text element name
	raw     string // raw-text element to enter when the current tag ends
	depth   int
	assume  map[string]bool
}

func (s state) key() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d|%t|%s|%s|%d", s.mode, s.closing, s.name, s.raw, s.depth)
	for _, k := range slices.Sorted(maps.Keys(s.assume)) {
		fmt.Fprintf(&b, "|%s=%t", k, s.assume[k])
	}
	return b.String()
}

func (s state) with(cond string, v bool) state {
	m := maps.Clone(s.assume)
	if m == nil {
		m = map[string]bool{}
	}
	m[cond] = v
	s.assume = m
	return s
}

type walker struct {
	t    *template.Template
	errs []string
	seen map[string]bool
}

func (w *walker) report(tree *parse.Tree, n parse.Node, msg string) {
	loc, _ := tree.ErrorContext(n)
	e := loc + ": " + msg
	if !w.seen[e] {
		w.seen[e] = true
		w.errs = append(w.errs, e)
	}
}

func dedup(in []state) []state {
	seen := map[string]bool{}
	out := in[:0:0]
	for _, s := range in {
		if k := s.key(); !seen[k] {
			seen[k] = true
			out = append(out, s)
		}
	}
	return out
}

func (w *walker) list(states []state, l *parse.ListNode, tree *parse.Tree, depth int) []state {
	if l == nil {
		return states
	}
	for _, n := range l.Nodes {
		states = w.node(states, n, tree, depth)
		if len(states) > maxStates {
			w.report(tree, n, fmt.Sprintf("more than %d template paths; checker gave up here", maxStates))
			return states[:1]
		}
	}
	return states
}

func (w *walker) node(states []state, n parse.Node, tree *parse.Tree, depth int) []state {
	switch n := n.(type) {
	case *parse.TextNode:
		for i := range states {
			states[i] = w.text(states[i], n.Text, tree, n)
		}
		return dedup(states)
	case *parse.IfNode:
		return w.branch(states, &n.BranchNode, tree, depth)
	case *parse.WithNode:
		return w.branch(states, &n.BranchNode, tree, depth)
	case *parse.RangeNode:
		var out []state
		for _, s := range states {
			out = append(out, s)                                          // no iteration
			out = append(out, w.list([]state{s}, n.List, tree, depth)...) // one iteration
			if n.ElseList != nil {
				out = append(out, w.list([]state{s}, n.ElseList, tree, depth)...)
			}
		}
		return dedup(out)
	case *parse.TemplateNode:
		sub := w.t.Lookup(n.Name)
		if sub == nil || sub.Tree == nil || depth > 20 {
			return states
		}
		return w.list(states, sub.Tree.Root, sub.Tree, depth+1)
	case *parse.ListNode:
		return w.list(states, n, tree, depth)
	}
	return states // actions, comments, break/continue
}

func (w *walker) branch(states []state, b *parse.BranchNode, tree *parse.Tree, depth int) []state {
	cond := b.Pipe.String()
	var out []state
	for _, s := range states {
		if v, ok := s.assume[cond]; ok {
			if v {
				out = append(out, w.list([]state{s}, b.List, tree, depth)...)
			} else {
				out = append(out, w.list([]state{s}, b.ElseList, tree, depth)...)
			}
			continue
		}
		for _, r := range w.list([]state{s}, b.List, tree, depth) {
			if r.depth != s.depth {
				r = r.with(cond, true)
			}
			out = append(out, r)
		}
		for _, r := range w.list([]state{s}, b.ElseList, tree, depth) {
			if r.depth != s.depth {
				r = r.with(cond, false)
			}
			out = append(out, r)
		}
	}
	return dedup(out)
}

func isNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-'
}

// text advances s over a chunk of literal template text.
func (w *walker) text(s state, txt []byte, tree *parse.Tree, n parse.Node) state {
	for i := 0; i < len(txt); i++ {
		c := txt[i]
		switch s.mode {
		case mData:
			if c != '<' {
				continue
			}
			rest := txt[i+1:]
			switch {
			case len(rest) >= 3 && string(rest[:3]) == "!--":
				s.mode = mComment
				i += 3
			case len(rest) >= 2 && rest[0] == '/' && isNameByte(rest[1]):
				s.mode, s.closing, s.name = mTagName, true, ""
				i++
			case len(rest) >= 1 && isNameByte(rest[0]):
				s.mode, s.closing, s.name = mTagName, false, ""
			}
		case mTagName:
			if isNameByte(c) {
				s.name += string(c)
				continue
			}
			s = w.tagDone(s, tree, n)
			i-- // re-read c in mInTag
		case mInTag:
			switch c {
			case '"':
				s.mode = mDQ
			case '\'':
				s.mode = mSQ
			case '>':
				if s.raw != "" {
					s.mode, s.name, s.raw = mRaw, s.raw, ""
				} else {
					s.mode = mData
				}
			}
		case mDQ:
			if c == '"' {
				s.mode = mInTag
			}
		case mSQ:
			if c == '\'' {
				s.mode = mInTag
			}
		case mComment:
			if c == '-' && i+2 < len(txt) && string(txt[i:i+3]) == "-->" {
				s.mode = mData
				i += 2
			}
		case mRaw:
			end := "</" + s.name
			if c == '<' && len(txt)-i >= len(end) && strings.EqualFold(string(txt[i:i+len(end)]), end) {
				s.mode, s.name = mData, ""
				i-- // the end tag itself is read in mData
			}
		}
	}
	if s.mode == mTagName { // a name cut off by an action ({{…}}): end it here
		s = w.tagDone(s, tree, n)
	}
	return s
}

func (w *walker) tagDone(s state, tree *parse.Tree, n parse.Node) state {
	name := strings.ToLower(s.name)
	switch {
	case name == "form" && s.closing:
		if s.depth > 0 {
			s.depth--
		}
	case name == "form":
		if s.depth > 0 {
			w.report(tree, n, "<form> inside another <form> (the parser drops it; use a standalone form + form=\"id\")")
		}
		s.depth++
	case !s.closing && (name == "script" || name == "style"):
		s.raw = name
	}
	s.mode, s.name = mInTag, ""
	return s
}
