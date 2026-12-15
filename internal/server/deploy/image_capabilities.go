package deploy

import "gpuworks.ai/gpuworks/internal/server/messages"

// ImageCapabilities carries the system catalog's KV offload and dGPU quota declarations.
type ImageCapabilities struct {
	KVOffload     ImageKVOffload
	DGPUSupported *bool
	Vendor        string
}

func ValidateImageDGPUMemoryQuota(image string, capabilities ImageCapabilities, limitBytes int64) error {
	if limitBytes <= 0 || capabilities.DGPUSupported == nil || *capabilities.DGPUSupported {
		return nil
	}
	return messages.NewProductError(messages.ErrorDGPUQuotaImageUnsupported,
		"the image does not support dGPU memory quotas; choose another image or disable the quota",
		map[string]any{"image": image, "vendor": capabilities.Vendor})
}
