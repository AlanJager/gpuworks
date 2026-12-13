package api

import "gpuworks.ai/gpuworks/internal/server/store"

// auditNoEffect is the closed list of write routes with an action that are
// not audited (ADR 0104 decision 4), each with why: they compute in the
// server and change no state, touch no node and no outside system, and the
// console calls some of them on every change of a form; or their volume
// grows with traffic rather than with operations (inference, the
// assistant's question, MCP), which would void the estimate of decision 8;
// or they were removed and only answer 410.
// A route here never appends an event, refused or not.
var auditNoEffect = map[string]string{
	"POST /api/v1/evaluate":                             "evaluates a deployment form; the console calls it after every change of a draft",
	"POST /api/v1/networks/{id}/tests/estimate":         "estimates a network test's duration from the request; runs nothing",
	"POST /api/v1/inference-templates/evaluate":         "evaluates a catalog against the server's facts; imports nothing",
	"POST /api/v1/deployments/{id}/units/suggest":       "proposes nodes for one more replica; writes nothing",
	"POST /api/v1/deployments/{id}/catalog-template":    "exports a deployment as a template in the response; the import is its own route",
	"POST /api/v1/ai/ask":                               "a question to an outside model: its volume follows use, and it changes no core state",
	"POST /api/v1/mcp":                                  "MCP serves read-only tools; its volume follows use",
	"CONNECT /api/v1/playground/v1/*":                   "inference, like the gateway's /v1 (metered, ADR 0103)",
	"DELETE /api/v1/playground/v1/*":                    "inference, like the gateway's /v1 (metered, ADR 0103)",
	"PATCH /api/v1/playground/v1/*":                     "inference, like the gateway's /v1 (metered, ADR 0103)",
	"POST /api/v1/playground/v1/*":                      "inference, like the gateway's /v1 (metered, ADR 0103)",
	"PUT /api/v1/playground/v1/*":                       "inference, like the gateway's /v1 (metered, ADR 0103)",
	"QUERY /api/v1/playground/v1/*":                     "inference, like the gateway's /v1 (metered, ADR 0103)",
	"TRACE /api/v1/playground/v1/*":                     "inference, like the gateway's /v1 (metered, ADR 0103)",
	"POST /api/v1/agent-upgrades/preview":               "judges which nodes an upgrade would take from the server's facts; starts nothing",
	"POST /api/v1/agent-upgrades/{id}/continue-preview": "judges which nodes of a batch an upgrade would take again; starts nothing",
	"POST /api/v1/pull/registry-credentials":            "a removed route: answers 410 SETTING_REMOVED and changes nothing",
	"PUT /api/v1/pull/registry-credentials/{id}":        "a removed route: answers 410 SETTING_REMOVED and changes nothing",
	"DELETE /api/v1/pull/registry-credentials/{id}":     "a removed route: answers 410 SETTING_REMOVED and changes nothing",
	"POST /api/v1/pull/registry-credentials/{id}/test":  "a removed route: answers 410 SETTING_REMOVED and changes nothing",
	"PUT /api/v1/nodes/{uuid}/network":                  "a removed route: answers 410 SETTING_REMOVED and changes nothing",
}

// auditEffect is where the effect of an auditAfterEffect route is, and the
// kind of the object its path names (empty when the path names none).
type auditEffect struct {
	kind   string
	effect string
}

