import { APIError, apiErrorText, productMessageText, type APIErrorTranslator, type ProductMessage } from "../../apiError";
import type { ModelDirFinding } from "../../storageTypes";

// A node directory's registration check answers with findings (check id,
// status, path, the node's own detail); this renders them in the reader's
// language. Check ids of the recognizer's issues share the storage scan's
// wording; the rest are the registration's own.

/** One finding: where, what (by its check id) and the node's detail. */
export function modelDirFindingText(t: APIErrorTranslator, finding: ModelDirFinding): string {
  const scanned = t(`storage:scan.metadataIssue.${finding.check}`, { defaultValue: finding.check });
  const what = t(`register.finding.${finding.check}`, { defaultValue: scanned });
  const where = finding.path && finding.path !== "." ? `${finding.path}: ` : "";
  const blocking = finding.status === "fail" ? ` [${t("register.findingBlocking", {})}]` : "";
  return `${where}${what}${finding.detail ? ` (${finding.detail})` : ""}${blocking}`;
}

/** Findings one per line, as the registration dialogs list them. */
export function modelDirFindingsText(t: APIErrorTranslator, findings: ModelDirFinding[] = []): string {
  return findings.map((finding) => `- ${modelDirFindingText(t, finding)}`).join("\n");
}

const common = (t: APIErrorTranslator): APIErrorTranslator => (key, options) => t(key, { ns: "common", ...options });

function withFindings(t: APIErrorTranslator, text: string, code: string, params?: Record<string, unknown>): string {
  const findings = code === "MODEL_DIRECTORY_REJECTED" ? params?.findings as ModelDirFinding[] | undefined : undefined;
  return findings?.length ? `${text}\n${modelDirFindingsText(t, findings)}` : text;
}

/** An error from registering a node directory: what the check found when it
 * refused the directory, the error's own text otherwise. */
export function localRegistrationErrorText(t: APIErrorTranslator, error: unknown): string {
  const text = apiErrorText(common(t), error);
  return error instanceof APIError ? withFindings(t, text, error.code, error.params) : text;
}

/** A storage import's failure: its error detail with the check's findings,
 * or its plain error text when the server gave no detail. */
export function storageImportErrorText(t: APIErrorTranslator, detail: ProductMessage | undefined, error: string | undefined): string {
  if (!detail) return error ?? "";
  return withFindings(t, productMessageText(common(t), detail), detail.code, detail.params);
}
