package api

// ErrorActionNotAllowed refuses an action outside the caller's role ceiling
// for a reason other than the level (ADR 0101 decision 4): params action,
// and extension for an extension's action. A refusal by the level alone
// stays ErrorAdministratorRequired.
const ErrorActionNotAllowed = "ACTION_NOT_ALLOWED"
