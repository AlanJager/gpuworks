package modelmetadata

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"testing"
)

func TestReportRetainsAccessFailuresWithoutChangingWireDiagnosis(t *testing.T) {
	for _, failure := range []error{fs.ErrPermission, ErrOutsideScope, FileAccessError(errors.New("device read failed"))} {
		view := diagnosticFaultView{FileView: memory(map[string]string{"config.json": `{"model_type":"qwen3"}`, "model.safetensors": "weights"}), reads: map[string]error{"config.json": failure}}
		report, err := Parse(context.Background(), Input{}, view)
		if err != nil || !strings.Contains(report.AccessFailure, failure.Error()) {
			t.Fatalf("report=%+v err=%v", report, err)
		}
		wire, err := json.Marshal(report)
		if err != nil || strings.Contains(string(wire), "AccessFailure") || strings.Contains(string(wire), "accessFailure") {
			t.Fatalf("changed report wire=%s err=%v", wire, err)
		}
	}
	for _, content := range []string{"{", `{"model_type":"qwen3"}`} {
		report, err := Parse(context.Background(), Input{}, memory(map[string]string{"config.json": content}))
		if err != nil || report.AccessFailure != "" {
			t.Fatalf("content misclassified: %+v %v", report, err)
		}
	}
}
