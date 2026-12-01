package enginelog

import "testing"

// A vLLM build without the KV offload tier a launch asks for stops at
// startup, and the line that says so is an assertion or a ValueError deep in
// the connector: the exit alone reads "AssertionError". Each line is what an
// engine printed on a K100_AI (GWKS-591/592).
func TestMatchNamesAKVOffloadTheEngineBuildLacks(t *testing.T) {
	for _, line := range []string{
		// dtk26.04-vllm0.21.0-r4, CPU tier: vllm_hcu hands the connector
		// KV caches that are not one tensor per layer.
		`(EngineCore pid=275) ERROR 12-02 01:07:53 [core.py:1208]     assert isinstance(layer_kv_cache, torch.Tensor)`,
		// dtk26.04-vllm0.21.0-r4, disk tier: only CPUOffloadingSpec is registered.
		`(EngineCore pid=313) ValueError: Unsupported spec type: TieringOffloadingSpec`,
		// dtk26.04-vllm0.18.1-r2, CPU tier with the hybrid KV cache manager on.
		"ValueError: Connector OffloadingConnector does not support HMA but HMA is enabled. Please set `--disable-hybrid-kv-cache-manager`.",
	} {
		got := Match([]string{line})
		if len(got) != 1 || got[0].Code != CodeKVOffloadUnsupported {
			t.Errorf("Match(%q) = %+v, want KV_OFFLOAD_UNSUPPORTED", line, got)
		}
	}
	for _, line := range []string{
		`(EngineCore pid=276) INFO 12-02 01:10:57 [factory.py:51] Creating offloading spec with name: CPUOffloadingSpec`,
		`(EngineCore pid=276) INFO 12-02 01:10:57 [factory.py:66] Creating v1 connector with name: OffloadingConnector and engine_id: 35980747`,
		`(EngineCore pid=313) ERROR [core.py:1264]     assert isinstance(block, CPUBlockStatus)`,
	} {
		if got := Match([]string{line}); len(got) != 0 {
			t.Errorf("healthy line %q matched %+v", line, got)
		}
	}
}
