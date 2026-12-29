package workflow

import (
	"slices"

	celast "cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/operators"
	"cel.dev/cel-go/common/types"
)

// A run started by cron or from a pull request may have no ticket. These
// functions find out whether an expression copes with ticket being null.

// GuardsTicket reports whether the expression can only be true with a ticket.
func (x *Expr) GuardsTicket() bool {
	return len(x.parts) == 1 && trueNeedsTicket(x.parts[0].ast.NativeRep().Expr())
}

// CatchesNoTicket reports whether the expression is always true without a
// ticket, so that whatever follows its being false has one.
func (x *Expr) CatchesNoTicket() bool {
	return len(x.parts) == 1 && falseNeedsTicket(x.parts[0].ast.NativeRep().Expr())
}

// NeedsTicket reports whether the expression fails without a ticket.
func (x *Expr) NeedsTicket() bool {
	// Every part but the last is covered by ??.
	return needsTicket(x.parts[len(x.parts)-1].ast.NativeRep().Expr())
}

func trueNeedsTicket(e celast.Expr) bool {
	return isTicketCheck(e, operators.NotEquals) || anyArg(e, operators.LogicalAnd, trueNeedsTicket) ||
		anyArg(e, operators.LogicalNot, falseNeedsTicket)
}

func falseNeedsTicket(e celast.Expr) bool {
	return isTicketCheck(e, operators.Equals) || anyArg(e, operators.LogicalOr, falseNeedsTicket) ||
		anyArg(e, operators.LogicalNot, trueNeedsTicket)
}

func anyArg(e celast.Expr, op string, f func(celast.Expr) bool) bool {
	return isCall(e, op) && slices.ContainsFunc(e.AsCall().Args(), f)
}

func isCall(e celast.Expr, op string) bool {
	return e.Kind() == celast.CallKind && e.AsCall().FunctionName() == op
}

// isTicketCheck matches "ticket op null" in either order.
func isTicketCheck(e celast.Expr, op string) bool {
	if !isCall(e, op) {
		return false
	}
	isTicket := func(e celast.Expr) bool { return e.Kind() == celast.IdentKind && e.AsIdent() == "ticket" }
	isNull := func(e celast.Expr) bool { return e.Kind() == celast.LiteralKind && e.AsLiteral() == types.NullValue }
	a, b := e.AsCall().Args()[0], e.AsCall().Args()[1]
	return isTicket(a) && isNull(b) || isNull(a) && isTicket(b)
}

func needsTicket(e celast.Expr) bool {
	switch e.Kind() {
	case celast.SelectKind:
		if root, _ := selectPath(e); root != "" {
			return root == "ticket"
		}
		return needsTicket(e.AsSelect().Operand())
	case celast.ListKind:
		return slices.ContainsFunc(e.AsList().Elements(), needsTicket)
	case celast.MapKind:
		return slices.ContainsFunc(e.AsMap().Entries(), func(entry celast.EntryExpr) bool {
			return needsTicket(entry.AsMapEntry().Key()) || needsTicket(entry.AsMapEntry().Value())
		})
	case celast.ComprehensionKind:
		c := e.AsComprehension()
		return slices.ContainsFunc([]celast.Expr{c.IterRange(), c.AccuInit(), c.LoopCondition(), c.LoopStep(), c.Result()}, needsTicket)
	case celast.CallKind:
		return callNeedsTicket(e)
	}
	return false
}

func callNeedsTicket(e celast.Expr) bool {
	args := e.AsCall().Args()
	if trueNeedsTicket(e) || falseNeedsTicket(e) {
		return false // && and || stop at the null check
	}
	if e.AsCall().FunctionName() == operators.Conditional {
		cond := args[0]
		return needsTicket(cond) ||
			!trueNeedsTicket(cond) && needsTicket(args[2]) && !falseNeedsTicket(cond) ||
			!trueNeedsTicket(cond) && needsTicket(args[1])
	}
	return e.AsCall().IsMemberFunction() && needsTicket(e.AsCall().Target()) || slices.ContainsFunc(args, needsTicket)
}
