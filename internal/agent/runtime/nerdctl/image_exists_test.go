package nerdctl

import (
	"context"
	"errors"
	"testing"
)

func TestImageExistsDistinguishesMissingFromRuntimeFailure(t *testing.T) {
	// Replayed with nerdctl 1.7.6 and 2.0.4 against containerd. A missing
	// tag fails on 1.x but has no native results and exits zero on 2.x.
	for _, tc := range []struct {
		name, body       string
		present, failure bool
	}{
		{"present", "echo " + testImageDigest, true, false},
		{"multiple aliases", "echo " + testImageDigest + "; echo " + testImageDigest, true, false},
		{"warning on stderr", "echo 'warning' >&2; echo " + testImageDigest, true, false},
		{"missing with empty native output", "exit 0", false, false},
		{"missing", "echo 'Error: No such image: org/model:v1' >&2; exit 1", false, false},
		{"invalid digest", "echo sha256:abc", false, true},
		{"inspection error without results", "echo 'failure inspecting image' >&2", false, true},
		{"partial result on failure", "echo " + testImageDigest + "; exit 1", false, true},
		{"permission", "echo 'permission denied' >&2; exit 1", false, true},
		{"daemon", "echo 'cannot connect to runtime daemon' >&2; exit 1", false, true},
		{"empty failure", "exit 1", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installFakeNerdctl(t, tc.body)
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

func TestImageExistsUsesNativeOnlyForTags(t *testing.T) {
	// nerdctl 2.0.4 panics in dockercompat on a history entry with no
	// creation time. Conversely, native inspect of other@digest returns
	// the local digest even when only a different repository holds it.
	installFakeNerdctl(t, `
case "$*" in
  '-n k8s.io image inspect --mode=native --format {{.ImageConfigDesc.Digest}} registry.example:5000/org/model:v1')
    echo '`+testImageDigest+`' ;;
  '-n k8s.io image inspect registry.example:5000/org/model:v1')
    echo 'panic: runtime error: invalid memory address or nil pointer dereference' >&2; exit 2 ;;
  '-n k8s.io image inspect other/model@`+testTargetDigest+`'|'-n k8s.io image inspect other/model:v1@`+testTargetDigest+`')
    echo "no such image: $5" >&2; exit 1 ;;
  '-n k8s.io image inspect `+testTargetDigest+`'|'-n k8s.io image inspect registry.example:5000/org/model')
    echo '[{}]' ;;
  *) echo "unexpected lookup $*" >&2; exit 9 ;;
esac`)
	d := NewInNamespace("k8s.io")
	for _, tc := range []struct {
		ref  string
		want bool
	}{
		{"registry.example:5000/org/model:v1", true},
		{"other/model@" + testTargetDigest, false},
		{"other/model:v1@" + testTargetDigest, false},
		{testTargetDigest, true},
		{"registry.example:5000/org/model", true},
	} {
		if got, err := d.ImageExists(t.Context(), tc.ref); err != nil || got != tc.want {
			t.Errorf("ImageExists(%q) = %v, %v, want %v, nil", tc.ref, got, err, tc.want)
		}
	}
}
