package provider

// The states an account is in: valid until listing its instances fails,
// invalid from then until a listing or an edit of its credentials succeeds.
// The platform list shows and filters by them, and the overview counts the
// invalid ones as needing attention.
const (
	AccountValid   = "valid"
	AccountInvalid = "invalid"
)

// AccountStates are every account state, in the order a filter lists them.
func AccountStates() []string { return []string{AccountValid, AccountInvalid} }
