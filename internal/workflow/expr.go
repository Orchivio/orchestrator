package workflow

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"cel.dev/cel-go/cel"
	celast "cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/operators"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
)

// costLimit bounds the work of one expression; far above any sensible
// condition, low enough to stop nested loops over large lists.
const costLimit = 1_000_000

const coalesce = "??"

// Objects maps object type names to their fields.
type Objects map[string]map[string]*cel.Type

// Env compiles expressions that may use a fixed set of variables.
type Env struct {
	cel  *cel.Env
	vars []string
}

// typeProvider adds Objects to the CEL types. Without IsSet and GetFrom in the
// field types, CEL reads the values as plain maps.
type typeProvider struct {
	types.Provider
	objs Objects
}

func (p typeProvider) FindStructType(name string) (*types.Type, bool) {
	if _, ok := p.objs[name]; ok {
		return types.NewTypeTypeWithParam(types.NewObjectType(name)), true
	}
	return p.Provider.FindStructType(name)
}

func (p typeProvider) FindStructFieldNames(name string) ([]string, bool) {
	if f, ok := p.objs[name]; ok {
		return sortedKeys(f), true
	}
	return p.Provider.FindStructFieldNames(name)
}

func (p typeProvider) FindStructFieldType(name, field string) (*types.FieldType, bool) {
	if f, ok := p.objs[name]; ok {
		t, ok := f[field]
		return &types.FieldType{Type: t}, ok
	}
	return p.Provider.FindStructFieldType(name, field)
}

// NewEnv declares the variables; object types must be in objs.
func NewEnv(vars map[string]*cel.Type, objs Objects) (*Env, error) {
	reg, err := types.NewRegistry()
	if err != nil {
		return nil, fmt.Errorf("expression types: %w", err)
	}
	opts := []cel.EnvOption{cel.CustomTypeProvider(typeProvider{reg, objs}), cel.CustomTypeAdapter(reg)}
	names := sortedKeys(vars)
	for _, name := range names {
		opts = append(opts, cel.Variable(name, vars[name]))
	}
	env, err := cel.NewEnv(opts...)
	if err != nil {
		return nil, fmt.Errorf("expression environment: %w", err)
	}
	return &Env{cel: env, vars: names}, nil
}

// ExprError is a mistake in an expression; Line counts from 0 within the
// compiled text.
type ExprError struct {
	Line    int
	Message string
}

func (e *ExprError) Error() string { return e.Message }

// Expr is a compiled expression: CEL parts separated by ??.
type Expr struct {
	src   string
	vars  []string
	parts []exprPart
}

type exprPart struct {
	ast  *cel.Ast
	prog cel.Program
}

// Compile parses and type-checks src. The error is always an *ExprError.
func (e *Env) Compile(src string) (*Expr, error) {
	x := &Expr{src: strings.TrimSpace(src), vars: e.vars}
	pieces, err := splitCoalesce(src)
	if err != nil {
		return nil, err
	}
	offset := 0
	for _, piece := range pieces {
		line := strings.Count(src[:offset], "\n")
		offset += len(piece) + len(coalesce)
		if strings.TrimSpace(piece) == "" {
			return nil, &ExprError{line, "empty expression"}
		}
		ast, iss := e.cel.Compile(piece)
		if iss.Err() != nil {
			first := iss.Errors()[0]
			return nil, &ExprError{line + max(first.Location.Line()-1, 0), first.Message}
		}
		prog, err := e.cel.Program(ast, cel.CostLimit(costLimit))
		if err != nil {
			return nil, &ExprError{line, err.Error()}
		}
		x.parts = append(x.parts, exprPart{ast, prog})
	}
	return x, nil
}

func splitCoalesce(src string) ([]string, error) {
	var pieces []string
	start, depth := 0, 0
	for i := 0; i < len(src); {
		if end := skipString(src, i); end > i {
			i = end
			continue
		}
		switch {
		case strings.IndexByte("([{", src[i]) >= 0:
			depth++
		case strings.IndexByte(")]}", src[i]) >= 0:
			depth--
		case strings.HasPrefix(src[i:], coalesce):
			if depth > 0 {
				return nil, &ExprError{strings.Count(src[:i], "\n"), "?? is not supported inside brackets"}
			}
			pieces = append(pieces, src[start:i])
			i += len(coalesce)
			start = i
			continue
		}
		i++
	}
	return append(pieces, src[start:]), nil
}

// skipString returns the end of the string literal starting at i, i itself if
// there is none, and len(src) for an unterminated one.
func skipString(src string, i int) int {
	q := src[i]
	if q != '"' && q != '\'' {
		return i
	}
	raw := i > 0 && (src[i-1] == 'r' || src[i-1] == 'R')
	quote := src[i : i+1]
	if triple := strings.Repeat(quote, 3); strings.HasPrefix(src[i:], triple) {
		quote = triple
	}
	for j := i + len(quote); j < len(src); j++ {
		if src[j] == '\\' && !raw {
			j++
		} else if strings.HasPrefix(src[j:], quote) {
			return j + len(quote)
		}
	}
	return len(src)
}

