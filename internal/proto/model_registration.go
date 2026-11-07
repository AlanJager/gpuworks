package proto

// ModelRegistrationCheck extends model.register_path for explicit forced
// registration. Failure is an execution/access failure, not model admission.
// Older agents omit this result; the server can still preserve their warning.
type ModelRegistrationCheck struct {
	Warning string `json:"warning,omitempty"`
	Failure string `json:"failure,omitempty"`
}
