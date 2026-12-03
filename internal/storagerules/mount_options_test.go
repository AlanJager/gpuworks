package storagerules

import (
	"strings"
	"testing"
)

// The defaults the agent's mount command gets, in the one place both ends
// read them: the agent passes the result to mount -o, the server compares a
// node's report against it (ADR 0116 decision 1).
func TestEffectiveMountOptions(t *testing.T) {
	for in, want := range map[string]string{
		"":                   "rw,noatime",
		"vers=4.1":           "rw,vers=4.1,noatime",
		"vers=4.2":           "rw,vers=4.2,noatime",
		"ro":                 "ro,noatime",
		"ro,vers=3":          "ro,vers=3,noatime",
		"rw,relatime":        "rw,relatime",
		"atime,hard":         "rw,atime,hard",
		"strictatime,vers=4": "rw,strictatime,vers=4",
		"noatime,rw":         "noatime,rw",
		"rw,rw,noatime":      "rw,noatime",
		" vers=4.1 , hard ":  "rw,vers=4.1,hard,noatime",
	} {
		got, err := EffectiveMountOptions(in)
		if err != nil || got != want {
			t.Errorf("EffectiveMountOptions(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := EffectiveMountOptions("bogus"); err == nil {
		t.Error("invalid options must be rejected")
	}
}

// A storage's options are at most MaxMountOptionsLen long, the size of the
// storages column; the defaults add at most MaxEffectiveMountOptionsLen -
// MaxMountOptionsLen, which the node state column leaves room for.
func TestMountOptionsLength(t *testing.T) {
	exact := "clientaddr=" + strings.Repeat("a", MaxMountOptionsLen-len("clientaddr="))
	if _, err := ValidateMountOptions(exact); err != nil {
		t.Fatalf("options of %d characters refused: %v", len(exact), err)
	}
	if _, err := ValidateMountOptions(exact + "a"); err == nil {
		t.Fatalf("options of %d characters accepted, the limit is %d", len(exact)+1, MaxMountOptionsLen)
	}
	effective, err := EffectiveMountOptions(exact)
	if err != nil || len(effective) != MaxEffectiveMountOptionsLen {
		t.Fatalf("effective options of the longest storage options are %d long (%v), want %d", len(effective), err, MaxEffectiveMountOptionsLen)
	}
}
