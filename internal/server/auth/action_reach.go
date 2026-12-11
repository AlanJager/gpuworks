package auth

// ActionReach is how far the request's credential reaches past what its
// user may: a platform token's scope (ADR 0041, ADR 0133) reaches only the
// actions whose effect is within the scope - a core action's effect as the
// server registers it for the action, an extension action's by the routes
// it mounted. The server fills it when it authenticates a platform token
// whose scope is narrower than write; a login session and a write token
// carry none.
//
// It narrows what the caller is offered (Offers), never what a route lets
// through: a request is checked against its own route's effect when it is
// made, so a preview of a write stays open to a read token while the action
// is not offered.
type ActionReach interface {
	// Takes reports whether core action a's registered effect is within the
	// reach; an action with no registered effect is irreversible.
	Takes(a Action) bool
	// TakesExtension reports whether every route of extension's action is
	// within the reach.
	TakesExtension(extension, action string) bool
}

// Offers reports whether the caller is offered action a now: what DTO
// action fields and the console's action set show (ADR 0101 decision 11).
// It is May narrowed by the credential's reach, so a field never offers
// what the request's token would be refused.
func (c Claims) Offers(a Action) bool {
	return c.May(a) && (c.Reach == nil || c.Reach.Takes(a))
}

// OffersExtension is Offers for action of extension's namespace: what the
// restrictions leave to the caller (MayExtension) narrowed by the
// credential's reach. The route's access level, the role ceiling of an
// extension's action, is the extension's to have checked: a handler only
// runs for a caller the route's level lets in.
func (c Claims) OffersExtension(extension, action string) bool {
	return c.MayExtension(extension, action) && (c.Reach == nil || c.Reach.TakesExtension(extension, action))
}
