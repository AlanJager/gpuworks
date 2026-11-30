package dto

import (
	"encoding/json"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

func TestStorageRecognitionWireContracts(t *testing.T) {
	for _, tt := range []struct {
		name, wire string
		target     any
	}{
		{"agent candidate", `{"rel_path":"org/repo/FL2VA","size_bytes":42,"files":3,"source":"modelscope","source_id":"org/repo","revision":"master","subfolder":"FL2VA","format":"diffusers","tasks":["text-to-video"],"metadata_issues":["external_component"],"basis":"modelscope","incomplete":true,"incomplete_reason":"missing encoder"}`, &proto.StorageScanCandidate{}},
		{"browser candidate", `{"rel_path":"org/repo/FL2VA","size_bytes":42,"files":3,"source":"modelscope","source_id":"org/repo","revision":"master","subfolder":"FL2VA","format":"diffusers","tasks":["text-to-video"],"metadata_issues":["external_component"],"basis":"modelscope","incomplete":true,"incomplete_reason":"missing encoder","imported":false}`, &StorageScanCandidate{}},
		{"browser selection", `{"rel_path":"org/repo/FL2VA","source":"modelscope","source_id":"org/repo","revision":"master","subfolder":"FL2VA","size_bytes":42}`, &StorageImportItem{}},
		{"old candidate", `{"rel_path":"old","size_bytes":0,"files":0,"source":"local","source_id":"old","basis":"path","imported":false}`, &StorageScanCandidate{}},
		{"old selection", `{"rel_path":"old"}`, &StorageImportItem{}},
		{"import conflict", `{"rel_path":"org/model","error":"Path occupied","error_detail":{"code":"MODEL_FILE_PATH_OCCUPIED","params":{"storage_id":2,"model_id":7,"path":"org/model"},"message":"Path occupied"}}`, &StorageImported{}},
		{"legacy import error", `{"rel_path":"org/model","error":"Cannot read directory"}`, &StorageImported{}},
		{"import success", `{"rel_path":"org/model","model_id":7,"created":true}`, &StorageImported{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := json.Unmarshal([]byte(tt.wire), tt.target); err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(tt.target)
			if err != nil {
				t.Fatal(err)
			}
			var got, want any
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tt.wire), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("wire changed: %s want %s", b, tt.wire)
			}
		})
	}
}

func TestModelRegistrationWireContracts(t *testing.T) {
	for _, tt := range []struct {
		name  string
		wire  string
		value any
	}{
		{
			name:  "forced selection",
			wire:  `{"rel_path":"org/model","force":true}`,
			value: StorageImportItem{RelPath: "org/model", Force: true},
		},
		{
			name:  "ordinary selection omits force",
			wire:  `{"rel_path":"org/model"}`,
			value: StorageImportItem{RelPath: "org/model"},
		},
		{
			name: "forced import warning",
			wire: `{"rel_path":"org/model","model_id":7,"created":true,"registration_findings":[{"check":"declared_file_missing","status":"warn","path":"part-b.safetensors","detail":"index references a missing shard"}]}`,
			value: StorageImported{RelPath: "org/model", ModelID: 7, Created: true, RegistrationFindings: []ModelDirFinding{
				{Check: "declared_file_missing", Status: proto.CheckWarn, Path: "part-b.safetensors", Detail: "index references a missing shard"},
			}},
		},
		{
			name:  "ordinary import omits findings",
			wire:  `{"rel_path":"org/model","model_id":7,"created":true}`,
			value: StorageImported{RelPath: "org/model", ModelID: 7, Created: true},
		},
		{
			name:  "rejected directory finding",
			wire:  `{"check":"declared_file_missing","status":"fail","path":"part-b.safetensors","detail":"index references a missing shard"}`,
			value: ModelDirFinding{Check: "declared_file_missing", Status: proto.CheckFail, Path: "part-b.safetensors", Detail: "index references a missing shard"},
		},
		{
			name:  "finding omits absent location and detail",
			wire:  `{"check":"empty_model_directory","status":"fail"}`,
			value: ModelDirFinding{Check: "empty_model_directory", Status: proto.CheckFail},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Compare both directions with an independent literal contract:
			// using the DTO on both sides alone can hide renamed JSON tags.
			raw, err := json.Marshal(tt.value)
			if err != nil {
				t.Fatal(err)
			}
			var got, want any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tt.wire), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("wire changed: %s want %s", raw, tt.wire)
			}
			decoded := reflect.New(reflect.TypeOf(tt.value))
			if err := json.Unmarshal([]byte(tt.wire), decoded.Interface()); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decoded.Elem().Interface(), tt.value) {
				t.Fatalf("decoded fields changed: %+v", decoded.Elem().Interface())
			}
		})
	}
}
