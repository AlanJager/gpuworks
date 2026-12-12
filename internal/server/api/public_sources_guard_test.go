package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/community"
)

// errPublicSourceInTest is what a request to a public source fails with in
// this package's tests: nothing leaves the machine.
var errPublicSourceInTest = errors.New("a test asked a public source; give its Deps an Outside that reads a local fixture (newTestChannel, a community browser over a test registry)")

// publicSourceRecorder stands where the transport of the sources a Deps
// with no Outside falls back to would be: the community edition's release
// channel and the community registries. It refuses every request and keeps
// its address, so the package fails with the addresses instead of a test's
// answer depending on the network (go test ./... is offline and repeatable).
type publicSourceRecorder struct {
	mu   sync.Mutex
	urls []string
}

func (r *publicSourceRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	asked := req.Method + " " + req.URL.String()
	r.mu.Lock()
	r.urls = append(r.urls, asked)
	r.mu.Unlock()
	if r == publicSources {
		// Under -v this line follows the === RUN of the test that asked.
		fmt.Fprintln(os.Stderr, "public source asked by a test:", asked)
	}
	return nil, errPublicSourceInTest
}

// requested is every refused request, sorted.
func (r *publicSourceRecorder) requested() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]string(nil), r.urls...)
	sort.Strings(out)
	return out
}

// channel is the community edition's channel client (the built-in sources
// and keys, as OutsideSources.channel falls back to) over the recorder.
func (r *publicSourceRecorder) channel() *distribution.Client {
	return distribution.Community().Client(&http.Client{Transport: r})
}

// browser is the default community browser over the recorder.
func (r *publicSourceRecorder) browser() *community.Browser {
	return community.NewBrowser(&http.Client{Transport: r})
}

// publicSources is the recorder every test of this package shares.
var publicSources = &publicSourceRecorder{}

// runWithoutPublicSources runs the package's tests with the default channel
// and the default community browser refusing and recording, and fails the
// package when any test reached one of them, whatever the tests said.
func runWithoutPublicSources(m *testing.M) int {
	defaultChannelClient, defaultCommunityBrowser = publicSources.channel(), publicSources.browser()
	code := m.Run()
	if asked := publicSources.requested(); len(asked) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: tests of this package asked public sources %d time(s); a test must read a local fixture (Deps.Outside):\n  %s\n", len(asked), strings.Join(asked, "\n  "))
		if code == 0 {
			code = 1
		}
	}
	return code
}

// The fallbacks of a Deps with no Outside are the guarded ones for the whole
// test binary: an update check through them asks nobody, fails naming every
// built-in source, and leaves the addresses with the recorder.
func TestDefaultOutsideSourcesAreRefusedAndRecordedInTests(t *testing.T) {
	if defaultChannelClient.HTTP == nil || defaultChannelClient.HTTP.Transport != http.RoundTripper(publicSources) {
		t.Fatal("the default channel client must go through the package's recorder (TestMain)")
	}
	if got := (OutsideSources{}).channel(); got != defaultChannelClient {
		t.Fatal("a Deps with no Outside.Channel must read the guarded default")
	}
	if got := (OutsideSources{}).community(); got != defaultCommunityBrowser {
		t.Fatal("a Deps with no Outside.Community must read the guarded default")
	}

	// A private recorder, so this test's own requests do not fail the package.
	rec := &publicSourceRecorder{}
	_, err := rec.channel().FetchIndex(context.Background(), "stable")
	var sources *distribution.SourcesError
	if !errors.As(err, &sources) || len(sources.Attempts) != len(distribution.DefaultSources) {
		t.Fatalf("an index read through the recorder = %v, want every built-in source refused", err)
	}
	for _, attempt := range sources.Attempts {
		if !errors.Is(attempt.Err, errPublicSourceInTest) {
			t.Fatalf("source %s failed with %v, want the guard's refusal", attempt.Source, attempt.Err)
		}
	}
	asked := rec.requested()
	if len(asked) != len(distribution.DefaultSources) {
		t.Fatalf("recorded %q, want one request per built-in source", asked)
	}
	for i, source := range sortedCopy(distribution.DefaultSources) {
		if !strings.HasPrefix(asked[i], "GET "+source+"/stable/index.json") {
			t.Fatalf("recorded %q, want the index of %s", asked[i], source)
		}
	}

	// The community registries are refused the same way.
	browserRec := &publicSourceRecorder{}
	if _, err := browserRec.browser().Browse(context.Background(), "vllm/vllm-openai", nil); err == nil {
		t.Fatal("a community registry read through the recorder must fail")
	}
	if len(browserRec.requested()) == 0 {
		t.Fatal("the refused registry request must be recorded")
	}
}
