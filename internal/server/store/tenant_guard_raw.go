//go:build tenantguard

package store

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"gorm.io/gorm"
)

// Raw SQL on tenant child tables (ADR 0099 decision 2). The check cannot
// read arbitrary SQL, so a handle method that needs it binds, with
// markParentIDs, the one condition it filters the child by and the parent
// ids that condition may take. The check then accepts the SQL only when:
//
//   - it is not an insert into a child, and has no comment;
//   - every place the SQL names the child is a table reference after FROM,
//     JOIN or UPDATE, or a column qualified by the child's name;
//   - every such reference has, in the WHERE of the same query level, at
//     its top and joined by AND only (no OR beside it), the bound condition
//     exactly as bound: a negation, a comparison other than = or IN, or the
//     key under an OR is another condition and does not count;
//   - the arguments at that condition's placeholders are among the bound
//     ids, and every bound id is a parent of the handle's tenant.
//
// So `deployment_id = ? OR deployment_id = ?`, `deployment_id = ? OR 1 = 1`
// and `deployment_id <> ?` are refused, whatever ids are bound.

var (
	rawComment       = regexp.MustCompile(`--|/\*`)
	rawSpaces        = regexp.MustCompile(`\s+`)
	rawPlaceholders  = regexp.MustCompile(`\(\s*\?(?:\s*,\s*\?)*\s*\)`)
	rawClauseEnd     = regexp.MustCompile(`\b(group\s+by|order\s+by|limit|having|window|union|except|intersect|returning)\b`)
	rawWhere         = regexp.MustCompile(`\bwhere\b`)
	rawAnd           = regexp.MustCompile(`\band\b`)
	rawOr            = regexp.MustCompile(`\bor\b`)
	rawConditionForm = regexp.MustCompile(`^(?:[a-z0-9_]+\.)?([a-z0-9_]+) (?:=|in) \?$`)
)

// maskSQL lowercases sql and blanks the text inside its string literals,
// keeping every position, so the scans below see neither a parenthesis, a
// keyword nor a placeholder written inside a literal.
func maskSQL(sql string) string {
	b := []byte(strings.ToLower(sql))
	in := false
	for i, c := range b {
		switch {
		case c == '\'':
			in = !in
		case in:
			b[i] = ' '
		}
	}
	return string(b)
}

// normalizeCondition writes a condition as a binding is compared: no
// quotes, single spaces, lowercase, and an expanded IN list `(?,?)` as `?`.
func normalizeCondition(c string) string {
	c = strings.NewReplacer("`", "", `"`, "").Replace(strings.ToLower(c))
	c = rawPlaceholders.ReplaceAllString(c, "?")
	return strings.TrimSpace(rawSpaces.ReplaceAllString(c, " "))
}

// tableRefs finds the places masked names the child as a table after FROM,
// JOIN or UPDATE, as the offsets just past the name.
func (g *guardTables) tableRefs(masked, table string) []int {
	var out []int
	for _, m := range g.childRef[table].FindAllStringSubmatchIndex(masked, -1) {
		out = append(out, m[3])
	}
	return out
}

// bareNames counts the places masked names the child other than in a
// column qualified by its name.
func (g *guardTables) bareNames(masked, table string) int {
	return len(g.childBare[table].FindAllStringIndex(g.qualified[table].ReplaceAllString(masked, "$1"), -1))
}

