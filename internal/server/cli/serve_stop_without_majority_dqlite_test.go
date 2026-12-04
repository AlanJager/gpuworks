//go:build linux && dqlite

package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

const majorityTestPassword = "gpuworks-test-password-2026"

// clusterServeMember is one member of a three-member control plane run as
// `gpuworks serve` processes on loopback addresses.
type clusterServeMember struct {
	name                         string
	data, http, enroll, database string
	server                       *exec.Cmd
	exited                       chan error
	log                          string
}

func newClusterServeMember(t *testing.T, name string) *clusterServeMember {
	t.Helper()
	data := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	return &clusterServeMember{name: name, data: data, http: testport.Address(t), enroll: testport.Address(t), database: testport.Address(t), log: filepath.Join(filepath.Dir(data), "server.log")}
}

func (m *clusterServeMember) cfg() app.Config {
	return app.Config{DataDir: m.data, DBPath: filepath.Join(m.data, "gpuworks.db")}
}

// start runs `gpuworks serve` on the member's data directory.
func (m *clusterServeMember) start(t *testing.T) {
	t.Helper()
	m.server = exec.Command(os.Args[0], "serve", "--data", m.data, "--db", filepath.Join(m.data, "gpuworks.db"), "--addr", m.http, "--log-file", m.log, "--recovery-enabled=false")
	m.server.Env = append(os.Environ(), serveStopChildEnv+"=1", "GPUWORKS_ADMIN_PASSWORD="+majorityTestPassword)
	output, err := os.OpenFile(m.log+".out", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = output.Close() })
	m.server.Stdout, m.server.Stderr = output, output
	if err := m.server.Start(); err != nil {
		t.Fatal(err)
	}
	m.exited = make(chan error, 1)
	server := m.server
	exited := m.exited
	go func() { exited <- server.Wait() }()
	t.Cleanup(func() {
		if server.ProcessState == nil {
			_ = server.Process.Kill()
			<-exited
		}
	})
}

// stop sends SIGTERM and waits at most within for the exit, returning the
// exit and how long it took.
func (m *clusterServeMember) stop(t *testing.T, within time.Duration) (error, time.Duration) {
	t.Helper()
	began := time.Now()
	if err := m.server.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-m.exited:
		return err, time.Since(began)
	case <-time.After(within):
		_ = m.server.Process.Signal(syscall.SIGQUIT)
		select {
		case <-m.exited:
		case <-time.After(5 * time.Second):
		}
		m.dump(t)
		t.Fatalf("%s did not exit within %s of SIGTERM", m.name, within)
		return nil, 0
	}
}

func (m *clusterServeMember) dump(t *testing.T) {
	t.Helper()
	logged, _ := os.ReadFile(m.log)
	output, _ := os.ReadFile(m.log + ".out")
	t.Logf("%s server log:\n%s\n%s output:\n%s", m.name, logged, m.name, output)
}

func (m *clusterServeMember) get(path string) (int, error) {
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Get("http://" + m.http + path)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	return response.StatusCode, nil
}

