package store

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// Run with the tag that compiles the dynamic check in, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestEveryDeletionOfAResourceIsListed|TestDeletionsRecordTheResourcesTheyTake' ./internal/server/store/

// auditedResourceRows are the rows that are resources of their own: an audit
// object kind names them, so a deletion that takes one with it records it
// (ADR 0104 decision 2). Rows not here (a deployment's instances, a node's
// cards, a storage's model files, a cloud account's instances, a cluster's
// pools) are child rows of the resource they go with.
var auditedResourceRows = map[string]string{
	"User": AuditObjectUser, "UserIdentity": AuditObjectIdentity, "PlatformToken": AuditObjectPlatformToken,
	"APIKey": AuditObjectAPIKey, "ManagementSession": AuditObjectSession, "Node": AuditObjectNode,
	"Deployment": AuditObjectDeployment, "PriorityClass": AuditObjectPriorityClass, "Model": AuditObjectModel,
	"Storage": AuditObjectStorage, "Provider": AuditObjectProvider, "KubeCluster": AuditObjectKubeCluster,
	"SlurmCluster": AuditObjectSlurmCluster, "SourceCredential": AuditObjectPullCredential,
	"PullProxy": AuditObjectPullProxy, "PullSourceRule": AuditObjectPullRule, "SyncGroup": AuditObjectSyncGroup,
	"AIConfig": AuditObjectAIConfig, "Image": AuditObjectImage, "ImageSeries": AuditObjectImageSeries,
	"Network": AuditObjectNetwork, "InferenceTemplate": AuditObjectInferenceTemplate, "BenchmarkRun": AuditObjectBenchmark,
}

// How a deletion treats a resource it deletes.
const (
	// named: the resource the request names; its event is the write's own.
	deletesNamed = "named"
	// recorded: a resource the deletion takes with it, recorded with an
	// event of its own in its own tenant, in the same append.
	deletesRecorded = "recorded"
	// sessions: an account's sign-in sessions, ended by a write on the
	// account (disable, lock, password, revoking its sessions); the
	// account's event says so, and a session's own events are its sign-in
	// and sign-out.
	deletesSessions = "sessions"
	// expired: sessions past their lifetime, swept by a sign-in; nothing
	// ends that had not ended already.
	deletesExpired = "expired"
	// never: the scan reaches the deletion only through an option the
	// function does not set. UndoNodeCreate calls deleteNodesTx without
	// withIdleDeployments, which refuses a node a deployment uses rather
	// than delete the deployment.
	deletesNever = "never"
)

