package store

import (
	"fmt"
	"strings"
	"testing"

	"gorm.io/gorm"
)

// Run with the tag that compiles the dynamic tenant check in, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestBenchmarkRunPage' ./internal/server/store/

func seedBenchmarkRunPage(t *testing.T, st *Store) (first, second *TenantStore) {
	t.Helper()
	first, second = st.InTenant(DefaultTenantID), secondTenant(t, st)
	// Ids 1..12 in the first tenant: every third is failed, the rest done.
	// One run of another tenant.
	for i := 1; i <= 12; i++ {
		state := "done"
		if i%3 == 0 {
			state = "failed"
		}
		if _, err := first.CreateBenchmarkRun(&BenchmarkRun{Name: fmt.Sprintf("run-%02d", i), LoadOrigin: "server", State: state, Mode: "grid"}, BenchmarkConflictStart); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := second.CreateBenchmarkRun(&BenchmarkRun{Name: "theirs", LoadOrigin: "server", State: "done", Mode: "grid"}, BenchmarkConflictStart); err != nil {
		t.Fatal(err)
	}
	return first, second
}

// A page of runs is the requested window of the tenant's matching runs,
// newest first, with the count of every match; a window past the end is
// empty and still counted, and another tenant's run is neither listed nor
// counted.
func TestBenchmarkRunPageIsAWindowOfTheMatchingRuns(t *testing.T) {
	st := newTestStore(t)
	first, second := seedBenchmarkRunPage(t, st)
	for _, c := range []struct {
		name          string
		filter        BenchmarkRunFilter
		offset, limit int
		want          string
		total         int64
	}{
		{"first page", BenchmarkRunFilter{}, 0, 5, "12 11 10 9 8", 12},
		{"last, short page", BenchmarkRunFilter{}, 10, 5, "2 1", 12},
		{"past the end", BenchmarkRunFilter{}, 15, 5, "", 12},
		{"one state", BenchmarkRunFilter{States: []string{"failed"}}, 0, 3, "12 9 6", 4},
		{"two states", BenchmarkRunFilter{States: []string{"failed", "done"}}, 5, 2, "7 6", 12},
		{"a state nothing is in", BenchmarkRunFilter{States: []string{"queued"}}, 0, 5, "", 0},
	} {
		runs, total, err := first.BenchmarkRunPage(c.filter, c.offset, c.limit)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		ids := make([]string, len(runs))
		for i, run := range runs {
			ids[i] = fmt.Sprint(run.ID)
		}
		if got := strings.Join(ids, " "); got != c.want || total != c.total {
			t.Errorf("%s: runs %q total %d, want %q total %d", c.name, got, total, c.want, c.total)
		}
		if runs == nil {
			t.Errorf("%s: an empty page is a nil slice", c.name)
		}
	}
	runs, total, err := second.BenchmarkRunPage(BenchmarkRunFilter{}, 0, 50)
	if err != nil || total != 1 || len(runs) != 1 || runs[0].Name != "theirs" {
		t.Fatalf("second tenant's page = %+v total %d (%v), want only its own run", runs, total, err)
	}
}

// The page query reads no more rows than the page: it must stop at LIMIT
// walking an index in id order, never sort the tenant's history, and the
// count must read an index alone, with every filter the list offers.
func TestBenchmarkRunPagePlansReadOnlyThePage(t *testing.T) {
	st := newTestStore(t)
	first, _ := seedBenchmarkRunPage(t, st)
	// Statistics as on a database with history, so the planner chooses as it
	// would there.
	if err := st.DB().Exec("ANALYZE").Error; err != nil {
		t.Fatal(err)
	}
	plan := func(q *gorm.DB) string {
		t.Helper()
		stmt := q.Statement
		var rows []struct{ Detail string }
		if err := st.DB().Raw("EXPLAIN QUERY PLAN "+stmt.SQL.String(), stmt.Vars...).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		details := make([]string, len(rows))
		for i, row := range rows {
			details[i] = row.Detail
		}
		return strings.Join(details, "; ")
	}
	dry := func(filter BenchmarkRunFilter) *gorm.DB {
		return first.benchmarkRunsMatching(first.reader().Session(&gorm.Session{DryRun: true}), filter)
	}
	for _, c := range []struct {
		name   string
		filter BenchmarkRunFilter
		index  string
	}{
		{"unfiltered", BenchmarkRunFilter{}, "idx_benchmark_runs_tenant"},
		{"one state", BenchmarkRunFilter{States: []string{"failed"}}, "idx_benchmark_runs_tenant_state"},
		{"two states", BenchmarkRunFilter{States: []string{"failed", "done"}}, "idx_benchmark_runs_tenant"},
	} {
		var runs []BenchmarkRun
		page := plan(benchmarkRunWindow(dry(c.filter), 10, 5).Find(&runs))
		t.Logf("%s page: %s", c.name, page)
		if strings.Contains(page, "TEMP B-TREE") || strings.Contains(page, "SCAN") {
			t.Errorf("%s: the page query sorts or scans the table: %s", c.name, page)
		}
		if !strings.Contains(page, "USING INDEX "+c.index+" (") {
			t.Errorf("%s: the page query does not walk %s: %s", c.name, c.index, page)
		}
		var total int64
		count := plan(dry(c.filter).Count(&total))
		t.Logf("%s count: %s", c.name, count)
		if !strings.Contains(count, "SEARCH benchmark_runs USING COVERING INDEX") {
			t.Errorf("%s: the count reads the table's rows: %s", c.name, count)
		}
	}
}
