package nerdctl

import (
	"context"
	"errors"
	"testing"
)

func TestImageExistsDistinguishesMissingFromRuntimeFailure(t *testing.T) {
	// Missing tag response captured on nerdctl 1.7.6 with stderr redirected.
	const missing = `printf '%s\n' 'level=fatal msg="1 errors:\nno such image: org/model:v1"' >&2; exit 1`
	// On containerd 2.3.3, deleting a test config blob leaves nerdctl
	// 1.7.6, 2.0.4 and 2.4.4 printing an empty Id with exit status 0.
	const warn = `echo 'level=warning msg="failed to inspect image config"' >&2; `
	const present = `echo '[{"Id":"` + testImageDigest + `"}]'`
	for _, tc := range []struct {
		name, body       string
		present, failure bool
	}{
		{"present", present, true, false},
		{"valid image with warning", "echo 'level=warning msg=unrelated' >&2; " + present, true, false},
		{"unreadable config", warn + `echo '[{"Id":""}]'`, false, true},
		{"unrelated panic", "echo 'panic: unrelated test panic' >&2; exit 2", false, true},
		{"missing", missing, false, false},
		{"warning plus missing", "echo 'level=warning msg=unrelated' >&2; " + missing, false, false},
		{"permission", "echo 'permission denied' >&2; exit 1", false, true},
		{"daemon", "echo 'cannot connect to runtime daemon' >&2; exit 1", false, true},
		{"non-panic exit 2", "exit 2", false, true},
		{"panic mentioned in a log", "echo 'level=fatal msg=\"panic: failed\"' >&2; exit 1", false, true},
		{"empty failure", "exit 1", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installFakeNerdctl(t, `if [ "$5" = --mode=native ]; then echo 'docker.io/org/model:v1 `+testTargetDigest+` `+testImageDigest+`'; exit 0; fi
`+tc.body)
			got, err := New().ImageExists(context.Background(), "org/model:v1")
			if got != tc.present || (err != nil) != tc.failure {
				t.Fatalf("exists=%v err=%v", got, err)
			}
		})
	}
	t.Run("canceled", func(t *testing.T) {
		installFakeNerdctl(t, "exit 0")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, err := New().ImageExists(ctx, "org/model:v1")
		if got || !errors.Is(err, context.Canceled) {
			t.Fatalf("exists=%v err=%v", got, err)
		}
	})
	t.Run("deadline exceeded", func(t *testing.T) {
		installFakeNerdctl(t, "exit 0")
		ctx, cancel := context.WithTimeout(t.Context(), 0)
		defer cancel()
		got, err := New().ImageExists(ctx, "org/model:v1")
		if got || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("exists=%v err=%v", got, err)
		}
	})
}

// With the last history timestamp absent, nerdctl 1.7.6 and 2.x panic
// before printing the Docker-compatible response. Native inspect still
// prints one row per alias, or exits zero without rows on a 2.x miss.
func TestImageExistsAfterInspectPanic(t *testing.T) {
	const panicLine = "panic: runtime error: invalid memory address or nil pointer dereference"
	const row = "docker.io/org/model:v1 " + testTargetDigest + " " + testImageDigest
	const alias = "docker.io/other/model:latest " + testTargetDigest + " " + testImageDigest
	for _, tc := range []struct {
		name, ref, answer string
		present, failure  bool
	}{
		{"explicit tag", "org/model:v1", "echo " + row, true, false},
		{"implicit latest", "other/model", "echo " + alias, true, false},
		{"aliases", "org/model:v1", "echo " + alias + "; echo " + row, true, false},
		{"other name only", "org/model:v1", "echo " + alias, false, false},
		{"bare target", testTargetDigest, "echo " + row, true, false},
		{"short target ID", testTargetDigest[7:19], "echo " + row, true, false},
		{"invalid second row", "org/model:v1", "echo " + row + "; echo invalid", false, true},
		{"native explicit miss", "org/model:v1", "echo 'no such image: org/model:v1' >&2; exit 1", false, false},
		{"warning on stderr", "org/model:v1", "echo 'warning' >&2; echo " + row, true, false},
		{"empty native output", "org/model:v1", "exit 0", false, false},
		{"invalid digest", "org/model:v1", "echo org/model:v1 " + testTargetDigest + " sha256:abc", false, true},
		{"failed inspection", "org/model:v1", "echo 'level=error msg=\"failure inspecting image\"' >&2", false, true},
		{"partial output on failure", "org/model:v1", "echo " + row + "; exit 1", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("REF", tc.ref)
			installFakeNerdctl(t, `
[ "$1 $2 $3 $4" = "-n k8s.io image inspect" ] || exit 9
if [ "$5" = "$REF" ]; then echo '`+panicLine+`' >&2; exit 2; fi
[ "$5" = "--mode=native" ] && [ "$8" = "$REF" ] || exit 8
`+tc.answer)
			ok, err := NewInNamespace("k8s.io").ImageExists(t.Context(), tc.ref)
			if ok != tc.present || (err != nil) != tc.failure {
				t.Fatalf("exists=%v err=%v", ok, err)
			}
		})
	}
}

// With no :latest, nerdctl 2.x can report a missing named pin even when
// the repository has that target locally. Only nerdctl-run workloads may
// use the target instead. Kubernetes launches the original name via CRI.
func TestImageExistsResolvesOnlyUsablePinnedAliases(t *testing.T) {
	const pin = "example/runner@" + testTargetDigest
	const target = " " + testTargetDigest + " " + testImageDigest
	for _, tc := range []struct {
		name   string
		driver *Driver
		answer string
		want   bool
	}{
		{"same repository", New(), "docker.io/example/runner:v1" + target, true},
		{"same digest elsewhere", New(), "docker.io/other/runner:v1" + target, false},
		{"only named digest", New(), "docker.io/" + pin + target, true},
		{"no match", New(), "", false},
		{"delegated exact pin", NewInNamespace("k8s.io"), "docker.io/" + pin + target, true},
		{"delegated image store", NewInNamespace("k8s.io"), "docker.io/example/runner:v1" + target, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NATIVE", tc.answer)
			installFakeNerdctl(t, `
case "$5" in
  '`+pin+`') printf '%s\n' 'level=fatal msg="1 errors:\nno such image: `+pin+`"' >&2; exit 1 ;;
  --mode=native) [ "$8" = '`+testTargetDigest+`' ] || exit 8; printf '%s\n' "$NATIVE" ;;
  *) exit 9 ;;
esac`)
			got, err := tc.driver.ImageExists(t.Context(), pin)
			if got != tc.want || err != nil {
				t.Fatalf("exists=%v err=%v", got, err)
			}
		})
	}
}