// levelEnd is the offset where the query level that contains from ends:
// the parenthesis that closes it, or the end of the SQL.
func levelEnd(masked string, from int) int {
	depth := 0
	for i := from; i < len(masked); i++ {
		switch masked[i] {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return len(masked)
}

// topLevel blanks every parenthesised part of s, keeping positions, so a
// scan sees only what is at its own level.
func topLevel(s string) string {
	b := []byte(s)
	depth := 0
	for i, c := range b {
		switch {
		case c == '(':
			depth++
			b[i] = ' '
		case c == ')':
			depth--
			b[i] = ' '
		case depth > 0:
			b[i] = ' '
		}
	}
	return string(b)
}

// whereConditions is the WHERE of the query level of the table reference
// ending at ref: its conditions ANDed at the top, each as offsets into
// masked. ok is false when there is no WHERE, or an OR stands at its top.
func whereConditions(masked string, ref int) (conds [][2]int, ok bool) {
	end := levelEnd(masked, ref)
	flat := topLevel(masked[ref:end])
	w := rawWhere.FindStringIndex(flat)
	if w == nil {
		return nil, false
	}
	start := w[1]
	if e := rawClauseEnd.FindStringIndex(flat[start:]); e != nil {
		end = ref + start + e[0]
	}
	body := flat[start : end-ref]
	if rawOr.MatchString(body) {
		return nil, false
	}
	at := 0
	for _, a := range rawAnd.FindAllStringIndex(body, -1) {
		conds = append(conds, [2]int{ref + start + at, ref + start + a[0]})
		at = a[1]
	}
	return append(conds, [2]int{ref + start + at, end}), true
}

// placeholdersBefore counts the placeholders in masked before offset.
func placeholdersBefore(masked string, offset int) int {
	return strings.Count(masked[:offset], "?")
}

func checkChildRaw(tx *gorm.DB, sql string, children []tenantChildTable) {
	want, ok := handleTenant(tx)
	if !ok {
		refuseStatement(tx, "raw SQL on a tenant child table outside a tenant handle: "+sql)
		return
	}
	if reason := childRawReason(tx, sql, children, want); reason != "" {
		refuseStatement(tx, reason)
	}
}

func childRawReason(tx *gorm.DB, sql string, children []tenantChildTable, want TenantID) string {
	if rawComment.MatchString(sql) {
		return "raw SQL on a tenant child table with a comment: " + sql
	}
	var bound []parentBinding
	if v, ok := tx.Get(tenantGuardParents); ok {
		bound, _ = v.([]parentBinding)
	}
	masked := maskSQL(sql)
	vars := tx.Statement.Vars
	g := guarded()
	for _, child := range children {
		if g.childInsert[child.table].MatchString(masked) {
			return "a raw insert into " + child.table + ": " + sql
		}
		refs := g.tableRefs(masked, child.table)
		if g.bareNames(masked, child.table) != len(refs) {
			return fmt.Sprintf("raw SQL naming %s other than after FROM, JOIN or UPDATE: %s", child.table, sql)
		}
		var mine []parentBinding
		for _, b := range bound {
			if b.table == child.table {
				mine = append(mine, b)
			}
		}
		if len(mine) == 0 {
			return "raw SQL on " + child.table + " without the condition and parent ids it filters by (markParentIDs): " + sql
		}
		used := map[int]bool{}
		for _, ref := range refs {
			conds, ok := whereConditions(masked, ref)
			if !ok {
				return fmt.Sprintf("raw SQL reading %s without a WHERE that ANDs its bound condition at the top: %s", child.table, sql)
			}
			found := false
			for _, c := range conds {
				text := normalizeCondition(masked[c[0]:c[1]])
				for i, b := range mine {
					if text != normalizeCondition(b.condition) {
						continue
					}
					first, n := placeholdersBefore(masked, c[0]), strings.Count(masked[c[0]:c[1]], "?")
					if first+n > len(vars) {
						return "raw SQL on " + child.table + " with fewer arguments than placeholders: " + sql
					}
					for _, v := range vars[first : first+n] {
						ids, isID := idValues(v)
						if !isID {
							return fmt.Sprintf("raw SQL on %s with %T at its bound condition, not a parent id: %s", child.table, v, sql)
						}
						for _, id := range ids {
							if !slices.ContainsFunc(b.ids, func(x uint) bool { return uint64(x) == id }) {
								return fmt.Sprintf("raw SQL on %s with %s.%s = %d, which the handle did not bind: %s", child.table, child.table, conditionKey(b.condition), id, sql)
							}
						}
					}
					used[i], found = true, true
				}
			}
			if !found {
				return fmt.Sprintf("raw SQL reading %s whose WHERE does not AND a bound condition at its top: %s", child.table, sql)
			}
		}
		for i, b := range mine {
			m := rawConditionForm.FindStringSubmatch(normalizeCondition(b.condition))
			key, isKey := tenantParentKey{}, false
			if m != nil {
				key, isKey = child.key(m[1])
			}
			if !isKey {
				return fmt.Sprintf("a binding on %s of %q, which is not `<key> = ?` or `<key> IN ?` on a key column", child.table, b.condition)
			}
			if !used[i] || len(b.ids) == 0 {
				continue
			}
			ids := make([]uint64, len(b.ids))
			for j, id := range b.ids {
				ids[j] = uint64(id)
			}
			if r := verifyParents(tx, child, key, ids, want); r != "" {
				return "raw SQL: " + r
			}
		}
	}
	return ""
}

// conditionKey is the column of a bound condition, for a refusal.
func conditionKey(condition string) string {
	if m := rawConditionForm.FindStringSubmatch(normalizeCondition(condition)); m != nil {
		return m[1]
	}
	return condition
}
