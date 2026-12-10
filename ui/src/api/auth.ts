import type { ProductMessage } from "../apiError";

export interface AuthUser {
  id: number;
  username: string;
  /** The account's display name, "" when it has none; /auth/me only. Not unique: show the username with it. */
  display_name?: string;
  role: string;
  /** The length a new password must have; /auth/me only. */
  password_policy?: { min_length: number; max_length: number };
  /** The effective local administrator floor; /auth/me only, display only. */
  local_admin?: boolean;
  /** Whether this session may set its own display name; /auth/me only, decided by the server. */
  can_set_display_name?: boolean;
}

/** GET /api/v1/auth/sign-in-options: how this server signs people in. */
export interface SignInOptions {
  /** "all", or "local_admin" when only local administrators use a password. */
  local_password: "all" | "local_admin";
  /** How the sign-in page shows the password form. */
  password_form: "shown" | "folded";
  /** Identity sources a user can sign in through now; empty for none. */
  entries: SignInEntry[];
  /** The refusal of this browser's last sign-in through an identity source, from its one-time cookie. */
  refusal?: ProductMessage;
  /** Why the page offers most people no way in now (IDENTITY_SOURCES_UNAVAILABLE, or IDENTITY_SOURCES_NOT_CONFIGURED when none is offered); absent otherwise. */
  notice?: ProductMessage;
}

/** One "sign in with ..." button: url is the core's sign-in start. */
export interface SignInEntry {
  source: string;
  label: string;
  icon?: string;
  url: string;
}
