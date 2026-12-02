package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// ownershipLine is the line ADR 0094 decision 9.1 puts in the doc comment of
// every core entity type.
var ownershipLine = regexp.MustCompile(`(?m)^Ownership: (tenant|platform)\.$`)

// ownership counts, over the package in dir, the exported struct types that
// carry a GORM tag and whose doc comment has no `// Ownership: tenant.` or
// `// Ownership: platform.` line, or one that disagrees with the closed
// lists of ADR 0094 decision 9: tenant names the types that are tenant data
// (decided or to be classified in step 2 of ADR 0094), platform the platform data. A
// type in neither list, or in both, counts too. It prints each finding on
// stderr when verbose is set.
//
// A type is an entity when one of its fields carries a gorm:"..." tag; types
// without such a tag (DTO-like structs, scan targets) are not tables.
func ownership(dir string, tenant, platform map[string]bool, report func(string)) (int, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return 0, err
	}
	fset := token.NewFileSet()
	found := map[string]bool{}
	var problems []string
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return 0, err
		}
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.TYPE {
				continue
			}
			for _, s := range g.Specs {
				ts := s.(*ast.TypeSpec)
				st, ok := ts.Type.(*ast.StructType)
				if !ok || !ts.Name.IsExported() || !hasGormTag(st) {
					continue
				}
				name := ts.Name.Name
				found[name] = true
				doc := ts.Doc
				if doc == nil && len(g.Specs) == 1 {
					doc = g.Doc
				}
				want := ""
				switch {
				case tenant[name] && platform[name]:
					problems = append(problems, name+": in both the tenant and the platform list")
					continue
				case tenant[name]:
					want = "tenant"
				case platform[name]:
					want = "platform"
				default:
					problems = append(problems, name+": in neither list of ADR 0094 decision 9")
					continue
				}
				got := ""
				if doc != nil {
					if m := ownershipLine.FindStringSubmatch(doc.Text()); m != nil {
						got = m[1]
					}
				}
				switch {
				case got == "":
					problems = append(problems, name+": no `// Ownership: "+want+".` line")
				case got != want:
					problems = append(problems, fmt.Sprintf("%s: says %s, the list says %s", name, got, want))
				}
			}
		}
	}
	// A listed name that is not an entity here is a stale list entry; only
	// names that belong to this package are expected, so the caller passes
	// the lists for this package alone.
	for _, list := range []map[string]bool{tenant, platform} {
		for name := range list {
			if !found[name] {
				problems = append(problems, name+": listed, but no such entity type in "+dir)
			}
		}
	}
	sort.Strings(problems)
	for _, p := range problems {
		report(p)
	}
	return len(problems), nil
}

func hasGormTag(st *ast.StructType) bool {
	for _, f := range st.Fields.List {
		if f.Tag != nil && strings.Contains(f.Tag.Value, `gorm:"`) {
			return true
		}
	}
	return false
}
