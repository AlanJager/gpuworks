package nerdctl

import (
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
)

// nerdctl uses the same exit status for missing images or containers and
// other CLI failures. These helpers are the single place that
// reads that output; callers turn the answer into a return value or
// runtime.ErrImageNotFound right where the CLI ran.

// cliAnswered reports whether err is nerdctl having run and exited non-zero.
// A binary that could not be executed fails with "executable file not found",
// which must never read as "the container is not there".
func cliAnswered(err error) bool {
	var exitErr *exec.ExitError
	return err != nil && errors.As(err, &exitErr)
}

// cliPermissionDenied reports whether nerdctl output says containerd refused
// the agent ("permission denied" on the containerd socket, "operation not
// permitted" for a rootless namespace it may not enter).
func cliPermissionDenied(out string) bool {
	text := strings.ToLower(out)
	return strings.Contains(text, "permission denied") || strings.Contains(text, "operation not permitted")
}

// cliNoSuchImage reports whether nerdctl output says the image is absent
// ("no such image: org/model:v1", or "no such image or container: ..." from
// the generic inspect).
func cliNoSuchImage(out string) bool {
	text := strings.ToLower(out)
	return strings.Contains(text, "no such image:") || strings.Contains(text, "no such image or container:")
}

// cliNoSuchContainer reports whether nerdctl output says the container is
// absent: "no such container: abc" from rm, "no such object" / "... not
// found" from inspect.
func cliNoSuchContainer(out string) bool {
	text := strings.ToLower(out)
	return strings.Contains(text, "no such container") || strings.Contains(text, "no such object") || strings.Contains(text, "not found")
}

// A warning alone does not imply absence. If the config blob is missing,
// Docker-compatible inspect can exit zero with a warning and an empty Id.
func cliImageHasID(out []byte) bool {
	var images []struct {
		ID string `json:"Id"`
	}
	return json.Unmarshal(out, &images) == nil && len(images) == 1 && images[0].ID != ""
}

// Go runtime panics print a separate line on stderr, even with the stack
// disabled. An exit code alone cannot distinguish it from a CLI error.
func cliRuntimePanic(stderr string) bool {
	for line := range strings.SplitSeq(stderr, "\n") {
		if strings.HasPrefix(line, "panic: runtime error:") {
			return true
		}
	}
	return false
}
