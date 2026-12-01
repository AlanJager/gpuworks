package proto

import (
	"encoding/json"
	"strings"
	"testing"
)

// server_url rides in the hello; agents the server dials, and agents that
// predate it, send none and the key is omitted.
func TestHelloServerURLWireJSON(t *testing.T) {
	raw, err := json.Marshal(Hello{ProtoMin: 1, ProtoMax: 2, Version: "v1", ServerURL: "http://172.18.30.154:8800"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"proto_min":1,"proto_max":2,"version":"v1","server_url":"http://172.18.30.154:8800"}`
	if string(raw) != want {
		t.Fatalf("wire = %s, want %s", raw, want)
	}
	raw, _ = json.Marshal(Hello{ProtoMin: 1, ProtoMax: 2, Version: "v1"})
	if strings.Contains(string(raw), "server_url") {
		t.Fatalf("empty server_url was not omitted: %s", raw)
	}
	var got Hello
	if err := json.Unmarshal([]byte(want), &got); err != nil || got.ServerURL != "http://172.18.30.154:8800" {
		t.Fatalf("round trip = %+v, %v", got, err)
	}
	var old Hello
	if err := json.Unmarshal([]byte(`{"proto_min":1,"proto_max":2,"version":"old"}`), &old); err != nil || old.ServerURL != "" {
		t.Fatalf("old hello = %+v, %v", old, err)
	}
}

func TestNormalizeServerURL(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"http://172.18.30.154:8800", "http://172.18.30.154:8800"},
		{"  https://gw.example.com/  \n", "https://gw.example.com"},
		{"https://gw.example.com/route=prefix/", "https://gw.example.com/route=prefix"},
		{"HTTP://GW:8800", "HTTP://GW:8800"},
		{"http://[fd00::1]:8800", "http://[fd00::1]:8800"},
		{"", ""},
		{"   ", ""},
		{"gw:8800", ""},
		{"ftp://gw", ""},
		{"http://", ""},
		{"http://user:secret@gw:8800", ""},
		{"http://gw:8800/?token=x", ""},
		{"http://gw:8800/?", ""},
		{"http://gw:8800/#frag", ""},
		{"http://gw 8800", ""},
		{"http://gw:8800/a\nb", ""},
		{"http://" + strings.Repeat("a", MaxServerURLLen), ""},
	} {
		if got := NormalizeServerURL(tc.raw); got != tc.want {
			t.Errorf("NormalizeServerURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}
