import { getJSON, sendJSON } from "../http";
import type { AuthUser, SignInOptions } from "../auth";

export const authApi = {
  me: () => getJSON<AuthUser>("/api/v1/auth/me"),
  /** Unauthenticated: the sign-in page renders it as is; tenant is the slug of a tenant's sign-in page. */
  signInOptions: (tenant?: string) =>
    getJSON<SignInOptions>(tenant === undefined ? "/api/v1/auth/sign-in-options" : `/api/v1/auth/sign-in-options?tenant=${encodeURIComponent(tenant)}`),
  /** Replaces the signed-in user's password and ends all of their sessions. */
  changePassword: (currentPassword: string, newPassword: string) =>
    sendJSON<{ status: string }>("POST", "/api/v1/auth/password", { current_password: currentPassword, new_password: newPassword }),
  /** Sets the signed-in account's own display name ("" clears it); answers what /auth/me answers. */
  setDisplayName: (displayName: string) => sendJSON<AuthUser>("PUT", "/api/v1/auth/display-name", { display_name: displayName }),
};
