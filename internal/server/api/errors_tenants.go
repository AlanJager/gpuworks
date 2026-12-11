package api

// The codes of creating and renaming tenants (ADR 0136 decision 11.2).
const (
	// ErrorTenantSlugInvalid: the slug is not {min} to {max} characters of
	// a-z, 0-9 and -, starting with a letter and not ending with -.
	ErrorTenantSlugInvalid = "TENANT_SLUG_INVALID"
	// ErrorTenantSlugTaken: another tenant has the slug {slug}.
	ErrorTenantSlugTaken = "TENANT_SLUG_TAKEN"
	// ErrorTenantNameInvalid: the name is empty, or longer than {max}
	// characters once trimmed, or holds a control character.
	ErrorTenantNameInvalid = "TENANT_NAME_INVALID"
)