// await polls until ok holds, failing the test with the member's log after
// bound.
func (m *clusterServeMember) await(t *testing.T, what string, bound time.Duration, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(bound); ; {
		select {
		case err := <-m.exited:
			m.exited <- err
			m.dump(t)
			t.Fatalf("%s exited while waiting for %s: %v", m.name, what, err)
		default:
		}
		if ok() {
			return
		}
		if time.Now().After(deadline) {
			m.dump(t)
			t.Fatalf("%s: %s did not happen within %s", m.name, what, bound)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (m *clusterServeMember) awaitStatus(t *testing.T, path string, want int, bound time.Duration) {
	t.Helper()
	m.await(t, fmt.Sprintf("%s answering %d", path, want), bound, func() bool {
		status, err := m.get(path)
		return err == nil && status == want
	})
}

func (m *clusterServeMember) login(t *testing.T) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": "admin", "password": majorityTestPassword})
	response, err := http.Post("http://"+m.http+"/api/v1/auth/login", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var login struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(response.Body).Decode(&login); err != nil || response.StatusCode != http.StatusOK || login.Token == "" {
		t.Fatalf("login on %s: %d %v", m.name, response.StatusCode, err)
	}
	return login.Token
}

// invite asks the seed's enrollment endpoint for an invitation of joiner.
func (m *clusterServeMember) invite(t *testing.T, token string, joiner *clusterServeMember) dto.ClusterInvitationResponse {
	t.Helper()
	ca, err := os.ReadFile(filepath.Join(m.data, "cluster-enrollment", "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("cluster CA unavailable")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	body, _ := json.Marshal(map[string]any{"valid_for_seconds": 3600, "authorized_enrollment_origin": "https://" + joiner.enroll})
	request, _ := http.NewRequest(http.MethodPost, "https://"+m.enroll+"/api/v1/cluster/invitations", bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var invitation dto.ClusterInvitationResponse
	if err := json.NewDecoder(response.Body).Decode(&invitation); err != nil || response.StatusCode != http.StatusCreated {
		t.Fatalf("invitation for %s: %d %v", joiner.name, response.StatusCode, err)
	}
	return invitation
}

// join runs the join steps of `cluster-join` for m and returns the running
// session, which keeps the member's database node up until it serves.
func (m *clusterServeMember) join(t *testing.T, ctx context.Context, invitation dto.ClusterInvitationResponse) *app.ClusterRaftSession {
	t.Helper()
	token := filepath.Join(filepath.Dir(m.data), "invite.token")
	if err := os.WriteFile(token, []byte(invitation.Token), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := m.cfg()
	target := app.ClusterJoinTarget{ClusterID: invitation.ClusterID, CAFingerprint: invitation.CAFingerprint, Protocol: invitation.Protocol,
		EnrollmentURL: invitation.EnrollmentURL, EnrollmentOrigin: "https://" + m.enroll, EnrollmentListen: m.enroll, Address: m.database}
	steps := []struct {
		name string
		run  func() error
	}{
		{"prepare", func() error { _, err := app.PrepareClusterJoin(ctx, cfg, target); return err }},
		{"materials", func() error { _, err := app.ReceiveClusterMaterials(ctx, cfg, target, invitation.Token); return err }},
		{"transport policy", func() error { return app.ReceiveClusterTransportPolicy(ctx, cfg, target) }},
		{"catalog", func() error { return app.ReceiveClusterCatalog(ctx, cfg, target) }},
		{"transport", func() error { return app.VerifyClusterJoinTransport(ctx, cfg, target) }},
		{"origin", func() error { return app.RegisterClusterJoinOrigin(ctx, cfg, target) }},
	}
	for _, step := range steps {
		if err := step.run(); err != nil {
			t.Fatalf("%s join %s: %v", m.name, step.name, err)
		}
	}
	session, _, err := app.JoinCluster(ctx, cfg, target)
	if err != nil {
		t.Fatalf("%s join: %v", m.name, err)
	}
	return session
}

// requireServeDatabaseHelper skips without the database helper, and fails
// without it under GPUWORKS_TEST_STRICT=1.
func requireServeDatabaseHelper(t *testing.T) {
	t.Helper()
	if path := os.Getenv(cluster.HelperBinaryEnv); path != "" {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return
		}
	}
	if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
		t.Fatalf("%s must name the gpuworks-dqlite executable", cluster.HelperBinaryEnv)
	}
	t.Skipf("%s does not name the gpuworks-dqlite executable", cluster.HelperBinaryEnv)
}

// newThreeMemberServeCluster installs three members the way the cluster
// installation does (seed, invitations, joins, the seed's second start) and
// waits until each one serves business.
func newThreeMemberServeCluster(t *testing.T) []*clusterServeMember {
	t.Helper()
	requireServeDatabaseHelper(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	members := []*clusterServeMember{newClusterServeMember(t, "seed"), newClusterServeMember(t, "second"), newClusterServeMember(t, "third")}
	seed := members[0]
	seed.start(t)
	seed.awaitStatus(t, "/healthz", http.StatusOK, 2*time.Minute)
	if err, _ := seed.stop(t, time.Minute); err != nil {
		seed.dump(t)
		t.Fatalf("the single member stopped with %v", err)
	}
	if _, err := app.InitializeEnrollment(ctx, seed.cfg(), seed.enroll, "https://"+seed.enroll); err != nil {
		t.Fatal(err)
	}
	if _, err := app.ActivateDatabaseAddress(ctx, seed.cfg(), seed.database); err != nil {
		t.Fatal(err)
	}
	seed.start(t)
	seed.awaitStatus(t, "/api/v1/readyz", http.StatusOK, 2*time.Minute)
	token := seed.login(t)
	var sessions []*app.ClusterRaftSession
	for _, joiner := range members[1:] {
		sessions = append(sessions, joiner.join(t, ctx, seed.invite(t, token, joiner)))
	}
	for i, joiner := range members[1:] {
		if err := sessions[i].Close(); err != nil {
			t.Fatalf("closing %s's join: %v", joiner.name, err)
		}
		joiner.start(t)
	}
	// The seed opened its database as a single member; it is a member like
	// the others from its next start.
	if err, _ := seed.stop(t, time.Minute); err != nil {
		seed.dump(t)
		t.Fatalf("the seed stopped with %v", err)
	}
	seed.start(t)
	for _, m := range members {
		m.awaitStatus(t, "/api/v1/readyz", http.StatusOK, 3*time.Minute)
	}
	return members
}

// stopBudget is the server unit's TimeoutStopSec less the helper's own stop
// wait: a requested stop must reach the helper's stop with time left for it.
const stopBudget = 15 * time.Second

// A member asked to stop after the other two are gone, so with no majority
// left, ends its own shutdown and exits 0 within the unit's stop
// budget, its database helper stopped by the server rather than killed
// (GWKS-710). It used to wait on replicated writes that cannot commit, exit
// 1 after 15.5 s, and leave the helper for systemd to SIGKILL.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags=dqlite,nosqlite3 ./internal/server/cli -count=1 -run '^TestServeStopWithoutAMajority'
func TestServeStopWithoutAMajorityExitsCleanly(t *testing.T) {
	members := newThreeMemberServeCluster(t)
	// The seed leads the database it bootstrapped; it is stopped last, as on
	// the hosts. One member stops in order. The other is lost abruptly, as a
	// host that fails is: the seed's business generation is then still
	// running when the seed is asked to stop, so the stop itself has
	// replicated writes to make (pushed state writes its high-water mark on
	// every shutdown) and no majority to commit them. Had the last two
	// stopped in order, the seed's generation could close and drain while a
	// majority still existed, and its stop would have nothing left to write
	// and prove nothing (on code without the stop deadline such a stop
	// exits 0 in tens of milliseconds about half the time).
	second, third, last := members[1], members[2], members[0]
	if err, took := second.stop(t, time.Minute); err != nil {
		second.dump(t)
		t.Fatalf("%s stopped with a majority left exited %v after %s", second.name, err, took)
	}
	if err := third.server.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-third.exited:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not exit on SIGKILL", third.name)
	}
	if status, err := last.get("/api/v1/readyz"); err != nil || status != http.StatusOK {
		t.Logf("readyz of the last member when it is stopped: %d %v", status, err)
	}
	err, took := last.stop(t, 40*time.Second)
	logged, _ := os.ReadFile(last.log)
	var exit *exec.ExitError
	if err != nil {
		last.dump(t)
		if errors.As(err, &exit) {
			t.Fatalf("the member stopped without a majority exited %d after %s, want 0", exit.ExitCode(), took)
		}
		t.Fatalf("the member stopped without a majority: %v after %s", err, took)
	}
	if took > stopBudget {
		t.Logf("server log:\n%s", logged)
		t.Fatalf("the member stopped without a majority took %s, want at most %s", took, stopBudget)
	}
	stopped := false
	for _, line := range strings.Split(string(logged), "\n") {
		if strings.Contains(line, `msg="database node stopped"`) && strings.Contains(line, "exit=interrupt") {
			stopped = true
		}
	}
	if !stopped {
		t.Fatalf("no record of the server stopping its database helper on the interrupt:\n%s", logged)
	}
	// The stop had writes to make and gave at least one up for want of a
	// leader, never sent or lost on its commit (pushed state's last commit is
	// often the one already on the leader when it steps down): without that,
	// a fast exit proves nothing about the deadline.
	if given := writesGivenUp(string(logged)); given == 0 {
		t.Fatalf("the stop without a majority gave no write up, or logged no summary:\n%s", logged)
	}
	// The member stopped in order while a majority existed gave nothing up.
	if orderly, _ := os.ReadFile(second.log); strings.Contains(string(orderly), "of the stopping member") || strings.Contains(string(orderly), "gave up database calls") {
		t.Fatalf("%s, stopped with a majority, gave up database calls:\n%s", second.name, orderly)
	}
	t.Logf("the member stopped without a majority exited 0 after %s", took)
}

// writesGivenUp is the number of writes the stop's summary line says it gave
// up, never sent or with an unknown outcome; zero without the line.
func writesGivenUp(logged string) int {
	for _, line := range strings.Split(logged, "\n") {
		if !strings.Contains(line, `msg="the stopping member gave up database calls`) {
			continue
		}
		var notSent, unknown int
		for _, field := range strings.Fields(line) {
			if v, ok := strings.CutPrefix(field, "writes_not_sent="); ok {
				notSent, _ = strconv.Atoi(v)
			}
			if v, ok := strings.CutPrefix(field, "writes_outcome_unknown="); ok {
				unknown, _ = strconv.Atoi(v)
			}
		}
		return notSent + unknown
	}
	return 0
}
