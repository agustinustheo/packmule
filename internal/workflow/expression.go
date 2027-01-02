package workflow

import (
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The step runner puts the real folders in place of these.
const (
	workspaceMark = "__PACKMULE_WORKSPACE__"
	tempMark      = "__PACKMULE_TEMP__"
)

// When a step runs: as long as no step failed, only after one failed, or both.
const (
	never       = ""
	onSuccess   = "success"
	onFailure   = "failure"
	onEachState = "always"
)

// env is what an expression can read.
type env struct {
	matrix  map[string]any
	vars    map[string]string
	envErrs map[string]error
	failed  bool
	dynamic bool     // an earlier step writes GITHUB_ENV
	empty   []string // values that only GitHub knows
}

var (
	exprRe       = regexp.MustCompile(`(?s)\$\{\{(.*?)\}\}`)
	tokenRe      = regexp.MustCompile(`^\s*('(?:[^']|'')*'|==|!=|&&|\|\||[()!]|[\w.-]+)`)
	statusRe     = regexp.MustCompile(`\b(success|failure|always|cancelled)\s*\(`)
	fixedContext = map[string]string{
		"github.event_name": "pull_request",
		"github.workspace":  workspaceMark,
		"runner.temp":       tempMark,
		"runner.os":         "Linux",
	}
)

func (e *env) expandAll(m map[string]string) (map[string]string, map[string]error, error) {
	out := map[string]string{}
	var errs map[string]error
	var firstErr error
	for _, k := range slices.Sorted(maps.Keys(m)) {
		v, err := e.expand(m[k])
		if err != nil {
			if errs == nil {
				errs = map[string]error{}
				firstErr = err
			}
			errs[k] = err
			continue
		}
		out[k] = v
	}
	return out, errs, firstErr
}

// expand replaces each ${{ expression }} in s.
func (e *env) expand(s string) (string, error) {
	var failed error
	out := exprRe.ReplaceAllStringFunc(s, func(m string) string {
		v, err := e.eval(m[3 : len(m)-2])
		if err != nil {
			failed = err
		}
		switch v := v.(type) {
		case nil:
			return ""
		case float64:
			return formatFloat(v)
		}
		return fmt.Sprint(v)
	})
	return out, failed
}

func (e *env) when(cond string) (string, error) {
	if m := exprRe.FindStringSubmatch(cond); m != nil && strings.TrimSpace(cond) == m[0] {
		cond = m[1]
	}
	if strings.TrimSpace(cond) == "" {
		return onSuccess, nil
	}
	anyState := statusRe.MatchString(cond)
	defer func() { e.failed = false }()
	var runs [2]bool
	for i, failed := range []bool{false, true} {
		e.failed = failed
		v, err := e.eval(cond)
		if err != nil {
			return never, err
		}
		runs[i] = truthy(v) && (anyState || !failed)
	}
	return map[[2]bool]string{{true, false}: onSuccess, {false, true}: onFailure, {true, true}: onEachState}[runs], nil
}

func (e *env) eval(src string) (any, error) {
	p := &parser{env: e, src: src, rest: src}
	p.next()
	v := p.or()
	if p.err == nil && p.tok != "" {
		p.fail()
	}
	return v, p.err
}

// parser evaluates while it parses. Nothing has side effects, so it does not
// need to skip the side of && or || that does not count.
type parser struct {
	env            *env
	src, rest, tok string
	err            error
}

func (p *parser) fail() {
	if p.err == nil {
		p.err = fmt.Errorf("packmule run cannot work out ${{ %s }}", strings.TrimSpace(p.src))
	}
}

func (p *parser) next() {
	p.tok = ""
	if m := tokenRe.FindStringSubmatch(p.rest); m != nil {
		p.tok, p.rest = m[1], p.rest[len(m[0]):]
	} else if strings.TrimSpace(p.rest) != "" {
		p.fail()
	}
}

func (p *parser) or() any {
	v := p.and()
	for p.tok == "||" {
		p.next()
		if r := p.and(); !truthy(v) {
			v = r
		}
	}
	return v
}

func (p *parser) and() any {
	v := p.equal()
	for p.tok == "&&" {
		p.next()
		if r := p.equal(); truthy(v) {
			v = r
		}
	}
	return v
}

func (p *parser) equal() any {
	v := p.unary()
	for p.tok == "==" || p.tok == "!=" {
		op := p.tok
		p.next()
		v = same(v, p.unary()) == (op == "==")
	}
	return v
}

func (p *parser) unary() any {
	tok := p.tok
	p.next()
	switch {
	case tok == "!":
		return !truthy(p.unary())
	case tok == "(":
		v := p.or()
		p.expect(")")
		return v
	case strings.HasPrefix(tok, "'"):
		return strings.ReplaceAll(tok[1:len(tok)-1], "''", "'")
	case p.tok == "(":
		p.next()
		p.expect(")")
		switch tok {
		case "always":
			return true
		case "success":
			return !p.env.failed
		case "failure":
			return p.env.failed
		case "cancelled":
			return false
		}
		p.fail()
		return nil
	case tok == "true" || tok == "false":
		return tok == "true"
	case tok == "null":
		return nil
	}
	if n, err := strconv.ParseFloat(tok, 64); err == nil {
		return n
	}
	return p.value(tok)
}

func (p *parser) expect(tok string) {
	if p.tok != tok {
		p.fail()
	}
	p.next()
}

// value reads a context, such as matrix.os.
func (p *parser) value(path string) any {
	if v, ok := fixedContext[path]; ok {
		return v
	}
	parts := strings.Split(path, ".")
	switch context := parts[0]; {
	case context == "secrets" || path == "github.token":
		if p.err == nil {
			p.err = fmt.Errorf("it needs ${{ %s }}, and packmule run has no secrets", path)
		}
		return nil
	case context == "matrix" && len(parts) > 1:
		var v any = p.env.matrix
		for _, k := range parts[1:] {
			m, _ := v.(map[string]any)
			v = m[k]
		}
		switch v := v.(type) {
		case int:
			return float64(v)
		case map[string]any, []any:
			p.fail()
			return nil
		}
		return v
	case context == "env" && len(parts) == 2 && !p.env.dynamic:
		if err := p.env.envErrs[parts[1]]; err != nil {
			if p.err == nil {
				p.err = err
			}
			return nil
		}
		return p.env.vars[parts[1]]
	case len(parts) > 1 && slices.Contains([]string{"github", "inputs", "needs", "vars"}, context):
		if !slices.Contains(p.env.empty, path) {
			p.env.empty = append(p.env.empty, path)
		}
		return nil
	}
	p.fail()
	return nil
}

func truthy(v any) bool { return v != nil && v != false && v != 0.0 && v != "" }

// same compares like GitHub: strings without case, and different types as numbers.
func same(a, b any) bool {
	as, aok := a.(string)
	bs, bok := b.(string)
	if aok && bok {
		return strings.EqualFold(as, bs)
	}
	return number(a) == number(b)
}

func number(v any) float64 {
	switch v := v.(type) {
	case float64:
		return v
	case bool:
		if v {
			return 1
		}
	case string:
		if s := strings.TrimSpace(v); s != "" {
			n, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return math.NaN()
			}
			return n
		}
	}
	return 0
}
