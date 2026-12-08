package store

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestCrossSourceGPUSerialConflictAndRecoveryAfterDelete(t *testing.T) {
	s, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// 1. Standalone host node claims GPU serial GPU-aaaa-1111.
	hostNode, _, err := s.CreateNodePending("host-1", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	const gpuSerial = "GPU-aaaa1111-bbbb-cccc-dddd-eeeeeeeeeeee"
	ok := true
	if err := s.UpdateNodeStatus(hostNode.UUID, proto.NodeStatus{
		GPUProbeOK: &ok,
		Sys:        proto.SysInfo{Hostname: "gpu-host-1", RuntimeDriver: "docker"},
		GPUs:       []proto.GPUInfo{{Index: 0, UUID: gpuSerial, Name: "NVIDIA H100", Vendor: "nvidia", MemoryTotalBytes: 80 * 1024 * 1024 * 1024, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}

	// 2. A second logical standalone node on the SAME host with a DIFFERENT card
	//    and the same HostSystemUUID must NOT conflict (same source, distinct card).
	hostNode2, _, err := s.CreateNodePending("host-2", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.SetNodeHostSystemUUID(hostNode.UUID, "11111111-2222-3333-4444-555555555555")
	_, _ = s.SetNodeHostSystemUUID(hostNode2.UUID, "11111111-2222-3333-4444-555555555555")
	if err := s.UpdateNodeStatus(hostNode2.UUID, proto.NodeStatus{
		GPUProbeOK: &ok,
		Sys:        proto.SysInfo{Hostname: "gpu-host-1", RuntimeDriver: "docker"},
		GPUs:       []proto.GPUInfo{{Index: 1, UUID: "GPU-bbbb2222-bbbb-cccc-dddd-eeeeeeeeeeee", Name: "NVIDIA H100", Vendor: "nvidia", MemoryTotalBytes: 80 * 1024 * 1024 * 1024, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	n2, err := s.NodeByUUID(hostNode2.UUID)
	if err != nil || n2.GPUCount != 1 {
		t.Fatalf("second logical standalone node should adopt its distinct GPU: node=%+v err=%v", n2, err)
	}

	// 3. A Kubernetes cluster DaemonSet node (bypassing /opt/gpuworks with a custom StateDir)
	//    reports the same physical GPU serial -> conflict detected, GPUs NOT adopted.
	cluster, err := s.CreateKubeCluster(KubeCluster{Name: "k8s-custom-dir"})
	if err != nil {
		t.Fatal(err)
	}
	kubeNode, _, err := s.EnrollKubeNode(cluster.Token, "uid-custom", "k8s-gpu-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateNodeStatus(kubeNode.UUID, proto.NodeStatus{
		GPUProbeOK: &ok,
		Sys:        proto.SysInfo{Hostname: "gpu-host-1", RuntimeDriver: "kube"},
		GPUs:       []proto.GPUInfo{{Index: 0, UUID: gpuSerial, Name: "NVIDIA H100", Vendor: "nvidia", MemoryTotalBytes: 80 * 1024 * 1024 * 1024, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	kn, err := s.NodeByUUID(kubeNode.UUID)
	if err != nil {
		t.Fatal(err)
	}
	if kn.GPUCount != 0 || len(kn.GPUs) != 0 {
		t.Fatalf("conflicting kube node must not adopt already-claimed GPU: gpu_count=%d gpus=%d", kn.GPUCount, len(kn.GPUs))
	}
	conflicts := s.KubeGPUConflicts(cluster.ID)
	if len(conflicts) != 1 || conflicts[0].KubeNodeName != "k8s-gpu-1" || conflicts[0].ConflictingNodeUUID != hostNode.UUID {
		t.Fatalf("KubeGPUConflicts = %+v, want k8s-gpu-1 conflicting with %s", conflicts, hostNode.UUID)
	}

	// Incumbent host node remains intact.
	hn, err := s.NodeByUUID(hostNode.UUID)
	if err != nil || hn.GPUCount != 1 {
		t.Fatalf("incumbent host node was disturbed: node=%+v err=%v", hn, err)
	}

	// 4. Deleting the old standalone node clears its GPU claim; the K8s node's next
	//    status report adopts the GPU cleanly and clears the conflict.
	if err := s.DeleteNode(hostNode.UUID); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateNodeStatus(kubeNode.UUID, proto.NodeStatus{
		GPUProbeOK: &ok,
		Sys:        proto.SysInfo{Hostname: "gpu-host-1", RuntimeDriver: "kube"},
		GPUs:       []proto.GPUInfo{{Index: 0, UUID: gpuSerial, Name: "NVIDIA H100", Vendor: "nvidia", MemoryTotalBytes: 80 * 1024 * 1024 * 1024, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	knAfter, err := s.NodeByUUID(kubeNode.UUID)
	if err != nil || knAfter.GPUCount != 1 {
		t.Fatalf("kube node should adopt GPU after old node deleted: node=%+v err=%v", knAfter, err)
	}
	if conflicts := s.KubeGPUConflicts(cluster.ID); len(conflicts) != 0 {
		t.Fatalf("KubeGPUConflicts after recovery = %+v, want empty", conflicts)
	}
}

func TestCrossSourceHostSystemUUIDAuxiliaryConflictForSlotIDs(t *testing.T) {
	s, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	hostNode, _, err := s.CreateNodePending("ascend-host", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	const hostUUID = "aaaaaaaa-1111-2222-3333-444444444444"
	_, _ = s.SetNodeHostSystemUUID(hostNode.UUID, hostUUID)
	ok := true
	if err := s.UpdateNodeStatus(hostNode.UUID, proto.NodeStatus{
		GPUProbeOK: &ok,
		Sys:        proto.SysInfo{Hostname: "ascend-1", RuntimeDriver: "docker"},
		GPUs:       []proto.GPUInfo{{Index: 0, UUID: "ascend-0", Name: "Ascend 910B", Vendor: "ascend", MemoryTotalBytes: 64 * 1024 * 1024 * 1024, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}

	cluster, err := s.CreateKubeCluster(KubeCluster{Name: "k8s-ascend"})
	if err != nil {
		t.Fatal(err)
	}
	kubeNode, _, err := s.EnrollKubeNode(cluster.Token, "uid-ascend", "k8s-ascend-1")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.SetNodeHostSystemUUID(kubeNode.UUID, hostUUID)
	if err := s.UpdateNodeStatus(kubeNode.UUID, proto.NodeStatus{
		GPUProbeOK: &ok,
		Sys:        proto.SysInfo{Hostname: "ascend-1", RuntimeDriver: "kube"},
		GPUs:       []proto.GPUInfo{{Index: 0, UUID: "ascend-0", Name: "Ascend 910B", Vendor: "ascend", MemoryTotalBytes: 64 * 1024 * 1024 * 1024, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	kn, err := s.NodeByUUID(kubeNode.UUID)
	if err != nil || kn.GPUCount != 0 {
		t.Fatalf("slot-ID node sharing HostSystemUUID across sources must be blocked: node=%+v err=%v", kn, err)
	}
	if conflicts := s.KubeGPUConflicts(cluster.ID); len(conflicts) != 1 || conflicts[0].KubeNodeName != "k8s-ascend-1" {
		t.Fatalf("KubeGPUConflicts = %+v, want k8s-ascend-1", conflicts)
	}
}

func TestCrossSourcePendingEarlierNodeCannotEvictActiveHolder(t *testing.T) {
	s, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// Earlier pending manual node (ID=1) has NOT installed or claimed GPUs yet.
	pendingHost, _, err := s.CreateNodePending("pending-host", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	// Later K8s node (ID=2) enrolls and actively claims GPU-active.
	cluster, err := s.CreateKubeCluster(KubeCluster{Name: "k8s-active"})
	if err != nil {
		t.Fatal(err)
	}
	kubeNode, _, err := s.EnrollKubeNode(cluster.Token, "uid-active", "k8s-gpu-active")
	if err != nil {
		t.Fatal(err)
	}
	const gpuSerial = "GPU-99999999-2222-3333-4444-555555555555"
	ok := true
	if err := s.UpdateNodeStatus(kubeNode.UUID, proto.NodeStatus{
		GPUProbeOK: &ok,
		Sys:        proto.SysInfo{Hostname: "gpu-host-active", RuntimeDriver: "kube"},
		GPUs:       []proto.GPUInfo{{Index: 0, UUID: gpuSerial, Name: "NVIDIA H100", Vendor: "nvidia", MemoryTotalBytes: 80 * 1024 * 1024 * 1024, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}

	// Now the older pending manual node (ID=1) mistakenly installs and reports the same GPU.
	// Because kubeNode already holds the GPU in the gpus table, pendingHost must be refused
	// and kubeNode must keep its GPU on subsequent heartbeats.
	if err := s.UpdateNodeStatus(pendingHost.UUID, proto.NodeStatus{
		GPUProbeOK: &ok,
		Sys:        proto.SysInfo{Hostname: "gpu-host-active", RuntimeDriver: "docker"},
		GPUs:       []proto.GPUInfo{{Index: 0, UUID: gpuSerial, Name: "NVIDIA H100", Vendor: "nvidia", MemoryTotalBytes: 80 * 1024 * 1024 * 1024, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	ph, err := s.NodeByUUID(pendingHost.UUID)
	if err != nil || ph.GPUCount != 0 {
		t.Fatalf("earlier pending host must not steal GPU from active kube holder: node=%+v err=%v", ph, err)
	}

	// Next heartbeat from kubeNode still keeps its GPU intact.
	if err := s.UpdateNodeStatus(kubeNode.UUID, proto.NodeStatus{
		GPUProbeOK: &ok,
		Sys:        proto.SysInfo{Hostname: "gpu-host-active", RuntimeDriver: "kube"},
		GPUs:       []proto.GPUInfo{{Index: 0, UUID: gpuSerial, Name: "NVIDIA H100", Vendor: "nvidia", MemoryTotalBytes: 80 * 1024 * 1024 * 1024, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	kn, err := s.NodeByUUID(kubeNode.UUID)
	if err != nil || kn.GPUCount != 1 {
		t.Fatalf("active kube holder must keep its GPU on next report: node=%+v err=%v", kn, err)
	}
}
