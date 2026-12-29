package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"cel.dev/cel-go/cel"
)

const (
	templateOpen  = "${{"
	templateClose = "}}"
)

// Template is a text with ${{ expressions }}.
type Template struct {
	parts  []templatePart
	single bool // the whole text is one expression, so its type is kept
}

type templatePart struct {
	text string
	expr *Expr // nil for plain text
}

// CompileTemplate compiles every ${{ }} in src. The error joins one *ExprError
// per mistake.
func (e *Env) CompileTemplate(src string) (*Template, error) {
	t := &Template{}
	rest, line := src, 0
	var errs []error
	for {
		before, after, found := strings.Cut(rest, templateOpen)
		if before != "" || !found {
			t.parts = append(t.parts, templatePart{text: before})
		}
		if !found {
			break
		}
		line += strings.Count(before, "\n")
		end := templateEnd(after)
		if end < 0 {
			errs = append(errs, &ExprError{line, "unclosed " + templateOpen})
			break
		}
		x, err := e.Compile(after[:end])
		if err != nil {
			xe := err.(*ExprError)
			errs = append(errs, &ExprError{line + xe.Line, xe.Message})
		} else {
			x.line = line
			t.parts = append(t.parts, templatePart{expr: x})
		}
		line += strings.Count(after[:end], "\n")
		rest = after[end+len(templateClose):]
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	var exprs int
	t.single = true
	for _, p := range t.parts {
		if p.expr != nil {
			exprs++
		} else if strings.TrimSpace(p.text) != "" {
			t.single = false
		}
	}
	t.single = t.single && exprs == 1
	return t, nil
}

// templateEnd finds the closing }} outside of strings and brackets, or -1.
func templateEnd(s string) int {
	depth := 0
	for i := 0; i < len(s); {
		if end := skipString(s, i); end > i {
			i = end
			continue
		}
		switch {
		case s[i] == '{':
			depth++
		case s[i] == '}' && depth > 0:
			depth--
		case strings.HasPrefix(s[i:], templateClose):
			return i
		}
		i++
	}
	return -1
}

// isSingleExpr reports whether src is nothing but one ${{ }}.
func isSingleExpr(src string) bool {
	inner, ok := strings.CutPrefix(strings.TrimSpace(src), templateOpen)
	return ok && templateEnd(inner) == len(inner)-len(templateClose)
}

// Exprs returns the expressions in order.
func (t *Template) Exprs() []*Expr {
	var xs []*Expr
	for _, p := range t.parts {
		if p.expr != nil {
			xs = append(xs, p.expr)
		}
	}
	return xs
}

// Type is string, or the type of the expression if the text is only that.
func (t *Template) Type() *cel.Type {
	if t.single {
		return t.Exprs()[0].Type()
	}
	return cel.StringType
}

// Eval returns the text, or the plain value if the text is one expression.
func (t *Template) Eval(vars map[string]any) (any, error) {
	if t.single {
		return t.Exprs()[0].Eval(vars)
	}
	var b strings.Builder
	for _, p := range t.parts {
		if p.expr == nil {
			b.WriteString(p.text)
			continue
		}
		v, err := p.expr.Eval(vars)
		if err != nil {
			return nil, err
		}
		s, err := render(v)
		if err != nil {
			return nil, err
		}
		b.WriteString(s)
	}
	return b.String(), nil
}

// render turns a value into text: null is empty, lists and mappings are JSON.
func render(v any) (string, error) {
	switch x := v.(type) {
	case nil:
		return "", nil
	case string:
		return x, nil
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", fmt.Errorf("render value: %w", err)
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}
