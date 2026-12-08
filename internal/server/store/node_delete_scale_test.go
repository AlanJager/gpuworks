package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
)

// The fleet a node deletion runs against, per node: its cards, its copies
// of the catalog's models on a node-local storage, its image versions, its
// selection and state rows of three storages and two card-health episodes.
// The nodes that are not deleted also run three single-node instances each,
// one deployment per node, and every tenth names a second node in its node
// list, as a deployment spanning two nodes does (ADR 0138, decision 9 and
// 实施状态 step 0). At 1000 nodes that is the target scale's 3000 instances.
const (
	scaleCardsPerNode     = 8
	scaleModels           = 20
	scaleImageVersions    = 30
	scaleStorages         = 3
	scaleEpisodesPerNode  = 2
	scaleInstancesPerNode = 3
)

// seedNodeDeleteFleet writes a fleet of n nodes in bulk, through the raw
// handle a test file may use for setup, and answers the nodes in id order.
// The last deleted of them run nothing and no deployment names them, so
// they can be deleted; the others carry the fleet's work.
func seedNodeDeleteFleet(t testing.TB, s *Store, n, deleted int) []Node {
	t.Helper()
	db := s.DB()
	batch := func(rows any) {
		t.Helper()
		if err := db.CreateInBatches(rows, 300).Error; err != nil {
			t.Fatal(err)
		}
	}
	nodes := make([]Node, n)
	for i := range nodes {
		name := fmt.Sprintf("scale-%04d", i)
		nodes[i] = Node{UUID: "scale-uuid-" + name, Name: name, Hostname: name, TokenHash: HashToken(name), State: NodeStateOffline, GPUVendor: "nvidia", GPUCount: scaleCardsPerNode}
	}
	batch(&nodes)
	models := make([]Model, scaleModels)
	for i := range models {
		name := fmt.Sprintf("scale-model-%d", i)
		models[i] = Model{Source: "huggingface", SourceID: "org/" + name, Revision: "main", Name: name}
	}
	batch(&models)
	images := make([]Image, scaleImageVersions)
	for i := range images {
		images[i] = Image{Name: fmt.Sprintf("scale-image-%d", i), ImageRef: fmt.Sprintf("example.com/scale/image:%d", i), Source: "custom", Enabled: true}
	}
	batch(&images)
	storages := make([]Storage, scaleStorages)
	for i := range storages {
		storages[i] = Storage{Name: fmt.Sprintf("scale-storage-%d", i), Type: proto.StorageLocal, Enabled: true, Path: fmt.Sprintf("/scale/%d", i)}
	}
	batch(&storages)
	var (
		gpus     []GPU
		files    []ModelFile
		present  []ImageNode
		selected []StorageNode
		states   []StorageNodeState
		episodes []CardHealthEpisode
	)
	now := time.Now().UTC()
	for _, node := range nodes {
		for c := range scaleCardsPerNode {
			gpus = append(gpus, GPU{NodeID: node.ID, Ident: fmt.Sprintf("%s-card-%d", node.UUID, c), Index: c, Vendor: "nvidia", MemoryTotal: 80 << 30})
		}
		for _, m := range models {
			files = append(files, ModelFile{ModelID: m.ID, StorageID: storages[0].ID, NodeID: node.ID, Path: fmt.Sprintf("/scale/0/%s", m.Name), State: proto.MFPresent})
		}
		for _, img := range images {
			present = append(present, ImageNode{ImageVersionID: img.ID, NodeID: node.ID, State: "present"})
		}
		for _, st := range storages {
			selected = append(selected, StorageNode{StorageID: st.ID, NodeID: node.ID, Path: st.Path})
			states = append(states, StorageNodeState{StorageID: st.ID, NodeID: node.ID, State: proto.StorageStateReady, Path: st.Path})
		}
		for e := range scaleEpisodesPerNode {
			episodes = append(episodes, CardHealthEpisode{NodeID: node.ID, CardIdent: fmt.Sprintf("%s-card-%d", node.UUID, e), CheckID: "xid", Level: "warn", StartedAt: now, LastSeenAt: now})
		}
	}
	batch(&gpus)
	batch(&files)
	batch(&present)
	batch(&selected)
	batch(&states)
	batch(&episodes)
	working := nodes[:n-deleted]
	if len(working) == 0 {
		return nodes
	}
	deps := make([]Deployment, len(working))
	for i, node := range working {
		list := fmt.Sprintf("[%d]", node.ID)
		if i%10 == 9 {
			list = fmt.Sprintf("[%d,%d]", node.ID, working[i-1].ID)
		}
		name := fmt.Sprintf("scale-dep-%d", i)
		deps[i] = Deployment{TenantID: DefaultTenantID, Name: name, ServedName: name, ModelID: models[i%len(models)].ID, NodeID: node.ID, NodeIDs: list, State: DeployActive}
	}
	batch(&deps)
	var insts []Instance
	for i, node := range working {
		for k := range scaleInstancesPerNode {
			insts = append(insts, Instance{TenantID: DefaultTenantID, UUID: fmt.Sprintf("scale-inst-%d-%d", i, k), DeploymentID: deps[i].ID, NodeID: node.ID, State: proto.InstRunning, GPUIndexes: fmt.Sprintf("[%d]", k)})
		}
	}
	batch(&insts)
	return nodes
}

