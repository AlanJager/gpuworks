package nerdctl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/commandlog"
)

// Keep diagnostics apart from the image data, which can contain environment
// values. Only stderr can describe a CLI crash.
func (d *Driver) imageInspectOutput(ctx context.Context, options ...string) ([]byte, string, error) {
	args := append([]string{"-n", d.ns, "image", "inspect"}, options...)
	slog.Debug("runtime command", "runtime", "nerdctl", "args", commandlog.Argv(args))
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, "nerdctl", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	return out, strings.TrimSpace(stderr.String()), err
}

// Docker-compatible inspect can panic converting a missing history date.
// It can also report a named pin missing when only a tag holds that target.
// Do not turn permission, connection or cancellation failures into misses.
func (d *Driver) checkImageFailure(ctx context.Context, image, stdout, stderr string, err error) (bool, error) {
	if !cliRuntimePanic(stderr) {
		if !cliNoSuchImage(stderr) && !cliNoSuchImage(stdout) {
			return false, fmt.Errorf("nerdctl image inspect: %w: %s", err, tailOutput(stderr, 400))
		}
		if imagePin(image) == "" {
			return false, nil
		}
	}
	local, retryErr := d.nativeImage(ctx, image)
	if errors.Is(retryErr, runtime.ErrImageNotFound) {
		return false, nil
	}
	if retryErr != nil {
		return false, retryErr
	}
	return local.exact || d.runsContainers, nil
}

func imagePin(ref string) string {
	name, digest, ok := strings.Cut(ref, "@")
	if !ok || name == "" || !runtime.IsImageID(digest) {
		return ""
	}
	return digest
}

type localImage struct {
	target string
	exact  bool
}

// Native inspect may list every alias of a target, including other registries.
// Look up pins by their target (also works on nerdctl 1.x), then check the
// requested repository before using an alias. The config ID is not a run ID.
func (d *Driver) nativeImage(ctx context.Context, image string) (localImage, error) {
	pin := imagePin(image)
	lookup := image
	if pin != "" {
		lookup = pin
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, stderr, err := d.imageInspectOutput(ctx, "--mode=native", "--format",
		"{{.Image.Name}} {{.Image.Target.Digest}} {{.ImageConfigDesc.Digest}}", lookup)
	if ctx.Err() != nil {
		return localImage{}, ctx.Err()
	}
	if err != nil {
		if cliAnswered(err) && cliNoSuchImage(stderr) {
			return localImage{}, runtime.ErrImageNotFound
		}
		return localImage{}, fmt.Errorf("nerdctl native image inspect: %w: %s", err, tailOutput(stderr, 400))
	}
	rows := splitOutputLines(string(out))
	if len(rows) == 0 {
		if stderr != "" {
			return localImage{}, fmt.Errorf("nerdctl native image inspect: %s", tailOutput(stderr, 400))
		}
		return localImage{}, runtime.ErrImageNotFound
	}
	return matchLocalImage(rows, image, pin)
}

func matchLocalImage(rows []string, image, pin string) (localImage, error) {
	var found localImage
	want := runtime.CanonicalImageRef(image)
	base, _, _ := strings.Cut(want, "@")
	for _, row := range rows {
		fields := strings.Fields(row)
		if len(fields) != 3 {
			return localImage{}, fmt.Errorf("nerdctl native image inspect: expected name, target and config digests, got %d fields", len(fields))
		}
		if !runtime.ValidImageDigest(fields[1]) || !runtime.ValidImageDigest(fields[2]) {
			return localImage{}, fmt.Errorf("nerdctl native image inspect: invalid digest (target %d bytes, config %d bytes)", len(fields[1]), len(fields[2]))
		}
		name, target := runtime.CanonicalImageRef(fields[0]), fields[1]
		if (pin != "" && target != pin) || (found.target != "" && found.target != target) {
			return localImage{}, fmt.Errorf("nerdctl returned a different target digest for %s", image)
		}
		_, encoded, _ := strings.Cut(target, ":")
		if name == want || image == target || (image != "" && strings.HasPrefix(encoded, image)) {
			found = localImage{target: target, exact: true}
		} else if pin != "" && (name == base || strings.HasPrefix(name, base+":")) {
			found.target = target
		}
	}
	if found.target == "" {
		return localImage{}, runtime.ErrImageNotFound
	}
	return found, nil
}

// Resolve before starting a container. Retrying run after a CLI error could
// start a second workload. Leave the original pull policy intact on a miss.
func (d *Driver) prepareRunImage(ctx context.Context, spec runtime.WorkloadSpec) runtime.WorkloadSpec {
	var local localImage
	var err error
	if imagePin(spec.Image) != "" {
		local, err = d.nativeImage(ctx, spec.Image)
	} else {
		_, local.target, err = d.inspectImage(ctx, spec.Image)
		local.exact = true
	}
	if err != nil {
		slog.Warn("cannot record container image identity", "runtime", "nerdctl", "image", spec.Image, "err", err)
		return spec
	}
	spec.DockerArgs = append(slices.Clone(spec.DockerArgs), "--label", imageTargetLabel+"="+local.target)
	if !local.exact {
		useLocalTarget(&spec, local.target)
	}
	return spec
}

// The inspection only verifies the host platform. Keep explicit platform
// and pull overrides. Never let a removed target turn into a registry pull
// of a bare digest.
func useLocalTarget(spec *runtime.WorkloadSpec, target string) {
	localOnly := false
	for i, arg := range spec.DockerArgs {
		key, value, inline := strings.Cut(arg, "=")
		switch key {
		case "--platform":
			return
		case "--pull":
			if !inline && i+1 < len(spec.DockerArgs) {
				value = spec.DockerArgs[i+1]
			}
			if value != "never" {
				return
			}
			localOnly = true
		}
	}
	spec.Image = target
	if !localOnly {
		spec.DockerArgs = append(spec.DockerArgs, "--pull=never")
	}
}
