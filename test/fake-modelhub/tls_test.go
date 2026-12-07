package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/modelfetch"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/pkg/modelrepo"
)

// startTLSHub serves a seeded, private hub over https with a certificate the
// cert command issues, LFS files on a second https listener, and returns a
// client that trusts only the CA the command wrote: what a host gets by
// adding ca.pem to its trust store.
func startTLSHub(t *testing.T) (*httptest.Server, *hub, *http.Client) {
	t.Helper()
	root := t.TempDir()
	if _, err := seed(root); err != nil {
		t.Fatal(err)
	}
	repos, err := loadRepositories(root)
	if err != nil {
		t.Fatal(err)
	}
	certs := t.TempDir()
	var out bytes.Buffer
	if err := run([]string{"cert", "--dir", certs, "--hosts", "localhost,127.0.0.1"}, &out); err != nil {
		t.Fatal(err)
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(certs, certFile), filepath.Join(certs, keyFile))
	if err != nil {
		t.Fatal(err)
	}
	h := &hub{repos: repos, tokens: map[string]bool{"hf_valid": true}, private: true}
	start := func() *httptest.Server {
		srv := httptest.NewUnstartedServer(h)
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
		srv.StartTLS()
		t.Cleanup(srv.Close)
		return srv
	}
	srv := start()
	h.lfsBase = start().URL
	caPEM, err := os.ReadFile(filepath.Join(certs, caCertFile))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("ca.pem holds no certificate")
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	t.Cleanup(client.CloseIdleConnections)
	return srv, h, client
}