// statementLog records the statements a store runs while it is on, with
// their arguments, so each can be counted and explained afterwards.
type statementLog struct {
	mu   sync.Mutex
	on   bool
	runs []loggedStatement
}

type loggedStatement struct {
	sql  string
	vars []any
	took time.Duration
}

const (
	statementLogHook  = "test:statement_log"
	statementLogStart = "test:statement_log_start"
)

// logStatements registers the log on every callback chain of s's writer;
// it records nothing until start. Each statement is timed from just before
// GORM runs it to just after.
func logStatements(t testing.TB, s *Store) *statementLog {
	t.Helper()
	l := &statementLog{}
	begin := func(db *gorm.DB) { db.InstanceSet(statementLogStart, time.Now()) }
	record := func(db *gorm.DB) {
		var took time.Duration
		if began, ok := db.InstanceGet(statementLogStart); ok {
			took = time.Since(began.(time.Time))
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.on && db.Statement != nil {
			l.runs = append(l.runs, loggedStatement{sql: db.Statement.SQL.String(), vars: append([]any(nil), db.Statement.Vars...), took: took})
		}
	}
	cb := s.DB().Callback()
	for _, register := range []func() error{
		func() error { return cb.Query().Before("gorm:query").Register(statementLogStart, begin) },
		func() error { return cb.Create().Before("gorm:create").Register(statementLogStart, begin) },
		func() error { return cb.Update().Before("gorm:update").Register(statementLogStart, begin) },
		func() error { return cb.Delete().Before("gorm:delete").Register(statementLogStart, begin) },
		func() error { return cb.Row().Before("gorm:row").Register(statementLogStart, begin) },
		func() error { return cb.Raw().Before("gorm:raw").Register(statementLogStart, begin) },
		func() error { return cb.Query().After("gorm:query").Register(statementLogHook, record) },
		func() error { return cb.Create().After("gorm:create").Register(statementLogHook, record) },
		func() error { return cb.Update().After("gorm:update").Register(statementLogHook, record) },
		func() error { return cb.Delete().After("gorm:delete").Register(statementLogHook, record) },
		func() error { return cb.Row().After("gorm:row").Register(statementLogHook, record) },
		func() error { return cb.Raw().After("gorm:raw").Register(statementLogHook, record) },
	} {
		if err := register(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, name := range []string{statementLogHook, statementLogStart} {
			_ = cb.Query().Remove(name)
			_ = cb.Create().Remove(name)
			_ = cb.Update().Remove(name)
			_ = cb.Delete().Remove(name)
			_ = cb.Row().Remove(name)
			_ = cb.Raw().Remove(name)
		}
	})
	return l
}

// statementShape is a statement as its verb and the table it names first,
// the key its times are summed under.
func statementShape(sql string) string {
	fields := strings.Fields(strings.ReplaceAll(sql, "`", ""))
	if len(fields) == 0 {
		return "?"
	}
	verb := strings.ToUpper(fields[0])
	for i, f := range fields {
		switch strings.ToUpper(f) {
		case "FROM", "INTO", "UPDATE":
			if i+1 < len(fields) && !strings.HasPrefix(fields[i+1], "(") {
				return verb + " " + strings.Trim(fields[i+1], "\"(),")
			}
		}
	}
	return verb
}

// statementTimes sums the statements' times by shape, longest first.
func statementTimes(runs []loggedStatement) string {
	type shape struct {
		key   string
		n     int
		total time.Duration
	}
	by := map[string]*shape{}
	for _, run := range runs {
		key := statementShape(run.sql)
		if by[key] == nil {
			by[key] = &shape{key: key}
		}
		by[key].n++
		by[key].total += run.took
	}
	all := make([]*shape, 0, len(by))
	for _, sh := range by {
		all = append(all, sh)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].total > all[j].total })
	parts := make([]string, len(all))
	for i, sh := range all {
		parts[i] = fmt.Sprintf("%s ×%d %v", sh.key, sh.n, sh.total.Round(time.Microsecond))
	}
	return strings.Join(parts, "; ")
}

