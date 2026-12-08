package inferenceapi

import (
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// hostileServedName is a served name deployment validation lets through
// (only control characters are refused) that a shell would act on if a
// snippet left it unquoted or inside double quotes.
const hostileServedName = "m$(touch pwned-dollar)`touch pwned-tick`\"q'x y/z"

// The curl snippet of every operation is shell a reader pastes as it is, so
// a served name in it is data: running the snippet - its request, form
// fields and follow-ups - starts no command the name spells, and every
// argument carrying the name carries it intact (JSON body, form field, or
// the model query of the URL, which decodes back to the name). Python's
// WebSocket URL carries the same query.
func TestCurlExampleKeepsTheServedNameData(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh to run the snippet")
	}
	at, err := ParseExampleBaseURL("https://gpu.example.com:8443")
	if err != nil {
		t.Fatal(err)
	}
	for _, definition := range Definitions() {
		for label, build := range map[string]func() (Example, error){
			"environment": func() (Example, error) { return BuildExample(Operation{Type: definition.Type}, hostileServedName) },
			"base_url": func() (Example, error) {
				return BuildExampleAt(Operation{Type: definition.Type}, hostileServedName, at)
			},
		} {
			example, err := build()
			if err != nil {
				t.Fatalf("%s %s: %v", definition.Type, label, err)
			}
			dir := t.TempDir()
			script := "curl() { for a in \"$@\"; do printf 'ARG %s\\n' \"$a\"; done; }\n" +
				"websocat() { curl \"$@\"; }\n" +
				"GPUWORKS_URL=https://env.example.com GPUWORKS_WS_URL=wss://env.example.com GPUWORKS_API_KEY=key\n" +
				example.Curl + "\n"
			cmd := exec.Command(shell, "-c", script)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s %s: snippet failed: %v\n%s\n--- snippet\n%s", definition.Type, label, err, out, example.Curl)
			}
			if entries, _ := os.ReadDir(dir); len(entries) > 0 {
				t.Errorf("%s %s: the served name ran a command (%s left behind)\n--- snippet\n%s", definition.Type, label, entries[0].Name(), example.Curl)
				continue
			}
			carried := 0
			for _, line := range strings.Split(string(out), "\n") {
				arg, ok := strings.CutPrefix(line, "ARG ")
				if !ok {
					continue
				}
				if u, err := url.Parse(arg); err == nil && u.Host != "" {
					if u.RawQuery == "" {
						continue
					}
					if got := u.Query().Get("model"); got != hostileServedName {
						t.Fatalf("%s %s: URL %q names model %q, want %q", definition.Type, label, arg, got, hostileServedName)
					}
					carried++
					continue
				}
				var body map[string]any
				if json.Unmarshal([]byte(arg), &body) == nil {
					if body["model"] != hostileServedName {
						t.Fatalf("%s %s: body names model %v, want %q", definition.Type, label, body["model"], hostileServedName)
					}
					carried++
					continue
				}
				if value, ok := strings.CutPrefix(arg, "model="); ok {
					if value != hostileServedName {
						t.Fatalf("%s %s: form names model %q, want %q", definition.Type, label, value, hostileServedName)
					}
					carried++
				}
			}
			if carried == 0 {
				t.Fatalf("%s %s: no argument carries the served name\n%s\n--- snippet\n%s", definition.Type, label, out, example.Curl)
			}
		}
	}

	realtime, err := BuildExampleAt(Operation{Type: OperationRealtime}, hostileServedName, at)
	if err != nil {
		t.Fatal(err)
	}
	query := ""
	for _, line := range strings.Split(realtime.Python, "\n") {
		if rest, ok := strings.CutPrefix(line, `url = "wss://gpu.example.com:8443" + `); ok {
			query, err = strconv.Unquote(rest)
			if err != nil {
				t.Fatalf("realtime python URL %q: %v", rest, err)
			}
		}
	}
	u, err := url.Parse("wss://gpu.example.com:8443" + query)
	if err != nil || u.Path != "/v1/realtime" || u.Query().Get("model") != hostileServedName {
		t.Fatalf("realtime python URL %q does not name model %q (err %v):\n%s", query, hostileServedName, err, realtime.Python)
	}
}
