package seed

import (
	"context"
	"encoding/json"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

func TestQwenAudioJevBuiltInCatalogContracts(t *testing.T) {
	cases := []struct {
		modelID         string
		hfRepo          string
		hfRev           string
		msRepo          string
		msRev           string
		weightBytes     int64
		minMemoryGiB    float64
		rejectMemoryGiB float64
		reserveMiB      int64
		modelingSHA256  string
	}{
		{
			modelID:         "funaudiollm/qwen-audio-3.1-jev-tiny",
			hfRepo:          "FunAudioLLM/Qwen-Audio-3.1-Jev-Tiny",
			hfRev:           "63057b786f90c0faf5a98ffaa285e05c9bb76a5d",
			msRepo:          "FunAudioLLM/Qwen-Audio-3.1-Jev-Tiny",
			msRev:           "8d7102d37fed2fb99787bb2c8c889d76935c32fc",
			weightBytes:     1884048818,
			minMemoryGiB:    6,
			rejectMemoryGiB: 4,
			reserveMiB:      6144,
			modelingSHA256:  "a75f5069083c839f49b072272e16317b0c42fbd9da2c8fb0f866982234d5b7d7",
		},
		{
			modelID:         "funaudiollm/qwen-audio-3.1-jev",
			hfRepo:          "FunAudioLLM/Qwen-Audio-3.1-Jev",
			hfRev:           "b75807fcec42050ab711902df7d75e9ecf4c0f95",
			msRepo:          "FunAudioLLM/Qwen-Audio-3.1-Jev",
			msRev:           "ce1b82a1d3a3f9c46f2a4ebd0aa8c05dd55f1ae0",
			weightBytes:     69702953700,
			minMemoryGiB:    80,
			rejectMemoryGiB: 48,
			reserveMiB:      73728,
			modelingSHA256:  "b5749105716f982ad63f0ace881d4790cbb9a5e2e7b81043838284f7cb4e4359",
		},
	}

	for _, tc := range cases {
		t.Run(tc.modelID, func(t *testing.T) {
			model, spec := catalogSpec(t, tc.modelID, "bf16-callable-nvidia")
			if spec.Engine != "callable" {
				t.Fatalf("engine = %q, want callable", spec.Engine)
			}
			if spec.Image != "gpuworks/gpuworks-runner:cuda12.8-systemone1.0-r1" {
				t.Fatalf("image = %q, want cuda12.8-systemone1.0-r1", spec.Image)
			}
			if spec.WeightBytes != tc.weightBytes {
				t.Errorf("weight_bytes = %d, want %d", spec.WeightBytes, tc.weightBytes)
			}
			if model.ModelConfig == nil || model.ModelConfig.KVCache == nil || *model.ModelConfig.KVCache {
				t.Errorf("model_config.kv_cache must be false for System One audio decision model")
			}

			// Hardware gate: BF16 requires NVIDIA Ampere+ (cc >= 8.0), rejects Turing 7.5.
			predicate := chipmatch.Predicate{Vendor: spec.GPUs.Vendor, CC: spec.GPUs.CC, Name: spec.GPUs.Name}
			if chipmatch.Evaluate(chipmatch.GPU{Vendor: "nvidia", Name: "RTX 2080 Ti", CC: 7.5}, predicate).Matched {
				t.Errorf("BF16 spec must reject Turing CC 7.5")
			}
			if !chipmatch.Evaluate(chipmatch.GPU{Vendor: "nvidia", Name: "RTX 3090", CC: 8.6}, predicate).Matched {
				t.Errorf("BF16 spec must match Ampere CC 8.6")
			}
			if !chipmatch.Evaluate(chipmatch.GPU{Vendor: "nvidia", Name: "H20-3e", CC: 9.0}, predicate).Matched {
				t.Errorf("BF16 spec must match Hopper CC 9.0")
			}

			// Verify both HF and ModelScope immutable pins.
			seenSources := map[string]string{}
			for _, src := range spec.Weights.Sources {
				seenSources[src.Provider] = src.RepoID + "@" + src.Revision
			}
			if seenSources["huggingface"] != tc.hfRepo+"@"+tc.hfRev {
				t.Errorf("huggingface source = %q, want %s@%s", seenSources["huggingface"], tc.hfRepo, tc.hfRev)
			}
			if seenSources["modelscope"] != tc.msRepo+"@"+tc.msRev {
				t.Errorf("modelscope source = %q, want %s@%s", seenSources["modelscope"], tc.msRepo, tc.msRev)
			}

			// Verify adapter config pins all three checkpoint Python module SHA-256 digests.
			var cfg struct {
				Device       string            `json:"device"`
				Dtype        string            `json:"dtype"`
				ModuleSHA256 map[string]string `json:"module_sha256"`
			}
			for i := 0; i+1 < len(spec.Args); i++ {
				if spec.Args[i] == "--adapter-config" {
					if err := json.Unmarshal([]byte(spec.Args[i+1]), &cfg); err != nil {
						t.Fatalf("adapter-config JSON: %v", err)
					}
				}
			}
			if cfg.Dtype != "bfloat16" {
				t.Errorf("adapter dtype = %q, want bfloat16", cfg.Dtype)
			}
			if cfg.ModuleSHA256["modeling_jev.py"] != tc.modelingSHA256 {
				t.Errorf("modeling_jev.py sha256 = %q, want %q", cfg.ModuleSHA256["modeling_jev.py"], tc.modelingSHA256)
			}
			if cfg.ModuleSHA256["audio_jev.py"] == "" || cfg.ModuleSHA256["configuration_jev.py"] == "" {
				t.Errorf("missing pinned audio_jev.py or configuration_jev.py sha256: %+v", cfg.ModuleSHA256)
			}

			// Verify both API operations are declared.
			if spec.API == nil {
				t.Fatal("spec.API is nil")
			}
			ops := map[string]string{}
			for _, op := range spec.API.Operations {
				ops[op.Type] = op.Endpoint
			}
			if ops[inferenceapi.OperationChat] != "/v1/chat/completions" {
				t.Errorf("openai.chat endpoint = %q, want /v1/chat/completions", ops[inferenceapi.OperationChat])
			}
			if ops[inferenceapi.OperationDecide] != "/v1/systemone" {
				t.Errorf("systemone.decide endpoint = %q, want /v1/systemone", ops[inferenceapi.OperationDecide])
			}

			// Placement checks: single GPU, minimum VRAM threshold.
			if spec.Placement == nil {
				t.Fatal("placement resolver is required")
			}
			okRes, err := placement.Resolve(context.Background(), spec.Placement.Resolver, placement.GPU{
				Count: 1, Vendor: "nvidia", MinMemoryGiB: tc.minMemoryGiB,
			})
			if err != nil || okRes.Reason != "" {
				t.Fatalf("1x%gGiB placement rejected: res=%+v err=%v", tc.minMemoryGiB, okRes, err)
			}
			if okRes.GPUMemoryMiBPerDevice != tc.reserveMiB {
				t.Errorf("gpu_memory_mib_per_device = %d, want %d", okRes.GPUMemoryMiBPerDevice, tc.reserveMiB)
			}
			smallRes, err := placement.Resolve(context.Background(), spec.Placement.Resolver, placement.GPU{
				Count: 1, Vendor: "nvidia", MinMemoryGiB: tc.rejectMemoryGiB,
			})
			if err != nil || smallRes.Reason == "" {
				t.Errorf("1x%gGiB must be rejected, got res=%+v err=%v", tc.rejectMemoryGiB, smallRes, err)
			}
			multiRes, err := placement.Resolve(context.Background(), spec.Placement.Resolver, placement.GPU{
				Count: 2, Vendor: "nvidia", MinMemoryGiB: tc.minMemoryGiB,
			})
			if err != nil || multiRes.Reason == "" {
				t.Errorf("2-GPU placement must be rejected, got res=%+v err=%v", multiRes, err)
			}

			// Verify offline launch expansion.
			engine, err := deploy.SelectEngine(spec.Engine)
			if err != nil {
				t.Fatal(err)
			}
			contract, err := inferenceapi.EffectiveContract(spec.API, inferenceapi.DefaultsInput{Engine: spec.Engine})
			if err != nil {
				t.Fatal(err)
			}
			launch, err := deploy.ResolveLaunch(deploy.ResolveLaunchInput{
				Engine:      engine,
				Params:      deploy.Params{ModelPath: "/model", APIPort: 30000, AssignedGPUs: 1, TensorParallel: 1, TemplateArgs: spec.Args, TemplateEnv: spec.Env},
				Entrypoint:  spec.Entrypoint,
				APIContract: contract,
			})
			if err != nil {
				t.Fatalf("ResolveLaunch failed: %v", err)
			}
			if !containsArgumentPair(launch.Argv, "--adapter", "qwen_audio_jev_adapter") {
				t.Errorf("expanded argv missing --adapter qwen_audio_jev_adapter: %v", launch.Argv)
			}
		})
	}
}