func (l *statementLog) start() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.on, l.runs = true, nil
}

func (l *statementLog) stop() []loggedStatement {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.on = false
	out := l.runs
	l.runs = nil
	return out
}

// tableScans explains each statement and answers the tables a plan reads
// whole: a SCAN of a table with no index named, which costs the table's
// rows each time the statement runs. A scan of a subquery's result or of an
// index is not one.
func tableScans(t testing.TB, s *Store, runs []loggedStatement) []string {
	t.Helper()
	var out []string
	for _, run := range runs {
		if !strings.HasPrefix(strings.TrimSpace(strings.ToUpper(run.sql)), "SELECT") &&
			!strings.HasPrefix(strings.TrimSpace(strings.ToUpper(run.sql)), "DELETE") &&
			!strings.HasPrefix(strings.TrimSpace(strings.ToUpper(run.sql)), "UPDATE") &&
			!strings.HasPrefix(strings.TrimSpace(strings.ToUpper(run.sql)), "INSERT") {
			continue
		}
		rows, err := s.DB().Raw("EXPLAIN QUERY PLAN "+run.sql, run.vars...).Rows()
		if err != nil {
			t.Fatalf("explain %q: %v", run.sql, err)
		}
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				_ = rows.Close()
				t.Fatal(err)
			}
			if table, whole := scannedTable(detail); whole {
				out = append(out, table)
			}
		}
		_ = rows.Close()
	}
	return out
}

// scannedTable reads one EXPLAIN QUERY PLAN line: SCAN <table> with no
// index is a read of the whole table.
func scannedTable(detail string) (string, bool) {
	rest, ok := strings.CutPrefix(detail, "SCAN ")
	if !ok || strings.Contains(rest, " USING ") || strings.HasPrefix(rest, "(") || strings.HasPrefix(rest, "CONSTANT") {
		return "", false
	}
	table, _, _ := strings.Cut(rest, " ")
	return table, true
}

// writerHolds times the writer's transactions that delete a node row, from
// the moment BEGIN has the connection to the moment COMMIT returns.
type writerHolds struct {
	mu   sync.Mutex
	held []time.Duration
}

func timeNodeDeletes(s *Store) *writerHolds {
	h := &writerHolds{}
	pool := &nodeDeletePool{ConnPool: s.db.ConnPool, holds: h}
	s.db.ConnPool, s.db.Statement.ConnPool = pool, pool
	return h
}

func (h *writerHolds) take() []time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.held
	h.held = nil
	return out
}

type nodeDeletePool struct {
	gorm.ConnPool
	holds *writerHolds
}

func (p *nodeDeletePool) BeginTx(ctx context.Context, options *sql.TxOptions) (gorm.ConnPool, error) {
	beginner, ok := p.ConnPool.(gorm.ConnPoolBeginner)
	if !ok {
		return nil, gorm.ErrInvalidTransaction
	}
	tx, err := beginner.BeginTx(ctx, options)
	if err != nil {
		return nil, err
	}
	committer, ok := tx.(gorm.TxCommitter)
	if !ok {
		return nil, gorm.ErrInvalidTransaction
	}
	return &nodeDeleteTx{ConnPool: tx, committer: committer, holds: p.holds, began: time.Now()}, nil
}

type nodeDeleteTx struct {
	gorm.ConnPool
	committer gorm.TxCommitter
	holds     *writerHolds
	began     time.Time
	deletes   bool
}

func (t *nodeDeleteTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if strings.HasPrefix(query, "DELETE FROM `nodes`") {
		t.deletes = true
	}
	return t.ConnPool.ExecContext(ctx, query, args...)
}

func (t *nodeDeleteTx) Commit() error {
	err := t.committer.Commit()
	if t.deletes {
		t.holds.mu.Lock()
		t.holds.held = append(t.holds.held, time.Since(t.began))
		t.holds.mu.Unlock()
	}
	return err
}

func (t *nodeDeleteTx) Rollback() error { return t.committer.Rollback() }

