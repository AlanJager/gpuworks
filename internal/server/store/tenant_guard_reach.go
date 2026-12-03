//go:build tenantguard

package store

import (
	"reflect"
	"slices"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The tenant check's walk through a statement (ADR 0094 decision 5): every
// part of it, and every subquery among their arguments however deep, is
// looked through for a tenant-owned or child table that the statement's own
// scope would not cover.

// reachesTenantTable names a join, a subquery or any other part of the
// statement that reaches a tenant-owned table or a tenant child table: none
// of them can be scoped by the outer statement's predicate.
func reachesTenantTable(st *gorm.Statement) string {
	g := guarded()
	r := reacher{g: g, own: []string{st.Table}}
	for _, j := range st.Joins {
		if isTenantTable(st.Table) || g.anyName.MatchString(j.Name) {
			return "a join on " + st.Table + " reaching a tenant-owned table"
		}
		// Joins("User") names an association, not a table.
		if st.Schema != nil {
			if rel, ok := st.Schema.Relationships.Relations[j.Name]; ok && rel.FieldSchema != nil && g.guards(rel.FieldSchema.Table) {
				return "a join of the association " + j.Name + " on " + rel.FieldSchema.Table
			}
		}
		if reason := r.vars(j.Conds); reason != "" {
			return "a join with " + reason
		}
		if j.On != nil {
			if reason := r.exprs(j.On.Exprs); reason != "" {
				return "a join with " + reason
			}
		}
	}
	if reason := r.clauses(st); reason != "" {
		return reason
	}
	return r.exprs(whereExprs(st))
}

func whereExprs(st *gorm.Statement) []clause.Expression {
	if c, ok := st.Clauses["WHERE"]; ok {
		if w, ok := c.Expression.(clause.Where); ok {
			return w.Exprs
		}
	}
	return nil
}

func varsReachTenantTable(vars []any) string {
	return reacher{g: guarded()}.vars(vars)
}

// reacher looks through the parts of a statement for a guarded table: one
// named in SQL text, other than as a qualified column of a table in own (the
// statement's own table, and the parents a child statement joined with
// their tenant), or one a subquery reads, however deep it is nested.
type reacher struct {
	g   *guardTables
	own []string
}

func (r reacher) text(sql string) bool { return r.g.mentions(sql, r.own) }

// exprs names a condition that reaches a guarded table.
func (r reacher) exprs(exprs []clause.Expression) string {
	for _, e := range exprs {
		if reason := r.expr(e); reason != "" {
			return reason
		}
	}
	return ""
}

func (r reacher) expr(e clause.Expression) string {
	switch e := e.(type) {
	case clause.Expr:
		if r.text(e.SQL) {
			return "an expression naming a tenant-owned table: " + e.SQL
		}
		return r.vars(e.Vars)
	case clause.NamedExpr:
		if r.text(e.SQL) {
			return "an expression naming a tenant-owned table: " + e.SQL
		}
		return r.vars(e.Vars)
	case clause.AndConditions:
		return r.exprs(e.Exprs)
	case clause.OrConditions:
		return r.exprs(e.Exprs)
	case clause.NotConditions:
		return r.exprs(e.Exprs)
	}
	if values, ok := comparedValues(e); ok {
		return r.vars(values)
	}
	return ""
}

// vars names an argument among vars that reaches a guarded table: an
// expression whose SQL names one, or a subquery that reads one, or any part
// of which does, all the way down.
func (r reacher) vars(vars []any) string {
	for _, v := range vars {
		switch x := v.(type) {
		case clause.Expression:
			// An expression argument is written into the SQL as it is.
			if reason := r.expr(x); reason != "" {
				return reason
			}
			continue
		case gorm.Valuer:
			return "an argument that writes SQL of its own the check does not read"
		}
		sub, ok := v.(*gorm.DB)
		if !ok || sub == nil || sub.Statement == nil {
			continue
		}
		st := sub.Statement
		if st.SQL.Len() > 0 {
			if r.g.anyName.MatchString(st.SQL.String()) {
				return "a raw subquery on a tenant-owned table: " + st.SQL.String()
			}
			continue
		}
		table := subqueryTable(sub)
		if r.g.guards(table) {
			return "a subquery on " + table
		}
		if _, reason := statementTable(st); reason != "" {
			return "a subquery with " + reason
		}
		if reason := reachesTenantTable(st); reason != "" {
			return "a subquery with " + reason
		}
	}
	return ""
}

// clauses names a part of st other than its table, joins and WHERE that
// reaches a guarded table: the selected columns, a FROM clause, GROUP BY
// and HAVING, and ORDER BY.
func (r reacher) clauses(st *gorm.Statement) string {
	for _, col := range st.Selects {
		if r.text(col) {
			return "a selected column naming a tenant-owned table: " + col
		}
	}
	for name, c := range st.Clauses {
		var reason string
		switch x := c.Expression.(type) {
		case clause.Select:
			for _, col := range x.Columns {
				if r.column(col) {
					return "a selected column naming a tenant-owned table: " + col.Name
				}
			}
			if x.Expression != nil {
				reason = r.expr(x.Expression)
			}
		case clause.From:
			for _, t := range x.Tables {
				if r.g.guards(t.Name) || (t.Raw && r.text(t.Name)) {
					return "a FROM clause naming " + t.Name
				}
			}
			for _, j := range x.Joins {
				if r.g.guards(j.Table.Name) || (j.Table.Raw && r.text(j.Table.Name)) {
					return "a FROM clause joining " + j.Table.Name
				}
				if reason = r.exprs(j.ON.Exprs); reason == "" && j.Expression != nil {
					reason = r.expr(j.Expression)
				}
				if reason != "" {
					break
				}
			}
		case clause.GroupBy:
			for _, col := range x.Columns {
				if r.column(col) {
					return "GROUP BY naming a tenant-owned table: " + col.Name
				}
			}
			reason = r.exprs(x.Having)
		case clause.OrderBy:
			for _, col := range x.Columns {
				if r.column(col.Column) {
					return "ORDER BY naming a tenant-owned table: " + col.Column.Name
				}
			}
			if x.Expression != nil {
				reason = r.expr(x.Expression)
			}
		default:
			// Select with arguments keeps its clause.Expr as the SELECT
			// clause's expression.
			if name == "SELECT" {
				reason = r.expr(c.Expression)
			}
		}
		if reason != "" {
			return name + " " + reason
		}
	}
	return ""
}

// column reports whether a column names a guarded table: by its table, or,
// when it is raw SQL, in its text.
func (r reacher) column(col clause.Column) bool {
	if col.Table != "" && col.Table != clause.CurrentTable && r.g.guards(col.Table) && !slices.Contains(r.own, col.Table) {
		return true
	}
	return col.Raw && r.text(col.Name)
}

// subqueryTable is the table a subquery reads, parsing its model when GORM
// has not yet.
func subqueryTable(sub *gorm.DB) string {
	table := sub.Statement.Table
	if table == "" && sub.Statement.Model != nil {
		if err := sub.Statement.Parse(sub.Statement.Model); err == nil {
			table = sub.Statement.Table
		}
	}
	return table
}

// writtenValues is what an insert or update writes that GORM puts into the
// SQL as it is rather than binding: every value of a map row or of the map
// an update sets, of a SET or VALUES clause, and of the assignments an
// upsert makes on conflict. A value that is an expression or a subquery
// among them is read like a condition's argument (reacher.vars); a struct
// row's fields are typed columns and write none.
func writtenValues(st *gorm.Statement, update bool) []any {
	var out []any
	addMap := func(rv reflect.Value) {
		rv = reflect.Indirect(rv)
		if rv.Kind() != reflect.Map {
			return
		}
		for it := rv.MapRange(); it.Next(); {
			out = append(out, it.Value().Interface())
		}
	}
	if update {
		addMap(reflect.ValueOf(st.Dest))
	} else {
		for _, row := range createdRows(st) {
			addMap(row)
		}
	}
	for _, c := range st.Clauses {
		switch x := c.Expression.(type) {
		case clause.Set:
			for _, a := range x {
				out = append(out, a.Value)
			}
		case clause.Values:
			for _, row := range x.Values {
				out = append(out, row...)
			}
		case clause.OnConflict:
			for _, a := range x.DoUpdates {
				out = append(out, a.Value)
			}
			out = append(out, exprValues(x.Where.Exprs)...)
			out = append(out, exprValues(x.TargetWhere.Exprs)...)
		}
	}
	return out
}

// exprValues wraps conditions as values for reacher.vars.
func exprValues(exprs []clause.Expression) []any {
	out := make([]any, len(exprs))
	for i, e := range exprs {
		out[i] = e
	}
	return out
}

// writtenValuesReach names a value an insert or update writes that reaches
// a guarded table other than as a column of the statement's own table.
func writtenValuesReach(st *gorm.Statement, table string, update bool) string {
	if reason := (reacher{g: guarded(), own: []string{table}}).vars(writtenValues(st, update)); reason != "" {
		return "a written value with " + reason
	}
	return ""
}

// sqliteModifiers are the modifiers an INSERT or UPDATE clause may carry:
// SQLite's conflict resolutions, written as GORM writes them.
var sqliteModifiers = map[string]bool{"": true, "OR ABORT": true, "OR FAIL": true, "OR IGNORE": true, "OR ROLLBACK": true, "OR REPLACE": true}

// writeClauseReach names an INSERT, UPDATE or DELETE clause that takes a
// statement away from table: one that names another table to write (GORM
// writes the clause's table, not the statement's), a modifier that is not
// a conflict resolution (DELETE's modifier is written into the SQL as it
// is), or OR REPLACE on a guarded table, which deletes the conflicting row
// whatever tenant it is in and inserts the new one in its place.
func writeClauseReach(st *gorm.Statement, table string) string {
	g := guarded()
	for _, name := range []string{"INSERT", "UPDATE", "DELETE"} {
		c, ok := st.Clauses[name]
		if !ok || c.Expression == nil {
			continue
		}
		var target clause.Table
		var modifier string
		switch x := c.Expression.(type) {
		case clause.Insert:
			target, modifier = x.Table, x.Modifier
		case clause.Update:
			target, modifier = x.Table, x.Modifier
		case clause.Delete:
			if x.Modifier != "" {
				return "a DELETE clause with the modifier " + x.Modifier
			}
			continue
		default:
			return "a " + name + " clause the check cannot read"
		}
		modifier = strings.ToUpper(strings.Join(strings.Fields(modifier), " "))
		if !sqliteModifiers[modifier] {
			return "an " + name + " clause with the modifier " + modifier
		}
		into := table
		if target.Name != "" {
			into = strings.Trim(target.Name, "`\"[]")
			if into != table && (target.Raw || g.anyName.MatchString(target.Name)) {
				return "an " + name + " clause writing " + target.Name + " from a statement on " + table
			}
		}
		if modifier == "OR REPLACE" && g.guards(into) {
			return name + " OR REPLACE on " + into + ", which replaces a conflicting row of any tenant"
		}
	}
	return ""
}