// managementDeletions lists every management write (a function that takes
// an Audit) that deletes a resource, directly or through the package's
// functions it calls, and how it treats each kind it deletes. A deletion
// that takes a resource with it and is not listed here fails the test: a
// new cascade either records its resources or says here why not. The rows
// that are not resources (auditedResourceRows) go with their resource and
// are not listed: a deployment's instances, a node's cards, a storage's
// model files, a cloud account's instances and a cluster's pools.
var managementDeletions = map[string]map[string]string{
	"Store.CreateManagementSession":           {"ManagementSession": deletesExpired},
	"Store.DeleteAIConfig":                    {"AIConfig": deletesNamed},
	"Store.DeleteImage":                       {"Image": deletesNamed, "ImageSeries": deletesRecorded},
	"Store.DeleteImageSeries":                 {"ImageSeries": deletesNamed, "Image": deletesRecorded},
	"Store.DeleteKubeCluster":                 {"KubeCluster": deletesNamed},
	"Store.DeleteModel":                       {"Model": deletesNamed, "Deployment": deletesRecorded},
	"Store.DeleteModels":                      {"Model": deletesNamed, "Deployment": deletesRecorded},
	"Store.DeleteNetwork":                     {"Network": deletesNamed},
	"Store.DeleteNodeAndDeployments":          {"Node": deletesNamed, "Deployment": deletesRecorded},
	"Store.DeletePriorityClass":               {"PriorityClass": deletesNamed},
	"Store.DeleteProvider":                    {"Provider": deletesNamed},
	"Store.DeletePullProxy":                   {"PullProxy": deletesNamed},
	"Store.DeletePullSourceRule":              {"PullSourceRule": deletesNamed},
	"Store.DeleteSlurmCluster":                {"SlurmCluster": deletesNamed},
	"Store.DeleteSlurmClusterWithNodes":       {"SlurmCluster": deletesNamed, "Node": deletesRecorded, "Deployment": deletesRecorded},
	"Store.DeleteSourceCredential":            {"SourceCredential": deletesNamed},
	"Store.DeleteStorage":                     {"Storage": deletesNamed, "Model": deletesRecorded},
	"Store.DeleteSyncGroup":                   {"SyncGroup": deletesNamed},
	"Store.DisableLinkedAccount":              {"ManagementSession": deletesSessions},
	"Store.DisableUser":                       {"ManagementSession": deletesSessions},
	"Store.RevokeLinkedAccountSessions":       {"ManagementSession": deletesSessions},
	"Store.SetUserPassword":                   {"ManagementSession": deletesSessions},
	"Store.SignOut":                           {"ManagementSession": deletesNamed},
	"Store.UndoNodeCreate":                    {"Node": deletesNamed, "Deployment": deletesNever},
	"Store.UnlinkIdentity":                    {"UserIdentity": deletesNamed},
	"Store.deleteNodes":                       {"Node": deletesNamed, "Deployment": deletesRecorded},
	"TenantStore.DeleteBenchmarkRun":          {"BenchmarkRun": deletesNamed},
	"TenantStore.DeletePlatformToken":         {"PlatformToken": deletesNamed},
	"TenantStore.DisableLinkedAccount":        {"ManagementSession": deletesSessions},
	"TenantStore.DisableUser":                 {"ManagementSession": deletesSessions},
	"TenantStore.LockLinkedAccount":           {"ManagementSession": deletesSessions},
	"TenantStore.LockUser":                    {"ManagementSession": deletesSessions},
	"TenantStore.RevokeLinkedAccountSessions": {"ManagementSession": deletesSessions},
	"TenantStore.SetUserPassword":             {"ManagementSession": deletesSessions},
	"TenantStore.UnlinkIdentity":              {"UserIdentity": deletesNamed},
	"TenantStore.setUserPassword":             {"ManagementSession": deletesSessions},
}

// TestEveryDeletionOfAResourceIsListed reads the package's source: every
// function that takes an Audit and deletes a resource row (auditedResourceRows),
// itself or through the package's functions it calls, is listed in
// managementDeletions with exactly the kinds it deletes, and every listed
// function still exists and deletes them.
func TestEveryDeletionOfAResourceIsListed(t *testing.T) {
	got := auditedResourceDeletions(t)
	var problems []string
	for fn, kinds := range got {
		want, ok := managementDeletions[fn]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s takes an Audit and deletes %v: list it in managementDeletions", fn, sortedRowKeys(kinds)))
			continue
		}
		if !slices.Equal(sortedRowKeys(kinds), sortedRowKeys(want)) {
			problems = append(problems, fmt.Sprintf("%s deletes %v, listed as %v", fn, sortedRowKeys(kinds), sortedRowKeys(want)))
		}
	}
	for fn := range managementDeletions {
		if _, ok := got[fn]; !ok {
			problems = append(problems, fmt.Sprintf("%s is listed but deletes no resource with an Audit", fn))
		}
	}
	for row, kind := range auditedResourceRows {
		if !auditObjectKinds[kind] {
			problems = append(problems, fmt.Sprintf("resource row %s names kind %q, not an audit object kind", row, kind))
		}
	}
	sort.Strings(problems)
	for _, p := range problems {
		t.Error(p)
	}
}

