package api

// The codes of an account's display name (ADR 0135).
const (
	// ErrorDisplayNameInvalid: display_name is missing, not valid UTF-8,
	// longer than {max} characters once trimmed, or holds a control
	// character.
	ErrorDisplayNameInvalid = "DISPLAY_NAME_INVALID"
	// ErrorDisplayNameSetByIdentitySource: the account is linked to an
	// external identity, whose source decides its display name; an
	// administrator can still change it.
	ErrorDisplayNameSetByIdentitySource = "DISPLAY_NAME_SET_BY_IDENTITY_SOURCE"
)
