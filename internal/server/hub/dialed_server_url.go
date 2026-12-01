package hub

// DialedServerURL is the server address the node's agent reported dialing for
// its live connection, or "" when the node is offline, the server dials it,
// or its agent predates the report. It is never stored: anyone holding the
// node's token could report any address, so an operator adopts it as the
// node's server_url (PUT /api/v1/nodes/{uuid}/server-url).
func (h *Hub) DialedServerURL(uuid string) string {
	s := h.session(uuid)
	if s == nil {
		return ""
	}
	return s.dialedServerURL
}
