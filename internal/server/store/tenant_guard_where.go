//go:build tenantguard

package store

import (
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// Whether a WHERE condition stays inside the AND that joins it to the
// tenant or parent predicate once GORM writes it (ADR 0094 decision 5).
// GORM writes a condition's text as it is, wrapping it in parentheses only
// in some cases (orOutsideParentheses), and writes an argument that is an
// expression or a raw subquery into the text in place of its placeholder,
// with no parentheses of its own. So a condition stays inside its AND only
// when neither its text nor any argument it writes inline puts an OR at the
// top, none of them closes a parenthesis it did not open
// (`1 = 1) OR (1 = 1` written inside the wrapping GORM adds), and none
// comments out what follows.

// escapes reports whether e, written as one of n conditions that GORM ANDs
// at one level, could stand beside them under an OR.
func escapes(e clause.Expression, n int) bool {
	switch x := e.(type) {
	case clause.OrConditions:
		return true
	case clause.AndConditions:
		if len(x.Exprs) == 1 {
			return escapes(x.Exprs[0], n)
		}
		return !contained(x.Exprs)
	case clause.NotConditions:
		// NOT wraps a single condition in parentheses only when its text
		// holds a spaced AND or OR, whatever stands beside it.
		if len(x.Exprs) == 1 {
			return escapes(x.Exprs[0], 2)
		}
		return !contained(x.Exprs)
	}
	if sql, vars, ok := exprText(e); ok {
		return !selfContained(sql) || orOutsideParentheses(sql, n) || inlinesEscape(vars)
	}
	values, known := comparedValues(e)
	return !known || inlinesEscape(values)
}

// contained reports whether conditions GORM writes inside one pair of
// parentheses stay inside them: none closes a parenthesis it did not open.
func contained(exprs []clause.Expression) bool {
	for _, e := range exprs {
		switch x := e.(type) {
		case clause.AndConditions:
			if !contained(x.Exprs) {
				return false
			}
		case clause.OrConditions:
			if !contained(x.Exprs) {
				return false
			}
		case clause.NotConditions:
			if !contained(x.Exprs) {
				return false
			}
		default:
			if sql, vars, ok := exprText(e); ok {
				if !selfContained(sql) || !inlinesContained(vars) {
					return false
				}
				continue
			}
			values, known := comparedValues(e)
			if !known || !inlinesContained(values) {
				return false
			}
		}
	}
	return true
}

// exprText is the SQL text and arguments of a condition given as text,
// positional (clause.Expr) or named (clause.NamedExpr); ok is false for any
// other value.
func exprText(v any) (sql string, vars []any, ok bool) {
	switch x := v.(type) {
	case clause.Expr:
		return x.SQL, x.Vars, true
	case clause.NamedExpr:
		return x.SQL, x.Vars, true
	}
	return "", nil, false
}

// comparedValues is the values of a comparison GORM builds from a struct or
// map condition, or of one given as a clause; known is false for any other
// expression, whose SQL the check does not read.
func comparedValues(e clause.Expression) (values []any, known bool) {
	switch x := e.(type) {
	case clause.Eq:
		return []any{x.Value}, true
	case clause.Neq:
		return []any{x.Value}, true
	case clause.Gt:
		return []any{x.Value}, true
	case clause.Gte:
		return []any{x.Value}, true
	case clause.Lt:
		return []any{x.Value}, true
	case clause.Lte:
		return []any{x.Value}, true
	case clause.Like:
		return []any{x.Value}, true
	case clause.IN:
		return x.Values, true
	}
	return nil, false
}

// inlinesEscape reports whether an argument writes SQL inline that puts an
// OR at the top of the condition around it or closes a parenthesis.
func inlinesEscape(vars []any) bool {
	for _, v := range vars {
		sql, args, inline, known := inlineSQL(v)
		switch {
		case !known:
			return true
		case !inline:
			continue
		case !selfContained(sql) || orWord.MatchString(topLevel(maskWords(sql))) || inlinesEscape(args):
			return true
		}
	}
	return false
}

// inlinesContained reports whether every argument's inline SQL closes no
// parenthesis it did not open, for a condition that GORM wraps.
func inlinesContained(vars []any) bool {
	for _, v := range vars {
		sql, args, inline, known := inlineSQL(v)
		switch {
		case !known:
			return false
		case !inline:
			continue
		case !selfContained(sql) || !inlinesContained(args):
			return false
		}
	}
	return true
}

// inlineSQL is the SQL GORM writes for an argument in place of its
// placeholder: an expression's, a raw subquery's, and a built subquery's as
// GORM builds it (its own arguments are bound, and an OR in it stands
// inside the parentheses the text around it must write). inline is false
// for a value GORM binds; known is false for an argument that writes SQL the
// check does not read (a gorm.Valuer, a clause other than a comparison).
func inlineSQL(v any) (sql string, args []any, inline, known bool) {
	if sql, vars, ok := exprText(v); ok {
		return sql, vars, true, true
	}
	switch x := v.(type) {
	case *gorm.DB:
		if x == nil || x.Statement == nil {
			return "", nil, false, true
		}
		if x.Statement.SQL.Len() > 0 {
			return x.Statement.SQL.String(), x.Statement.Vars, true, true
		}
		built := x.Session(&gorm.Session{DryRun: true, Logger: logger.Discard}).Set(tenantGuardSkip, true).
			Find(&[]map[string]any{})
		if built.Error != nil {
			return "", nil, true, false
		}
		// The text around a subquery writes its parentheses, or the
		// statement does not parse: an OR inside it stays there, and only a
		// parenthesis it closes early, or a literal it leaves open, gets out.
		if sql = built.Statement.SQL.String(); selfContained(sql) {
			sql = "(" + sql + ")"
		}
		return sql, nil, true, true
	case gorm.Valuer:
		return "", nil, true, false
	case clause.Expression:
		values, isComparison := comparedValues(x)
		if !isComparison {
			return "", nil, true, false
		}
		return "", values, true, true
	}
	return "", nil, false, true
}

// selfContained reports whether sql closes every literal and quoted name it
// opens and, outside them, holds no comment and no `;` (either would cut off
// the SQL GORM writes after it, the tenant predicate included), never closes
// a parenthesis it did not open and closes every one it opens.
func selfContained(sql string) bool {
	masked, closed := maskSQLClosed(sql, false)
	if !closed || strings.Contains(masked, ";") || sqlComment.MatchString(masked) {
		return false
	}
	depth := 0
	for _, c := range []byte(masked) {
		switch c {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return false
			}
			depth--
		}
	}
	return depth == 0
}