// auditedResourceDeletions maps each function of the package that has a
// parameter of type Audit or *Audit to the resource rows it deletes,
// directly (Delete(&T{}), Delete(&v) of a local var v T) or through the
// package's functions it calls, which are matched by name.
func auditedResourceDeletions(t *testing.T) map[string]map[string]bool {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	type fn struct {
		key     string
		audited bool
		deletes map[string]bool
		calls   map[string]bool
	}
	var fns []*fn
	byName := map[string][]*fn{}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			d, ok := decl.(*ast.FuncDecl)
			if !ok || d.Body == nil {
				continue
			}
			x := &fn{key: d.Name.Name, deletes: map[string]bool{}, calls: map[string]bool{}}
			if d.Recv != nil && len(d.Recv.List) == 1 {
				x.key = typeName(d.Recv.List[0].Type) + "." + d.Name.Name
			}
			for _, p := range d.Type.Params.List {
				if typeName(p.Type) == "Audit" {
					x.audited = true
				}
			}
			locals := map[string]string{}
			ast.Inspect(d.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.ValueSpec:
					if n.Type != nil {
						for _, name := range n.Names {
							locals[name.Name] = typeName(n.Type)
						}
					}
				case *ast.CallExpr:
					name := ""
					switch fun := n.Fun.(type) {
					case *ast.Ident:
						name = fun.Name
					case *ast.SelectorExpr:
						name = fun.Sel.Name
					}
					if name == "Delete" && len(n.Args) > 0 {
						if u, ok := n.Args[0].(*ast.UnaryExpr); ok && u.Op == token.AND {
							row := ""
							switch v := u.X.(type) {
							case *ast.CompositeLit:
								row = typeName(v.Type)
							case *ast.Ident:
								row = locals[v.Name]
							}
							if _, ok := auditedResourceRows[row]; ok {
								x.deletes[row] = true
							}
						}
					} else if name != "" {
						x.calls[name] = true
					}
				}
				return true
			})
			fns = append(fns, x)
			byName[d.Name.Name] = append(byName[d.Name.Name], x)
		}
	}
	// Propagate deletions up the calls until nothing changes.
	for changed := true; changed; {
		changed = false
		for _, x := range fns {
			for callee := range x.calls {
				for _, y := range byName[callee] {
					for row := range y.deletes {
						if !x.deletes[row] {
							x.deletes[row] = true
							changed = true
						}
					}
				}
			}
		}
	}
	out := map[string]map[string]bool{}
	for _, x := range fns {
		if x.audited && len(x.deletes) > 0 {
			out[x.key] = x.deletes
		}
	}
	return out
}

// typeName is the name of the named type expr spells, through pointers.
func typeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.StarExpr:
		return typeName(e.X)
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

func sortedRowKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestDeletionsRecordTheResourcesTheyTake: deleting a storage with models
// records the storage and each model; deleting an image series records the
// series and each version; deleting an image's last version records the
// version and the series that goes with it; deleting a cloud account records
// the account only, its instances being child rows. Each in one append, in
// the deletion's transaction, the request counting every event; the chain
// verifies after them. (The node, model and Slurm cascades have
// TestNodeSetDeletionRecordsEachDeletedResourceInItsTenant and the API's
// forms test.)
func TestDeletionsRecordTheResourcesTheyTake(t *testing.T) {
	type recorded struct{ kind, id, name string }
	check := func(t *testing.T, st *Store, before int, a Audit, want []recorded) {
		t.Helper()
		var got []recorded
		for _, ev := range storedAudit(t, st)[before:] {
			if ev.Action != a.Action || ev.Result != AuditResultOK || ev.TenantID != DefaultTenantID {
				t.Fatalf("event %+v, want the deletion's ok event in the default tenant", ev)
			}
			got = append(got, recorded{deref(ev.ObjectKind), deref(ev.ObjectID), deref(ev.ObjectName)})
		}
		if !slices.Equal(got, want) {
			t.Fatalf("events = %+v, want %+v", got, want)
		}
		if n := a.Mark.Committed(); n != len(want) {
			t.Fatalf("the request counts %d committed events, want %d", n, len(want))
		}
		if v := verifyAll(t, st); v.Broken != nil {
			t.Fatalf("verify %+v", v)
		}
	}
	marked := func() Audit {
		a := testAudit
		a.Mark = NewAuditMark()
		return a
	}

	t.Run("storage with models", func(t *testing.T) {
		f := newStorageFixture(t)
		other, err := f.st.UpsertModel(&Model{Source: "local", SourceID: "/models/unnamed"})
		if err != nil {
			t.Fatal(err)
		}
		before := len(storedAudit(t, f.st))
		a := marked()
		if err := f.st.DeleteStorage(a, f.nfs.ID, other.ID, f.model.ID); err != nil {
			t.Fatal(err)
		}
		check(t, f.st, before, a, []recorded{
			{AuditObjectStorage, AuditObjectID(f.nfs.ID), f.nfs.Name},
			{AuditObjectModel, AuditObjectID(f.model.ID), f.model.Name},
			{AuditObjectModel, AuditObjectID(other.ID), other.SourceID},
		})
	})

	images := func(t *testing.T, refs ...string) (*Store, *ImageSeries, []*Image) {
		t.Helper()
		st := newTestStore(t)
		series := &ImageSeries{Name: "custom-serve", Source: "custom", Enabled: true}
		if err := st.DB().Create(series).Error; err != nil {
			t.Fatal(err)
		}
		var out []*Image
		for _, ref := range refs {
			image := &Image{SeriesID: series.ID, ImageRef: ref, Source: "custom", Enabled: true}
			if err := st.DB().Create(image).Error; err != nil {
				t.Fatal(err)
			}
			out = append(out, image)
		}
		return st, series, out
	}
	t.Run("image series with versions", func(t *testing.T) {
		st, series, versions := images(t, "example/serve:v1", "example/serve:v2")
		before := len(storedAudit(t, st))
		a := marked()
		if err := st.DeleteImageSeries(a, series.ID); err != nil {
			t.Fatal(err)
		}
		check(t, st, before, a, []recorded{
			{AuditObjectImageSeries, AuditObjectID(series.ID), series.Name},
			{AuditObjectImage, AuditObjectID(versions[0].ID), versions[0].ImageRef},
			{AuditObjectImage, AuditObjectID(versions[1].ID), versions[1].ImageRef},
		})
	})
	t.Run("an image version and its series", func(t *testing.T) {
		st, series, versions := images(t, "example/serve:v1", "example/serve:v2")
		before := len(storedAudit(t, st))
		a := marked()
		if err := st.DeleteImage(a, versions[0].ID); err != nil {
			t.Fatal(err)
		}
		// Another version remains: the series stays and has no event.
		check(t, st, before, a, []recorded{{AuditObjectImage, AuditObjectID(versions[0].ID), versions[0].ImageRef}})
		before = len(storedAudit(t, st))
		a = marked()
		if err := st.DeleteImage(a, versions[1].ID); err != nil {
			t.Fatal(err)
		}
		check(t, st, before, a, []recorded{
			{AuditObjectImage, AuditObjectID(versions[1].ID), versions[1].ImageRef},
			{AuditObjectImageSeries, AuditObjectID(series.ID), series.Name},
		})
	})
	t.Run("cloud account with instances", func(t *testing.T) {
		st := newTestStore(t)
		p, err := st.CreateProvider(&Provider{Name: "ali", Kind: "aliyun", CredsCipher: "c", State: "valid"})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"i-1", "i-2"} {
			if err := st.UpsertProviderInstance(&ProviderInstance{ProviderID: p.ID, ExternalID: id, Name: id}); err != nil {
				t.Fatal(err)
			}
		}
		before := len(storedAudit(t, st))
		a := marked()
		if err := st.DeleteProvider(a, p.ID); err != nil {
			t.Fatal(err)
		}
		check(t, st, before, a, []recorded{{AuditObjectProvider, AuditObjectID(p.ID), p.Name}})
		var left int64
		if err := st.DB().Model(&ProviderInstance{}).Where("provider_id = ?", p.ID).Count(&left).Error; err != nil || left != 0 {
			t.Fatalf("instances left %d (%v), want none", left, err)
		}
	})
}
