/** A deployment that keeps something from being deleted (MODEL_IN_USE, NODE_IN_USE params). */
export interface DeploymentReference { id: number; name: string; state: string; instances: number }

/** The deployments a refused deletion names, and whether the server lets them all go with it. */
export function deploymentReferences(params: Record<string, unknown> | undefined): { deployments: DeploymentReference[]; deletable: boolean } {
  const raw = Array.isArray(params?.deployments) ? params.deployments : [];
  const deployments = raw.filter((d): d is DeploymentReference => !!d && typeof d === "object" && typeof (d as DeploymentReference).id === "number");
  return { deployments, deletable: params?.deletable_with_deployments === true };
}