// The platform sends a stored Hugging Face token only over https, to the
// login's own host. Over the hub's TLS the token check, registration and
// download all carry it, and a private repository answers only with it; the
// same calls without the login are refused as the Hub refuses them.
func TestTokenPathOverTLS(t *testing.T) {
	srv, h, client := startTLSHub(t)
	host := strings.TrimPrefix(srv.URL, "https://")
	logins := []modelrepo.Login{{Host: host, Secret: "hf_valid"}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// The credential test of /api/v1/pull/credentials/{id}/test.
	if err := modelmeta.CheckHubToken(ctx, client, host, "hf_valid"); err != nil {
		t.Fatalf("a valid token: %v", err)
	}
	if err := modelmeta.CheckHubToken(ctx, client, host, "hf_wrong"); !errors.Is(err, modelmeta.ErrTokenRejected) {
		t.Fatalf("a wrong token = %v, want ErrTokenRejected", err)
	}

	// Registration: anonymous is denied, with the login it resolves.
	meta, err := modelmeta.FetchFrom(ctx, modelrepo.SourceHF, DefaultRepo, "", "", []string{srv.URL}, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Answer.Outcome != modelmeta.OutcomeDenied || meta.Answer.Status != http.StatusUnauthorized {
		t.Fatalf("anonymous registration of a private repository = %+v, want denied 401", meta.Answer)
	}
	meta, err = modelmeta.FetchFrom(ctx, modelrepo.SourceHF, DefaultRepo, "", "", []string{srv.URL}, client, logins)
	if err != nil {
		t.Fatal(err)
	}
	repo := h.repos[DefaultRepo]
	if meta.Arch != "Qwen3ForCausalLM" || meta.ResolvedRevision != repo.Commit {
		t.Fatalf("registration with the login = arch %q revision %q (answer %+v), want Qwen3ForCausalLM %s", meta.Arch, meta.ResolvedRevision, meta.Answer, repo.Commit)
	}

	// Download: the agent's fetch lists and fetches a weight through the
	// redirect to the LFS listener, with the login; without it the listing
	// is refused.
	fetch := func(logins []modelrepo.Login) (*modelfetch.Fetcher, error) {
		return modelfetch.New(modelfetch.Config{
			Source: modelrepo.SourceHF, Repo: DefaultRepo,
			Candidates: []proto.ModelFetchCandidate{{Base: srv.URL}},
			Client:     func(string) (*http.Client, error) { return client, nil },
			Retry:      modelfetch.RetryPolicy{MaxAttempts: 1, LastAttempts: 1, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond},
			Logins:     logins,
		})
	}
	anonymous, err := fetch(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := anonymous.List(ctx, repo.Commit); err == nil {
		t.Fatal("an anonymous listing of a private repository succeeded")
	}
	fetcher, err := fetch(logins)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fetcher.List(ctx, repo.Commit); err != nil {
		t.Fatalf("listing with the login: %v", err)
	}
	shard := repo.byPath["model-00001-of-00002.safetensors"]
	dest := filepath.Join(t.TempDir(), "shard.safetensors")
	if err := fetcher.Fetch(ctx, modelfetch.File{Path: shard.Path, Revision: repo.Commit, Dest: dest, Concurrency: 2}, nil); err != nil {
		t.Fatalf("fetch with the login: %v", err)
	}
	if got := sha256File(t, dest); got != shard.SHA256 {
		t.Fatalf("downloaded sha256 %s, want %s", got, shard.SHA256)
	}

	// A host that has not trusted the CA cannot reach the hub at all.
	untrusted := &http.Client{Transport: &http.Transport{}}
	defer untrusted.CloseIdleConnections()
	var unknownAuthority x509.UnknownAuthorityError
	if _, err := untrusted.Get(srv.URL + "/api/models/" + DefaultRepo); !errors.As(err, &unknownAuthority) {
		t.Fatalf("a client without ca.pem = %v, want an unknown-authority error", err)
	}
}

// whoami-v2 in the Hub's shapes, and a private repository's anonymous answer
// is a missing repository's.
func TestWhoamiAndPrivateAnswers(t *testing.T) {
	srv, _, client := startTLSHub(t)
	for _, tc := range []struct {
		path, auth string
		status     int
		body       string
	}{
		{"/api/whoami-v2", "", 401, `{"error":"Invalid username or password."}`},
		{"/api/whoami-v2", "Bearer hf_wrong", 401, `{"error":"Invalid credentials in Authorization header"}`},
		{"/api/whoami-v2", "Basic aGY6aGY=", 401, `{"error":"Invalid credentials in Authorization header"}`},
		{"/api/models/" + DefaultRepo, "", 401, `{"error":"Invalid username or password."}`},
		{"/" + DefaultRepo + "/resolve/main/config.json", "", 401, `{"error":"Invalid username or password."}`},
	} {
		header := map[string]string{}
		if tc.auth != "" {
			header["Authorization"] = tc.auth
		}
		resp, body := get(t, client, http.MethodGet, srv.URL+tc.path, header)
		if resp.StatusCode != tc.status || string(body) != tc.body {
			t.Fatalf("%s (%q) = %d %s, want %d %s", tc.path, tc.auth, resp.StatusCode, body, tc.status, tc.body)
		}
	}
	resp, body := get(t, client, http.MethodGet, srv.URL+"/api/whoami-v2", map[string]string{"Authorization": "Bearer hf_valid"})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"type":"user"`) || !strings.Contains(string(body), `"name":"fake-user"`) {
		t.Fatalf("whoami with a valid token = %d %s", resp.StatusCode, body)
	}
}

// The cert command keeps one CA across runs, so a host that trusts ca.pem
// once trusts a certificate issued later for another host; a directory with
// half a CA is refused rather than replaced.
func TestCertKeepsItsCA(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	if _, err := issueCert(dir, []string{"hub-a.test"}, now); err != nil {
		t.Fatal(err)
	}
	ca, _ := os.ReadFile(filepath.Join(dir, caCertFile))
	if _, err := issueCert(dir, []string{"hub-b.test", "192.0.2.10"}, now); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(filepath.Join(dir, caCertFile)); !bytes.Equal(ca, again) {
		t.Fatal("a second cert run replaced the CA")
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	leafPEM, _ := os.ReadFile(filepath.Join(dir, certFile))
	leaf, err := parsePEM(leafPEM, "CERTIFICATE", x509.ParseCertificate)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"hub-b.test", "192.0.2.10"} {
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: pool}); err != nil {
			t.Fatalf("certificate for %s: %v", name, err)
		}
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "hub-a.test", Roots: pool}); err == nil {
		t.Fatal("the new certificate also names hub-a.test")
	}
	if info, err := os.Stat(filepath.Join(dir, keyFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key.pem = %v %v, want mode 0600", info, err)
	}

	half := t.TempDir()
	if err := os.WriteFile(filepath.Join(half, caCertFile), ca, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := issueCert(half, []string{"hub.test"}, now); err == nil || !strings.Contains(err.Error(), "or neither") {
		t.Fatalf("a directory with ca.pem but no key = %v, want it refused", err)
	}

	var out bytes.Buffer
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"cert", "--dir", dir}, "--hosts are required"},
		{[]string{"serve", "--root", "x", "--tls-cert", "c.pem"}, "go together"},
		{[]string{"serve", "--root", "x", "--private"}, "needs --tokens"},
	} {
		if err := run(tc.args, &out); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("run %v = %v, want an error about %q", tc.args, err, tc.want)
		}
	}
}
