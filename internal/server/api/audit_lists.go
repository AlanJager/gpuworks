package api

// auditNoEffect is the closed list of write routes with an action that are
// not audited (ADR 0104 decision 4), each with why: they compute in the
// server and change no state, touch no node and no outside system, and the
// console calls some of them on every change of a form; or their volume
// grows with traffic rather than with operations (inference, the
// assistant's question, MCP), which would void the estimate of decision 8.
// A route here never appends an event, refused or not.
var auditNoEffect = map[string]string{
	"POST /api/v1/evaluate":                          "evaluates a deployment form; the console calls it after every change of a draft",
	"POST /api/v1/networks/{id}/tests/estimate":      "estimates a network test's duration from the request; runs nothing",
	"POST /api/v1/inference-templates/evaluate":      "evaluates a catalog against the server's facts; imports nothing",
	"POST /api/v1/deployments/{id}/units/suggest":    "proposes nodes for one more replica; writes nothing",
	"POST /api/v1/deployments/{id}/catalog-template": "exports a deployment as a template in the response; the import is its own route",
	"POST /api/v1/ai/ask":                            "a question to an outside model: its volume follows use, and it changes no core state",
	"POST /api/v1/mcp":                               "MCP serves read-only tools; its volume follows use",
	"CONNECT /api/v1/playground/v1/*":                "inference, like the gateway's /v1 (metered, ADR 0103)",
	"DELETE /api/v1/playground/v1/*":                 "inference, like the gateway's /v1 (metered, ADR 0103)",
	"PATCH /api/v1/playground/v1/*":                  "inference, like the gateway's /v1 (metered, ADR 0103)",
	"POST /api/v1/playground/v1/*":                   "inference, like the gateway's /v1 (metered, ADR 0103)",
	"PUT /api/v1/playground/v1/*":                    "inference, like the gateway's /v1 (metered, ADR 0103)",
	"QUERY /api/v1/playground/v1/*":                  "inference, like the gateway's /v1 (metered, ADR 0103)",
	"TRACE /api/v1/playground/v1/*":                  "inference, like the gateway's /v1 (metered, ADR 0103)",
}
