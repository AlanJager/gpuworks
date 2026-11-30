package provider

import (
	"testing"
	"time"
)

// One rule says where every externally connected cluster stands; a Kubernetes
// and a Slurm entry that waited the same time read the same.
func TestEnrollmentState(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	created := func(ago time.Duration) time.Time { return now.Add(-ago) }
	for _, tc := range []struct {
		name string
		e    Enrollment
		want EnrollmentState
	}{
		{"just created", Enrollment{CreatedAt: now}, EnrollmentPending},
		{"waiting not yet too long", Enrollment{CreatedAt: created(EnrollmentStalledAfter - time.Second)}, EnrollmentPending},
		{"waiting exactly the limit", Enrollment{CreatedAt: created(EnrollmentStalledAfter)}, EnrollmentPending},
		{"waiting too long", Enrollment{CreatedAt: created(EnrollmentStalledAfter + time.Second)}, EnrollmentStalled},
		{"waiting long, but joining", Enrollment{CreatedAt: created(time.Hour), Joining: true}, EnrollmentPending},
		{"enrolled", Enrollment{CreatedAt: created(time.Hour), Enrolled: true}, EnrollmentActive},
		{"revoked before enrolling", Enrollment{CreatedAt: created(time.Hour), Revoked: true}, EnrollmentRevoked},
		{"revoked after enrolling", Enrollment{CreatedAt: created(time.Hour), Enrolled: true, Revoked: true}, EnrollmentRevoked},
	} {
		if got := tc.e.State(now); got != tc.want {
			t.Errorf("%s: state = %s, want %s", tc.name, got, tc.want)
		}
		if got := tc.e.Stalled(now); got != (tc.want == EnrollmentStalled) {
			t.Errorf("%s: stalled = %t, want %t", tc.name, got, tc.want == EnrollmentStalled)
		}
	}
}
