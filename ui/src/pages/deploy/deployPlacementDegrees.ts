import type { EngineProfile } from "../../api";

/**
 * The InputNumber props for a placement degree ("tp" or "pp"), read from the
 * server's dictionary: its least value, its step and, for an integer, no
 * decimals. Nothing is restated here; without the dictionary the input has
 * no rule of its own and the server's answer says what is wrong.
 */
export function degreeInputProps(profile: EngineProfile | undefined, key: string): { min?: number; step?: number; precision?: number } {
  const spec = profile?.placement_degrees?.find((item) => item.key === key);
  if (!spec) return {};
  return { min: spec.min, step: spec.step, ...(spec.type === "integer" ? { precision: 0 } : {}) };
}
