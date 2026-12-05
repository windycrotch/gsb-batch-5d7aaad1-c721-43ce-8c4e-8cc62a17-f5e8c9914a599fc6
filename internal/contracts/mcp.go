package contracts

import (
	"time"

	"github.com/mark3labs/mcp-go/client"

	"github.com/mozilla-ai/mcpd/internal/domain"
)

// MCPHealthMonitor provides a way to interact with the health status of MCP servers.
// A name is matched by its key, so a lookup does not depend on the case it is given in, and a record
// reports the name the server was configured with.
type MCPHealthMonitor interface {
	// Status returns the health status for a single tracked server.
	Status(name domain.ServerName) (domain.ServerHealth, error)

	// List returns a copy of all known server health records.
	List() []domain.ServerHealth

	// Update records a health check for a tracked server.
	Update(name domain.ServerName, status domain.HealthStatus, latency *time.Duration) error

	// Add registers a new server for health tracking.
	Add(name domain.ServerName)

	// Remove stops tracking health for a server and removes its health data.
	Remove(name domain.ServerName)
}

// MCPHealthSnapshotter is an optional MCPHealthMonitor capability used by a
// transactional reload to capture the pre-reload health state and restore it
// when a reload is rolled back.
type MCPHealthSnapshotter interface {
	MCPHealthMonitor

	// Snapshot returns a copy of every current health record keyed by server name key.
	Snapshot() map[string]domain.ServerHealth

	// Restore replaces the health record for the record's own name key.
	// It is used to put the pre-reload health state back after a failed reload.
	Restore(record domain.ServerHealth)
}

// ClientLease pins the client connection and allowed tool list for the duration
// of one request. While a lease is held, a concurrent reload cannot complete a
// connection handoff (stop/close), so the request never uses a closed connection.
// Release must be called when the request is finished (defer is recommended).
type ClientLease interface {
	// Client returns the pinned MCP client.
	Client() client.MCPClient

	// Tools returns a copy of the allowed tool names for the pinned connection.
	Tools() []domain.ToolName

	// Release releases the pin. It is safe to call more than once.
	Release()
}

// MCPClientLeaser is an optional MCPClientAccessor capability that hands out a
// lease pinning the current connection for the duration of a request. Accessors
// that do not implement it keep the plain Client/Tools lookup semantics.
type MCPClientLeaser interface {
	// AcquireLease returns a lease for the server's current connection.
	// It returns false if the server is not currently registered.
	AcquireLease(name domain.ServerName) (ClientLease, bool)
}

// MCPClientAccessor provides a way to interact with MCP servers through a client.
// A name is matched by its key, so a lookup does not depend on the case it is given in, and a server is
// reported under the name it was configured with.
type MCPClientAccessor interface {
	// Add registers a client and its tools by server name.
	Add(name domain.ServerName, c client.MCPClient, tools []domain.ToolName)

	// Client returns the client for the given server name.
	// It returns a boolean to indicate whether the client was found.
	Client(name domain.ServerName) (client.MCPClient, bool)

	// Tools returns the allowed tool names for the given server name.
	// It returns a boolean to indicate whether the tools were found.
	Tools(name domain.ServerName) ([]domain.ToolName, bool)

	// UpdateTools updates the tools list for an existing server without restarting the client.
	// Returns an error if the server is not found.
	UpdateTools(name domain.ServerName, tools []domain.ToolName) error

	// List returns all known server names.
	List() []domain.ServerName

	// Remove deletes the client and its tools by server name.
	Remove(name domain.ServerName)
}
