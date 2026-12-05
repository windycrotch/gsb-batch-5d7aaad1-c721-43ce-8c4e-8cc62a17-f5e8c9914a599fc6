package protocol

const (
	TypeControl     = "control"
	TypeData        = "data"
	ErrUnauthorized = "unauthorized: invalid or missing auth token"
)

// TunnelRequest is sent by the client when connecting to the server.
// Type determines the purpose: TypeControl for registration, TypeData for proxying.
type TunnelRequest struct {
	// Subdomain is the desired subdomain. If empty, server will assign a random one.
	Subdomain string `json:"subdomain,omitempty"`
	Type      string `json:"type"`            // "control" or "data"
	Token     string `json:"token,omitempty"` // optional auth token for self-hosted server

	// SessionSecret is the session identity issued by the server at registration
	// (returned in TunnelResponse.SessionSecret). A client presents it when
	// opening TypeData sockets so the server can attribute the connection to
	// the exact registration generation.
	SessionSecret string `json:"session_secret,omitempty"`

	// SessionID is an explicit alias for the server-issued session identity.
	// Servers accept either SessionSecret or SessionID on TypeData sockets;
	// registration responses populate both with the same generation token.
	SessionID string `json:"session_id,omitempty"`
}

// TunnelResponse is sent by the server after registration.
type TunnelResponse struct {
	// Subdomain is the assigned subdomain.
	Subdomain string `json:"subdomain"`
	PublicURL string `json:"public_url"`

	// SessionSecret / SessionID are the fresh, per-generation session identity
	// issued by the server. Re-registering the same subdomain yields a new
	// value; data sockets presenting an older value are rejected.
	SessionSecret string `json:"session_secret,omitempty"` // session secret issued by the server
	SessionID     string `json:"session_id,omitempty"`     // explicit session generation id

	MaxConnections int    `json:"max_connections,omitempty"` // server-advertised maximum data connections for this tunnel.
	Error          string `json:"error,omitempty"`
}
