package extpkg_test

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/extpkg"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// A package id that names a compiled module, a resource of the core's
// actions, auth or audit is taken (ADR 0104 decision 5): an extension's
// audit events name its own actions, <id>.<verb>, so with such an id it
// could write audit.verify or users.manage. Any other id is free.
func TestCheckIDFreeRefusesReservedIDs(t *testing.T) {
	for _, id := range []string{"acme_meter", "audit", "auth", "users", "deployments", "nodes"} {
		if err := extpkg.CheckIDFree(id, []string{"acme_meter"}); first(codeOf(err)) != messages.ErrorPluginIDTaken {
			t.Errorf("%s: %v, want %s", id, err, messages.ErrorPluginIDTaken)
		}
	}
	for _, id := range []string{"acme", "acme_audit", "auditor"} {
		if err := extpkg.CheckIDFree(id, []string{"acme_meter"}); err != nil {
			t.Errorf("%s: %v", id, err)
		}
	}
}

func first(code string, _ map[string]any) string { return code }
