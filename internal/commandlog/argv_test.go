package commandlog

import (
	"bytes"
	"log/slog"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// awkwardArguments are values a deployment's environment or command may hold:
// each must stay one argument however a log shows it.
var awkwardArguments = []string{
	"run", "-e", "A=x y", "-e", `B=it's "q"`, "-e", "C=$HOME `id` $(id)", "-e", "D=line1\nline2",
	"-e", "E=a=b=c", "-e", "F=中文 值", "-e", "G=", "", "tab\there", `back\slash`, "semi;colon|pipe&amp",
	"{{.State.Running}}|{{.State.ExitCode}}", "--flag=plain", "/model:ro",
}

// shellArgv is the vector a POSIX shell reads back from words.
func shellArgv(t *testing.T, words string) []string {
	t.Helper()
	out, err := exec.Command("/bin/sh", "-c", "set -- "+words+"\n"+`for a in "$@"; do printf '%s\0' "$a"; done`).Output()
	if err != nil {
		t.Fatalf("shell could not read %q back: %v", words, err)
	}
	fields := strings.Split(string(out), "\x00")
	return fields[:len(fields)-1]
}

func TestShellWordsReadsBackAsTheSameArguments(t *testing.T) {
	words := ShellWords(awkwardArguments)
	if got := shellArgv(t, words); !slices.Equal(got, awkwardArguments) {
		t.Fatalf("ShellWords(%q) = %q, which a shell reads as %q", awkwardArguments, words, got)
	}
	if got := ShellWords([]string{"-n", "gpuworks", "run", "--name", "gpuworks-1", "/model:ro"}); got != "-n gpuworks run --name gpuworks-1 /model:ro" {
		t.Fatalf("plain words are quoted: %q", got)
	}
	if got := ShellWords(nil); got != "" {
		t.Fatalf("ShellWords(nil) = %q", got)
	}
}

// A text log record is what an operator reads on the node. It must not show
// a value with a space as two arguments: GWKS-597 was filed from such a line.
func TestArgvKeepsArgumentBoundariesInATextLog(t *testing.T) {
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("runtime command", "args", Argv(awkwardArguments))
	line := strings.TrimSpace(buf.String())
	_, value, ok := strings.Cut(line, " args=")
	if !ok {
		t.Fatalf("no args attribute in %q", line)
	}
	words, err := strconv.Unquote(value)
	if err != nil {
		t.Fatalf("args attribute %q is not one quoted text value: %v", value, err)
	}
	if got := shellArgv(t, words); !slices.Equal(got, awkwardArguments) {
		t.Fatalf("logged args %q read back as %q, want %q", words, got, awkwardArguments)
	}
}

func TestArgvIsOneStringInAJSONLog(t *testing.T) {
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("runtime command", "args", Argv([]string{"-e", "A=x y"}))
	if !strings.Contains(buf.String(), `"args":"-e 'A=x y'"`) {
		t.Fatalf("JSON record = %s", buf.String())
	}
}