// nodeDeleteMeasure is one measured deletion of a set of nodes.
type nodeDeleteMeasure struct {
	fleet, deleted   int
	transactions     int
	statements       int
	scans            map[string]int
	times            string
	longest, total   time.Duration
	wall             time.Duration
	statementsPerTxn float64
}

func (m nodeDeleteMeasure) String() string {
	tables := make([]string, 0, len(m.scans))
	scans := 0
	for table, n := range m.scans {
		tables = append(tables, fmt.Sprintf("%s×%d", table, n))
		scans += n
	}
	sort.Strings(tables)
	return fmt.Sprintf("fleet %4d, delete %3d: %4d txn, %5d statements (%.1f per txn), %4d full-table scans [%s], writer held longest %v, total %v, wall %v\n\tstatement time by shape: %s",
		m.fleet, m.deleted, m.transactions, m.statements, m.statementsPerTxn, scans, strings.Join(tables, " "), m.longest.Round(time.Microsecond), m.total.Round(time.Microsecond), m.wall.Round(time.Microsecond), m.times)
}

// deleteNodesForMeasure deletes the nodes the way the sweeps and the
// handlers delete a set of them today.
func deleteNodesForMeasure(s *Store, nodes []Node) error {
	for _, n := range nodes {
		if err := s.DeleteNode(n.UUID); err != nil {
			return fmt.Errorf("node %s: %w", n.UUID, err)
		}
	}
	return nil
}

// measureNodeDelete seeds a fleet of fleet nodes on a database file and
// deletes the last deleted of them, counting statements and the tables
// their plans read whole, and timing the writer's holds.
func measureNodeDelete(t *testing.T, fleet, deleted int) nodeDeleteMeasure {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	nodes := seedNodeDeleteFleet(t, s, fleet, deleted)
	gone := nodes[fleet-deleted:]
	log := logStatements(t, s)
	holds := timeNodeDeletes(s)
	log.start()
	began := time.Now()
	if err := deleteNodesForMeasure(s, gone); err != nil {
		t.Fatal(err)
	}
	wall := time.Since(began)
	runs := log.stop()
	var left int64
	if err := s.DB().Model(&Node{}).Where("id IN ?", nodeIDsOf(gone)).Count(&left).Error; err != nil || left != 0 {
		t.Fatalf("%d of the nodes left (%v)", left, err)
	}
	m := nodeDeleteMeasure{fleet: fleet, deleted: deleted, statements: len(runs), wall: wall, scans: map[string]int{}}
	for _, held := range holds.take() {
		m.transactions++
		m.total += held
		m.longest = max(m.longest, held)
	}
	if m.transactions > 0 {
		m.statementsPerTxn = float64(m.statements) / float64(m.transactions)
	}
	m.times = statementTimes(runs)
	for _, table := range tableScans(t, s, runs) {
		m.scans[table]++
	}
	return m
}

func nodeIDsOf(nodes []Node) []uint {
	ids := make([]uint, len(nodes))
	for i, n := range nodes {
		ids[i] = n.ID
	}
	return ids
}

// TestNodeDeleteScale measures node deletion over a fleet of 1, 100 and
// 1000 nodes: one node, and a set of 100 (all of a 100-node fleet), as a
// sweep or an entry's deletion removes them. It logs, for each, the
// transactions, the statements, the tables a statement's plan reads whole
// (EXPLAIN QUERY PLAN) and the writer's hold, and judges nothing: it is the
// measurement ADR 0138 takes before choosing indexes and the chunk a sweep
// deletes at once. It writes a database file and takes about a minute, so it
// runs on request:
//
//	GPUWORKS_TEST_PERF=1 go test -tags tenantguard -count=1 -v -run '^TestNodeDeleteScale$' ./internal/server/store/
func TestNodeDeleteScale(t *testing.T) {
	if os.Getenv("GPUWORKS_TEST_PERF") != "1" {
		t.Skip("measures node deletion on a database file; set GPUWORKS_TEST_PERF=1 to run (full command in the test's doc comment)")
	}
	for _, c := range []struct{ fleet, deleted int }{{1, 1}, {100, 1}, {100, 100}, {1000, 1}, {1000, 100}} {
		t.Run(fmt.Sprintf("fleet%d_delete%d", c.fleet, c.deleted), func(t *testing.T) {
			t.Log(measureNodeDelete(t, c.fleet, c.deleted))
		})
	}
}
