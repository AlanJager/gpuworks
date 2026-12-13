package replicated

import (
	"context"
	"errors"
	"testing"
)

// SaveWith writes the row through the function it is given, not through
// Rows.SaveSettingRow, and puts the value in effect once that commits; a
// write that fails leaves the value in effect and applies nothing.
//
// go test -tags tenantguard -run TestSaveWithWritesThroughTheGivenFunction ./internal/server/replicated/
func TestSaveWithWritesThroughTheGivenFunction(t *testing.T) {
	ms := cluster(t, 1)
	rows := &recordingRows{Rows: ms[0]}
	g, _ := newGroup()
	s := mustSetting(t, g, rows, Spec[int]{Key: key, Codec: intCodec, Fallback: 1})
	var applied []int
	s.OnChange(func(v int) { applied = append(applied, v) })

	var wrote []string
	err := s.SaveWith(context.Background(), 7, func(ctx context.Context, k, raw string) error {
		wrote = append(wrote, k+"="+raw)
		return ms[0].SaveSettingRow(ctx, k, raw)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(wrote) != 1 || wrote[0] != key+"=7" {
		t.Fatalf("written through the function: %v", wrote)
	}
	for _, c := range rows.recorded() {
		if c == "save "+key {
			t.Fatalf("SaveWith also wrote through Rows: %v", rows.recorded())
		}
	}
	if raw, found, err := ms[0].LookupSettingRow(key); err != nil || !found || raw != "7" {
		t.Fatalf("stored row = %q %v %v", raw, found, err)
	}
	if s.Get() != 7 || len(applied) != 1 || applied[0] != 7 {
		t.Fatalf("in effect %d, applied %v", s.Get(), applied)
	}

	refused := errors.New("refused")
	if err := s.SaveWith(context.Background(), 9, func(context.Context, string, string) error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("failed write = %v", err)
	}
	if s.Get() != 7 || len(applied) != 1 {
		t.Fatalf("a failed write changed what is in effect: %d, applied %v", s.Get(), applied)
	}
	if raw, _, _ := ms[0].LookupSettingRow(key); raw != "7" {
		t.Fatalf("a failed write changed the row: %q", raw)
	}
}
