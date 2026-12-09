package memberdata

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// handoverCells are the rows of the three-member handover matrix
// (internal/server/cli, hamatrix tag) that read a registered path's data
// after a leadership change, or a gap: no row does yet, and why.
type handoverCells struct {
	rows []string
	gap  string
}

func handoverRows(rows ...string) handoverCells { return handoverCells{rows: rows} }

// handoverGap is a path no row of the matrix reads across an event yet. The
// count of these is the budget member_data_paths_without_handover_cell
// (scripts/arch-constraints.md): it only goes down, so a new material or
// fan-out path comes with its row, or with a recorded loosening.
func handoverGap(why string) handoverCells { return handoverCells{gap: why} }

// pathHandoverCells has one entry per KindMaterial and KindMemberLocalFanOut
// path of the registry.
var pathHandoverCells = map[string]handoverCells{
	"master.key":                        handoverGap("no row reads a secret the old leader encrypted after the event"),
	"cluster-enrollment/":               handoverGap("no row checks the new leader's identity materials"),
	"gpuworks.db.join/materials/":       handoverGap("the matrix seeds its members; no row joins one across an event"),
	"gpuworks.db.join/member.key":       handoverGap("the matrix seeds its members; no row joins one across an event"),
	"gpuworks.db.join/config.json":      handoverGap("the matrix seeds its members; no row joins one across an event"),
	"gpuworks.db.join/materials.commit": handoverGap("the matrix seeds its members; no row joins one across an event"),
	"gpuworks.db.dqlite/.transport/":    handoverGap("no row checks the transport keys after the event"),
	"catalog-packages/":                 handoverGap("the matrix installs no catalog package"),
	"catalog-packages/*/assets/":        handoverGap("the matrix installs no catalog package"),
	"images/":                           handoverGap("C8 syncs a registry image to a node; no row imports an offline image"),
	"benchmark-artifacts/":              handoverGap("K1 runs an estimating benchmark and reads no detail file after the event"),
	"benchmark-artifacts/tokenizer-*":   handoverGap("K1 names no tokenizer file (GWKS-782)"),
	"model-logos/":                      handoverGap("no row uploads a model logo"),
	"ssh-hostkeys.json":                 handoverGap("the matrix drives no SSH, and host-key verification is off"),
	"compshare-hostkeys.json":           handoverGap("the matrix rents no CompShare instance, and host-key verification is off"),
	"dl/":                               handoverGap("no row places an agent override"),
	"batch-files/":                      handoverGap("no row runs a batch across an event"),
	"material-replicas/":                handoverGap("no row fetches a canonical copy from another member after the event"),
	"diagnostics/bundles/":              handoverGap("no row collects a diagnostics bundle before the event and lists it after"),
	"logs.db":                           handoverGap("no row searches the logs across members after the event"),
	"metrics.db":                        handoverGap("O4 checks that samples keep arriving on some member, not a fan-out query across the event"),
	"ux.db":                             handoverGap("no row pages request records across the event"),
}

// matrixRows reads the row names the handover matrix defines from its source
// (the files carry the hamatrix tag, which this test does not build): each
// `row: "..."` field and each `[]probe{{"...", ...}}` element.
func matrixRows(t *testing.T) []string {
	t.Helper()
	dir := filepath.Join("..", "cli")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, "_dqlite_test.go") || !strings.Contains(name, "handover") || strings.Contains(name, "_rules_") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		lit := func(e ast.Expr) {
			if b, ok := e.(*ast.BasicLit); ok && b.Kind == token.STRING {
				if v, err := strconv.Unquote(b.Value); err == nil {
					seen[v] = true
				}
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.KeyValueExpr:
				if k, ok := n.Key.(*ast.Ident); ok && k.Name == "row" {
					lit(n.Value)
				}
			case *ast.CompositeLit:
				if arr, ok := n.Type.(*ast.ArrayType); ok {
					if elt, ok := arr.Elt.(*ast.Ident); ok && elt.Name == "probe" {
						for _, el := range n.Elts {
							if c, ok := el.(*ast.CompositeLit); ok && len(c.Elts) > 0 {
								lit(c.Elts[0])
							}
						}
					}
				}
			}
			return true
		})
	}
	return slices.Sorted(maps.Keys(seen))
}

// Every path whose data a leader change must not lose (a material path) or
// split (a fan-out path) names the rows of the three-member handover matrix
// that read it after an event, or is a recorded gap (ADR 0120). A new such
// path fails here until it has an entry; an entry naming a row the matrix
// does not define fails too, so a renamed or removed row is noticed.
func TestEveryReplicatedPathHasAHandoverCell(t *testing.T) {
	rows := matrixRows(t)
	if len(rows) == 0 {
		t.Fatal("no rows read from the handover matrix")
	}
	want := map[string]bool{}
	for _, p := range Registry() {
		if p.Kind != KindMaterial && p.Kind != KindMemberLocalFanOut {
			continue
		}
		want[p.Name] = true
		cells, ok := pathHandoverCells[p.Name]
		switch {
		case !ok:
			t.Errorf("%s path %s has no entry in pathHandoverCells: name the handover matrix rows that read it after an event, or record it as a gap", p.Kind, p.Name)
		case len(cells.rows) > 0 && cells.gap != "":
			t.Errorf("%s has rows and a gap", p.Name)
		case len(cells.rows) == 0 && strings.TrimSpace(cells.gap) == "":
			t.Errorf("%s has neither rows nor a gap", p.Name)
		}
		for _, row := range cells.rows {
			if !slices.Contains(rows, row) {
				t.Errorf("%s names matrix row %q, which the matrix does not define (rows: %v)", p.Name, row, rows)
			}
		}
	}
	for name := range pathHandoverCells {
		if !want[name] {
			t.Errorf("pathHandoverCells lists %s, which is no material or fan-out path of the registry", name)
		}
	}
}
