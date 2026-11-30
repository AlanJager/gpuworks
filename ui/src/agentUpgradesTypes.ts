import type { ServerBuildInfo } from "./serverBuildInfo";

export interface AgentUpgradeCounts {
  total: number;
  processed: number;
  succeeded: number;
  failed: number;
  skipped: number;
  cancelled: number;
  interrupted: number;
  unconfirmed: number;
  queued: number;
  active: number;
}

/** What refuses a new batch now: another batch's queue (reason "active_run"). */
export interface AgentUpgradeBlocker {
  run_id: number;
  node_uuid: string;
  name?: string;
  reason: string;
}

/** An attempt that holds one of the fleet's upgrade slots. */
export interface AgentUpgradeSlotHolder {
  run_id: number;
  node_uuid: string;
  name: string;
  phase: string;
}

/** How many nodes the server upgrades at once, and the attempts that hold a slot, oldest first. */
export interface AgentUpgradeSlots {
  limit: number;
  holders: AgentUpgradeSlotHolder[];
}

/** Why a queued node is not dispatched yet: "slots_full", or "conflicts_with" / "own_attempt_held" / "first_node_pending" with the attempt it waits for. */
export interface AgentUpgradeWait {
  code: string;
  run_id?: number;
  node_uuid?: string;
  name?: string;
}

export type AgentVersionChange = "upgrade" | "downgrade" | "different_build";

export interface AgentUpgradeCandidate {
  node_uuid: string;
  name: string;
  from_version: string;
  version_change?: AgentVersionChange;
  downgrade?: boolean;
  os: string;
  arch: string;
  transport: string;
  eligibility: string;
  reason?: string;
}

export interface AgentUpgradePreview {
  target_build?: ServerBuildInfo;
  target_version: string;
  manifest_fingerprint: string;
  node_uuids: string[];
  nodes: AgentUpgradeCandidate[];
  counts: Record<string, number>;
  blocked_by_item?: AgentUpgradeBlocker | null;
}

export interface AgentUpgradeCreate {
  node_uuids: string[];
  expected_target_version: string;
  expected_manifest_fingerprint: string;
  idempotency_key: string;
  source_run_id?: number;
}

export interface AgentUpgradeRun {
  id: number;
  target_version: string;
  state: string;
  counts: AgentUpgradeCounts;
  slots?: AgentUpgradeSlots;
  requested_by?: string;
  created_at?: string;
  source_run_id?: number;
  stop_requested_at?: string;
  stop_requested_by?: string;
  pause_reason?: string;
  interrupted_reason?: string;
}

export interface AgentUpgradeItem {
  run_id: number;
  node_uuid: string;
  name: string;
  from_version: string;
  target_version: string;
  current_version?: string;
  observed_version?: string;
  phase: string;
  reason?: string;
  error?: string;
  started_at?: string;
  deadline_at?: string;
  finished_at?: string;
  verified_at?: string;
  verified_by?: string;
  verification_code?: string;
  verification_note?: string;
  wait?: AgentUpgradeWait;
}

export interface AgentUpgradePage<T> {
  items: T[];
  total: number;
  page: number;
  page_size: number;
  blocked_by_item?: AgentUpgradeBlocker | null;
}

export function agentUpgradeRunning(run: AgentUpgradeRun): boolean {
  return ["running", "stopping", "paused"].includes(run.state);
}
