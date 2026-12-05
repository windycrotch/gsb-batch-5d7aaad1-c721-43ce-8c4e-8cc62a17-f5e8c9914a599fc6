package daemon

import (
	"fmt"
	"slices"
	"sync"

	"github.com/mark3labs/mcp-go/client"

	"github.com/mozilla-ai/mcpd/internal/contracts"
	"github.com/mozilla-ai/mcpd/internal/domain"
)

// ClientManager holds active client connections and their associated tool lists.
// It is safe for concurrent use by multiple goroutines.
// NewClientManager should be used to create instances of ClientManager.
type ClientManager struct {
	mu sync.RWMutex

	// servers is keyed by each server name's key, so a lookup does not depend on case.
	servers map[string]managedServer

	// lifecycle holds one RWMutex per server name key. The read side is taken by
	// every request/health-check that uses a connection (via AcquireLease), and
	// the write side is taken by a reload's connection handoff (stop+start).
	// Holding the write lock across a handoff guarantees no in-flight user of
	// the old connection is still inside a Ping/CallTool when it is closed, and
	// that a request arriving in the swap gap observes either the old or the new
	// registered connection rather than a detached/closed one.
	lifecycle sync.Map // string -> *sync.RWMutex
}

// managedServer is what ClientManager knows about one running server.
type managedServer struct {
	client client.MCPClient

	// name is the server name as configured, which is the form reported to a client.
	name domain.ServerName

	// tools are the tool names the operator allowed for this server.
	tools []domain.ToolName
}

// clientLease pins one managed connection for the duration of a request.
type clientLease struct {
	cm     *ClientManager
	key    string
	client client.MCPClient
	tools  []domain.ToolName

	releaseOnce sync.Once
}

// Client returns the pinned MCP client.
func (l *clientLease) Client() client.MCPClient {
	return l.client
}

// Tools returns a copy of the pinned allowed tool names.
func (l *clientLease) Tools() []domain.ToolName {
	return slices.Clone(l.tools)
}

// Release releases the lifecycle read lock. It is safe to call multiple times.
func (l *clientLease) Release() {
	l.releaseOnce.Do(func() {
		l.cm.lifecycleLock(l.key).RUnlock()
	})
}

// NewClientManager creates an empty, concurrency-safe ClientManager.
func NewClientManager() *ClientManager {
	return &ClientManager{
		servers: make(map[string]managedServer),
	}
}

// lifecycleLock returns the per-key lifecycle RWMutex, creating it on first use.
func (cm *ClientManager) lifecycleLock(key string) *sync.RWMutex {
	if lock, ok := cm.lifecycle.Load(key); ok {
		return lock.(*sync.RWMutex)
	}

	lock, _ := cm.lifecycle.LoadOrStore(key, &sync.RWMutex{})
	return lock.(*sync.RWMutex)
}

// AcquireLease pins the connection currently registered for name. The lease
// holds the key's lifecycle read lock until Release, so a concurrent reload
// handoff for the same server cannot close the pinned connection.
// It returns false when the server is not registered.
func (cm *ClientManager) AcquireLease(name domain.ServerName) (contracts.ClientLease, bool) {
	key := name.Key()
	lock := cm.lifecycleLock(key)
	lock.RLock()

	cm.mu.RLock()
	entry, ok := cm.servers[key]
	cm.mu.RUnlock()

	if !ok {
		lock.RUnlock()
		return nil, false
	}

	return &clientLease{
		cm:     cm,
		key:    key,
		client: entry.client,
		tools:  slices.Clone(entry.tools),
	}, true
}

// WithKeyWriteLock runs fn while holding the per-key lifecycle write lock.
// A reload uses this to make a stop+start handoff atomic with respect to
// leases and health pings. The lock is not reentrant: fn must not call back
// into methods that acquire the same key lock.
func (cm *ClientManager) WithKeyWriteLock(name domain.ServerName, fn func() error) error {
	lock := cm.lifecycleLock(name.Key())
	lock.Lock()
	defer lock.Unlock()

	return fn()
}

// Add registers a client and its tools under the given server name.
// The name is indexed by its key and stored as given, so a lookup does not depend on case while the
// configured name is what gets reported.
// This method is safe for concurrent use.
func (cm *ClientManager) Add(name domain.ServerName, c client.MCPClient, tools []domain.ToolName) {
	entry := managedServer{
		client: c,
		name:   name,
		tools:  slices.Clone(tools),
	}

	cm.mu.Lock()
	defer cm.mu.Unlock()
	cm.servers[name.Key()] = entry
}

// Client returns the client for the given server name.
// It returns a boolean to indicate whether the client was found.
// This method is safe for concurrent use.
func (cm *ClientManager) Client(name domain.ServerName) (client.MCPClient, bool) {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	entry, ok := cm.servers[name.Key()]

	return entry.client, ok
}

// List returns all known server names, each as it was configured.
// This method is safe for concurrent use.
func (cm *ClientManager) List() []domain.ServerName {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	names := make([]domain.ServerName, 0, len(cm.servers))
	for _, entry := range cm.servers {
		names = append(names, entry.name)
	}

	return names
}

// Remove deletes the client and its tools by server name.
// This method is safe for concurrent use.
func (cm *ClientManager) Remove(name domain.ServerName) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	delete(cm.servers, name.Key())
}

// Tools returns a copy of the allowed tool names for the given server, each as the operator configured it.
// It returns a boolean to indicate whether the tools were found.
// This method is safe for concurrent use.
func (cm *ClientManager) Tools(name domain.ServerName) ([]domain.ToolName, bool) {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	entry, ok := cm.servers[name.Key()]

	return slices.Clone(entry.tools), ok
}

// UpdateTools updates the tools list for an existing server without restarting the client.
// Returns an error if the server is not found.
// This method is safe for concurrent use.
func (cm *ClientManager) UpdateTools(name domain.ServerName, tools []domain.ToolName) error {
	key := name.Key()

	cm.mu.Lock()
	defer cm.mu.Unlock()

	entry, ok := cm.servers[key]
	if !ok {
		return fmt.Errorf("server '%s' not found", name)
	}

	entry.tools = slices.Clone(tools)
	cm.servers[key] = entry

	return nil
}
