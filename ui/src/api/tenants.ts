import type { ProductMessage } from "../apiError";
import type { ListPage } from "./http";

/** A tenant as GET /api/v1/tenants answers it (ADR 0136 decision 11.1). */
export interface Tenant {
  id: number;
  slug: string;
  name: string;
  /** "enabled" until tenants can be disabled. */
  state: string;
  created_at: string;
  /** The page the tenant's users sign in on: /login, or /t/<slug>/login. */
  sign_in_path: string;
  /** What the caller may do to this tenant now, decided by the server. */
  actions: { can_rename: boolean; can_disable: boolean; can_enable: boolean };
}

/** One page of GET /api/v1/tenants, with whether a tenant can be created now. */
export interface TenantPage extends ListPage<Tenant> {
  actions: { can_create: boolean };
  /** Why no tenant can be created now; null when one can. */
  create_refusal: ProductMessage | null;
}

/** The body of POST /api/v1/tenants; admin is the tenant's optional first administrator. */
export interface CreateTenantRequest {
  slug: string;
  name: string;
  admin?: { username: string; password?: string; display_name?: string };
}

/** POST /api/v1/tenants' answer: the tenant, and its first administrator when one was asked for. */
export interface CreatedTenant extends Tenant {
  admin: { id: number; username: string } | null;
}