func (x *Expr) String() string { return x.src }

// Type is the common type of all parts, or dyn if they differ.
func (x *Expr) Type() *cel.Type {
	t := x.parts[0].ast.OutputType()
	for _, p := range x.parts[1:] {
		if !p.ast.OutputType().IsExactType(t) {
			return cel.DynType
		}
	}
	return t
}

// Eval returns plain Go values. Declared variables missing in vars are null.
func (x *Expr) Eval(vars map[string]any) (any, error) {
	in := maps.Clone(vars)
	if in == nil {
		in = map[string]any{}
	}
	for _, name := range x.vars {
		if _, ok := in[name]; !ok {
			in[name] = nil
		}
	}
	var err error
	for _, p := range x.parts {
		var v ref.Val
		if v, _, err = p.prog.Eval(in); err == nil {
			return toNative(v), nil
		}
		if !isMissing(err) {
			break
		}
		if path := p.missingPath(in); path != "" {
			err = fmt.Errorf("missing value %s", path)
		}
	}
	return nil, fmt.Errorf("%s: %w", x.src, err)
}

func isMissing(err error) bool {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if strings.HasPrefix(e.Error(), "no such key") {
			return true
		}
	}
	return false
}

// missingPath finds the first field path that has no value, "" if unclear.
func (p exprPart) missingPath(vars map[string]any) string {
	found := ""
	p.visit(func(e celast.Expr) {
		root, fields := selectPath(e)
		if root == "" || len(fields) == 0 {
			return
		}
		v := vars[root]
		for _, f := range fields {
			m, ok := v.(map[string]any)
			if v, ok = m[f]; !ok {
				if path := root + "." + strings.Join(fields, "."); strings.HasPrefix(path, found) {
					found = path // the longest path that contains the gap
				}
				return
			}
		}
	})
	return found
}

func (p exprPart) visit(f func(celast.Expr)) {
	celast.PostOrderVisit(p.ast.NativeRep().Expr(), celast.NewExprVisitor(f))
}

// selectPath splits a.b.c into its variable and fields.
func selectPath(e celast.Expr) (string, []string) {
	var fields []string
	for e.Kind() == celast.SelectKind {
		fields = append(fields, e.AsSelect().FieldName())
		e = e.AsSelect().Operand()
	}
	if e.Kind() != celast.IdentKind {
		return "", nil
	}
	slices.Reverse(fields)
	return e.AsIdent(), fields
}

// Uses reports whether the expression reads the variable.
func (x *Expr) Uses(name string) bool {
	used := false
	for _, p := range x.parts {
		p.visit(func(e celast.Expr) {
			used = used || e.Kind() == celast.IdentKind && e.AsIdent() == name
		})
	}
	return used
}

// StageRefs lists the stages read via stages.<name>; the value is true if a
// ?? covers every use, so the stage may be missing.
func (x *Expr) StageRefs() map[string]bool {
	refs := map[string]bool{}
	for i, p := range x.parts {
		covered := i < len(x.parts)-1
		p.visit(func(e celast.Expr) {
			if root, fields := selectPath(e); root == "stages" && len(fields) == 1 {
				before, seen := refs[fields[0]]
				refs[fields[0]] = covered && (before || !seen)
			}
		})
	}
	return refs
}

// GuardsTicket reports whether the expression can only be true with a ticket.
func (x *Expr) GuardsTicket() bool {
	return len(x.parts) == 1 && guardsTicket(x.parts[0].ast.NativeRep().Expr())
}

func guardsTicket(e celast.Expr) bool {
	if e.Kind() != celast.CallKind {
		return false
	}
	args := e.AsCall().Args()
	switch e.AsCall().FunctionName() {
	case operators.LogicalAnd:
		return slices.ContainsFunc(args, guardsTicket)
	case operators.NotEquals:
		isTicket := func(e celast.Expr) bool { return e.Kind() == celast.IdentKind && e.AsIdent() == "ticket" }
		isNull := func(e celast.Expr) bool { return e.Kind() == celast.LiteralKind && e.AsLiteral() == types.NullValue }
		return isTicket(args[0]) && isNull(args[1]) || isNull(args[0]) && isTicket(args[1])
	}
	return false
}

func toNative(v ref.Val) any {
	switch x := v.(type) {
	case types.Null:
		return nil
	case types.String, types.Int, types.Double, types.Bool:
		return x.Value()
	case traits.Mapper:
		m := map[string]any{}
		for it := x.Iterator(); it.HasNext() == types.True; {
			k := it.Next()
			m[fmt.Sprint(k.Value())] = toNative(x.Get(k))
		}
		return m
	case traits.Lister:
		list := []any{}
		for it := x.Iterator(); it.HasNext() == types.True; {
			list = append(list, toNative(it.Next()))
		}
		return list
	}
	return fmt.Sprint(v.Value())
}