// auditAfterEffect is the closed list of write routes whose effect is not
// in the core database (ADR 0104 decision 3): an RPC to an agent, a cloud
// API, files on a node or a storage, the plugin host, server.yaml, the
// server's own process. There is no transaction to share, so the audit
// middleware appends the ok or failed event in its own transaction once
// the handler returned, before the request ends; an effect that completes
// while the process stops before that append is not recorded. A 4xx after
// the effect was attempted is a failed effect, appended the same way
// (audit_effect.go); a refusal before it goes through the queue, as for
// every route. Each entry says where the effect is, and which part of it,
// if any, is a row of the core database that the effect's own write keeps
// (what the agent or the plugin host reported or did): that row follows the
// effect, so it is recorded with it. The object id is the one the path
// gives.
var auditAfterEffect = map[string]auditEffect{
	// Agents: RPCs and streams to a node's agent.
	"POST /api/v1/nodes/install":                              {"", "installs an agent on a host over SSH with the platform key, and enrolls the host as a node"},
	"POST /api/v1/nodes/precheck":                             {"", "connects to a host over SSH with the platform key to check it can take an agent"},
	"POST /api/v1/nodes/{uuid}/connection-diagnostics":        {store.AuditObjectNode, "connects to the node over SSH and asks its agent how it reaches the server"},
	"POST /api/v1/nodes/{uuid}/doctor":                        {store.AuditObjectNode, "runs the agent's checks on the node"},
	"POST /api/v1/nodes/{uuid}/gpus/recheck":                  {store.AuditObjectNode, "asks the agent to check the node's cards again"},
	"POST /api/v1/nodes/{uuid}/recovery/probe":                {store.AuditObjectNode, "probes a node that is recovering, through its agent"},
	"POST /api/v1/nodes/{uuid}/runtime/restart":               {store.AuditObjectNode, "restarts the container runtime on the node, through its agent"},
	"POST /api/v1/nodes/{uuid}/upgrade":                       {store.AuditObjectNode, "with the agent upgrade service, queues the node in a batch, whose write records its own event; without it, sends a new agent binary to the node"},
	"POST /api/v1/images/nodes/{uuid}/preview-archive-path":   {store.AuditObjectNode, "reads an image archive at a path on the node, through its agent"},
	"POST /api/v1/images/nodes/{uuid}/runtime-images/inspect": {store.AuditObjectNode, "inspects an image in the node's container runtime, through its agent"},
	"POST /api/v1/images/{id}/nodes/{uuid}/inspect":           {store.AuditObjectNode, "inspects the image in the node's container runtime, through its agent"},
	"DELETE /api/v1/images/{id}/nodes/{uuid}":                 {store.AuditObjectNode, "removes the image from the node's container runtime, through its agent"},
	"POST /api/v1/images/{id}/nodes/{uuid}/cancel":            {store.AuditObjectNode, "cancels the image fetch the node's agent runs"},
	"POST /api/v1/images/{id}/nodes/{uuid}/sync":              {store.AuditObjectNode, "starts a peer transfer of the image to the node, which the transfer service drives"},
	"POST /api/v1/images/{id}/nodes/{uuid}/sync/probe":        {store.AuditObjectNode, "probes the peer transfer of the image between two agents"},
	"POST /api/v1/images/{id}/nodes/{uuid}/sync/retry":        {store.AuditObjectNode, "retries the peer transfer of the image to the node"},
	"POST /api/v1/models/local/preview":                       {"", "reads a model directory on a node, through its agent"},
	"POST /api/v1/models/{id}/nodes/{uuid}/sync":              {store.AuditObjectNode, "starts a peer transfer of the model to the node, which the transfer service drives"},
	"POST /api/v1/models/{id}/nodes/{uuid}/sync/cancel":       {store.AuditObjectNode, "cancels the peer transfer of the model to the node"},
	"POST /api/v1/models/{id}/nodes/{uuid}/sync/probe":        {store.AuditObjectNode, "probes the peer transfer of the model between two agents"},
	"POST /api/v1/models/{id}/nodes/{uuid}/cache/retry":       {store.AuditObjectNode, "retries copying the model into the node's cache"},
	"POST /api/v1/models/{id}/copy":                           {store.AuditObjectModel, "copies the model's files between storages, which the transfer service drives"},
	"POST /api/v1/pull/source-rules/test":                     {"", "asks a node's agent to reach a source through the rules"},
	"POST /api/v1/benchmarks/models":                          {"", "lists the models an endpoint serves, from a node's agent or the server"},
	"POST /api/v1/benchmarks/probe":                           {"", "sends a probe request to an endpoint, from a node's agent or the server"},
	"POST /api/v1/diagnostics/bundles":                        {"", "collects a diagnostics bundle from the server and the agents into files"},
	"POST /api/v1/diagnostics/debug-session":                  {"", "starts debug logging on the server and the agents"},
	"DELETE /api/v1/diagnostics/debug-session":                {"", "stops debug logging on the server and the agents"},
	"POST /api/v1/storages/{id}/scan":                         {store.AuditObjectStorage, "lists the storage's directories through a node's agent; the core database then marks the model files it no longer finds"},
	"DELETE /api/v1/storages/{id}/cache":                      {store.AuditObjectStorage, "deletes the storage's cached files on its nodes through their agents; the cache rows follow what each agent reports (invalidated, deleting, deleted)"},
	"DELETE /api/v1/models/{id}/nodes/{uuid}":                 {store.AuditObjectNode, "removes the model's files from the node through its agent; the core database then drops their row"},
	"DELETE /api/v1/models/{id}/storages/{storage_id}":        {store.AuditObjectStorage, "deletes the model's files on the storage through a node's agent, and its nodes' caches of them; the core database then drops their rows"},
	"POST /api/v1/models/{id}/download/cancel":                {store.AuditObjectModel, "cancels the download the node's agent runs and removes what it wrote"},
	"POST /api/v1/storages/probe":                             {"", "probes a storage path from nodes, through their agents"},
	"POST /api/v1/storages/{id}/remount":                      {store.AuditObjectStorage, "remounts the storage on its nodes, through their agents"},
	"POST /api/v1/storages/{id}/files/mkdir":                  {store.AuditObjectStorage, "makes a directory on the storage, through a node's agent"},
	"POST /api/v1/storages/{id}/files/rename":                 {store.AuditObjectStorage, "renames a file on the storage, through a node's agent"},
	"PUT /api/v1/storages/{id}/files/upload":                  {store.AuditObjectStorage, "writes a file on the storage, through a node's agent"},
	"DELETE /api/v1/storages/{id}/files":                      {store.AuditObjectStorage, "deletes a file on the storage, through a node's agent"},
	// Outside systems: cloud APIs, clusters, registries, model sources.
	"POST /api/v1/providers/test":               {"", "calls the cloud provider's API with the credentials given"},
	"POST /api/v1/providers/{id}/test":          {store.AuditObjectProvider, "calls the cloud provider's API with the account's credentials"},
	"POST /api/v1/providers/{id}/install":       {store.AuditObjectProvider, "installs an agent on a cloud instance through the provider's API"},
	"POST /api/v1/providers/{id}/sync":          {store.AuditObjectProvider, "reads the account's instances from the provider's API; the account's instance rows and state follow what the API answered"},
	"POST /api/v1/kube/precheck":                {"", "checks a Kubernetes cluster through its API"},
	"POST /api/v1/kube/clusters/{uuid}/apply":   {store.AuditObjectKubeCluster, "applies the agent manifest to the cluster through the provider"},
	"POST /api/v1/kube/clusters/{uuid}/remove":  {store.AuditObjectKubeCluster, "removes the agent manifest from the cluster through the provider"},
	"POST /api/v1/slurm/clusters/{uuid}/apply":  {store.AuditObjectSlurmCluster, "runs the setup on the Slurm cluster through the provider"},
	"POST /api/v1/slurm/clusters/{uuid}/remove": {store.AuditObjectSlurmCluster, "runs the removal on the Slurm cluster through the provider"},
	"POST /api/v1/pull/credentials/{id}/test":   {store.AuditObjectPullCredential, "signs in to the source with the stored login"},
	"POST /api/v1/images/preview-archive-url":   {"", "fetches an image archive's header from an outside URL"},
	"POST /api/v1/models/preview-url":           {"", "fetches a model's metadata from an outside URL"},
	"POST /api/v1/server/outbound-policy/check": {"", "connects to an outside address under the outbound policy"},
	"POST /api/v1/telemetry/export/test":        {"", "sends a test export to the collector given"},
	"POST /api/v1/ai/configs/test":              {"", "sends a test request to the model service given"},
	// The plugin host: package files, processes and their pushed state.
	"POST /api/v1/plugins/install":           {"", "installs a plugin package's files and starts its process"},
	"POST /api/v1/plugins/{id}/upgrade":      {store.AuditObjectPlugin, "replaces the plugin's package files and restarts its process"},
	"POST /api/v1/plugins/{id}/rollback":     {store.AuditObjectPlugin, "restores the plugin's previous package files and restarts its process"},
	"POST /api/v1/plugins/{id}/enable":       {store.AuditObjectPlugin, "starts the plugin's process"},
	"POST /api/v1/plugins/{id}/disable":      {store.AuditObjectPlugin, "stops the plugin's process"},
	"POST /api/v1/plugins/{id}/restart":      {store.AuditObjectPlugin, "restarts the plugin's process"},
	"DELETE /api/v1/plugins/{id}":            {store.AuditObjectPlugin, "stops the plugin and removes its package files and, with purge, its data"},
	"POST /api/v1/plugins/overrides":         {"", "overrides a plugin's pushed state in the plugin host, which keeps the override in the core database with its pushed state"},
	"DELETE /api/v1/plugins/overrides/{oid}": {store.AuditObjectPluginOverride, "removes an override of a plugin's pushed state in the plugin host, which drops it from the core database with its pushed state"},
	// Files under the data directory and the server's own process.
	"POST /api/v1/benchmarks/datasets/import":   {"", "saves a benchmark dataset file under the data directory"},
	"POST /api/v1/benchmarks/tokenizers/import": {"", "saves a tokenizer file under the data directory"},
	"PUT /api/v1/server/listen":                 {"", "writes the listen addresses to server.yaml and rebinds them"},
	"PUT /api/v1/server/outbound-policy":        {"", "writes the outbound policy to server.yaml"},
	"PUT /api/v1/updates/auto-check":            {"", "writes the update check switch to server.yaml"},
	"PUT /api/v1/updates/channel":               {"", "writes the update channel to server.yaml"},
	"PUT /api/v1/usage-report/enabled":          {"", "writes the usage report switch to server.yaml"},
	"POST /api/v1/server/restart":               {"", "exits the server process for its service manager to start again"},
	"POST /api/v1/updates/server":               {"", "replaces the server binary with a release from the channel"},
	"POST /api/v1/updates/server/upload":        {"", "replaces the server binary with the uploaded one"},
	"PUT /api/v1/experience/enabled":            {"", "starts or stops the experience environment's process"},
	"POST /api/v1/experience/reset":             {"", "starts the experience environment again from its initial data"},
	"POST /api/v1/experience/password":          {"", "writes a new password for the experience environment's console"},
}
