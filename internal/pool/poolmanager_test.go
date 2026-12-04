package pool

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestPoolManager_RoundRobin(t *testing.T) {
	ln1 := startMockBackend(t)
	defer ln1.Close()
	ln2 := startMockBackend(t)
	defer ln2.Close()

	pm := NewPoolManager(PoolManagerConfig{
		PrimaryAddr:     ln1.Addr().String(),
		ReplicaAddrs:    []string{ln1.Addr().String(), ln2.Addr().String()},
		PrimarySize:     5,
		ReplicaSize:     5,
		IdleTimeout:     60 * time.Second,
		CleanupInterval: 30 * time.Second,
	})
	defer pm.Close()

	ctx := context.Background()

	// Get two RO connections — should round-robin between replicas
	conn1, pool1, err := pm.GetRO(ctx)
	if err != nil {
		t.Fatalf("GetRO() #1 error: %v", err)
	}
	pm.PutRO(conn1, pool1)

	conn2, pool2, err := pm.GetRO(ctx)
	if err != nil {
		t.Fatalf("GetRO() #2 error: %v", err)
	}
	pm.PutRO(conn2, pool2)

	if pool1.Address() == pool2.Address() {
		t.Error("expected round-robin to different replicas")
	}
}

func TestPoolManager_FallbackToPrimary(t *testing.T) {
	ln := startMockBackend(t)
	defer ln.Close()

	pm := NewPoolManager(PoolManagerConfig{
		PrimaryAddr:     ln.Addr().String(),
		ReplicaAddrs:    []string{}, // no replicas
		PrimarySize:     5,
		ReplicaSize:     5,
		IdleTimeout:     60 * time.Second,
		CleanupInterval: 30 * time.Second,
	})
	defer pm.Close()

	ctx := context.Background()
	conn, _, err := pm.GetRO(ctx)
	if err != nil {
		t.Fatalf("GetRO() should fallback to primary: %v", err)
	}
	if conn == nil {
		t.Fatal("expected non-nil connection from primary fallback")
	}
	pm.PutRW(conn)
}

func TestPoolManager_UnhealthyReplicaSkipped(t *testing.T) {
	ln1 := startMockBackend(t)
	defer ln1.Close()
	ln2 := startMockBackend(t)
	defer ln2.Close()

	pm := NewPoolManager(PoolManagerConfig{
		PrimaryAddr:     ln1.Addr().String(),
		ReplicaAddrs:    []string{ln1.Addr().String(), ln2.Addr().String()},
		PrimarySize:     5,
		ReplicaSize:     5,
		IdleTimeout:     60 * time.Second,
		CleanupInterval: 30 * time.Second,
	})
	defer pm.Close()

	// Mark first replica as unhealthy
	pm.ROPool[0].SetHealthy(false)

	ctx := context.Background()
	conn, p, err := pm.GetRO(ctx)
	if err != nil {
		t.Fatalf("GetRO() error: %v", err)
	}
	defer pm.PutRO(conn, p)

	// Should have gotten from the healthy replica (index 1)
	if p.Address() != ln2.Addr().String() {
		t.Errorf("expected connection from healthy replica %s, got %s", ln2.Addr().String(), p.Address())
	}
}

func TestPoolManager_HealthStatus(t *testing.T) {
	ln := startMockBackend(t)
	defer ln.Close()

	pm := NewPoolManager(PoolManagerConfig{
		PrimaryAddr:     ln.Addr().String(),
		ReplicaAddrs:    []string{ln.Addr().String()},
		PrimarySize:     5,
		ReplicaSize:     5,
		IdleTimeout:     60 * time.Second,
		CleanupInterval: 30 * time.Second,
	})
	defer pm.Close()

	status := pm.HealthStatus()
	for name, healthy := range status {
		if !healthy {
			t.Errorf("backend %s should be healthy", name)
		}
	}
}

func TestPoolManager_ReloadReplicas(t *testing.T) {
	ln1 := startMockBackend(t)
	defer ln1.Close()
	ln2 := startMockBackend(t)
	defer ln2.Close()
	ln3 := startMockBackend(t)
	defer ln3.Close()

	pm := NewPoolManager(PoolManagerConfig{
		PrimaryAddr:     ln1.Addr().String(),
		ReplicaAddrs:    []string{ln2.Addr().String()},
		PrimarySize:     5,
		ReplicaSize:     5,
		IdleTimeout:     60 * time.Second,
		CleanupInterval: 30 * time.Second,
	})
	defer pm.Close()

	// Verify 1 replica
	if len(pm.ROPool) != 1 {
		t.Fatalf("expected 1 replica, got %d", len(pm.ROPool))
	}

	// Reload with 2 replicas
	if err := pm.ReloadReplicas(
		[]string{ln2.Addr().String(), ln3.Addr().String()},
		5, 60*time.Second, 30*time.Second, nil,
	); err != nil {
		t.Fatalf("ReloadReplicas() error: %v", err)
	}

	if len(pm.ROPool) != 2 {
		t.Fatalf("expected 2 replicas after reload, got %d", len(pm.ROPool))
	}
}

func TestPoolManager_ReloadRemovesPool_ReturnedConnClosed(t *testing.T) {
	primary := startMockBackend(t)
	defer primary.Close()
	replica1 := startMockBackend(t)
	defer replica1.Close()
	replica2 := startMockBackend(t)
	defer replica2.Close()

	pm := NewPoolManager(PoolManagerConfig{
		PrimaryAddr:     primary.Addr().String(),
		ReplicaAddrs:    []string{replica1.Addr().String()},
		PrimarySize:     5,
		ReplicaSize:     5,
		IdleTimeout:     60 * time.Second,
		CleanupInterval: 30 * time.Second,
	})
	defer pm.Close()

	ctx := context.Background()

	// Old session checks out a connection from the current replica pool.
	conn, oldPool, err := pm.GetRO(ctx)
	if err != nil {
		t.Fatalf("GetRO() error: %v", err)
	}
	if oldPool.Address() != replica1.Addr().String() {
		t.Fatalf("expected connection from %s, got %s", replica1.Addr().String(), oldPool.Address())
	}

	// Reload swaps the replica set; the old pool is removed and closed.
	if err := pm.ReloadReplicas(
		[]string{replica2.Addr().String()},
		5, 60*time.Second, 30*time.Second, nil,
	); err != nil {
		t.Fatalf("ReloadReplicas() error: %v", err)
	}
	if !oldPool.IsClosed() {
		t.Fatal("removed replica pool should be closed after reload")
	}

	// The old session finishes its request and returns the connection. It must
	// be closed, not added to the removed pool, and the count must balance.
	pm.PutRO(conn, oldPool)

	if !connIsClosed(conn) {
		t.Error("connection returned to a removed pool must be closed")
	}
	if got := oldPool.ActiveCount(); got != 0 {
		t.Errorf("removed pool ActiveCount = %d, want 0", got)
	}
	if got := oldPool.IdleCount(); got != 0 {
		t.Errorf("removed pool IdleCount = %d, want 0 (connection leaked into dead pool)", got)
	}

	// New sessions use the new replica set.
	conn2, newPool, err := pm.GetRO(ctx)
	if err != nil {
		t.Fatalf("GetRO() after reload error: %v", err)
	}
	if newPool.Address() != replica2.Addr().String() {
		t.Errorf("expected new sessions to use %s, got %s", replica2.Addr().String(), newPool.Address())
	}
	pm.PutRO(conn2, newPool)
}

func TestPoolManager_ReloadInvalidKeepsOldSet(t *testing.T) {
	primary := startMockBackend(t)
	defer primary.Close()
	replica := startMockBackend(t)
	defer replica.Close()

	pm := NewPoolManager(PoolManagerConfig{
		PrimaryAddr:     primary.Addr().String(),
		ReplicaAddrs:    []string{replica.Addr().String()},
		PrimarySize:     5,
		ReplicaSize:     5,
		IdleTimeout:     60 * time.Second,
		CleanupInterval: 30 * time.Second,
	})
	defer pm.Close()

	oldPool := pm.ROPool[0]

	// Empty address → reload fails, old set preserved.
	if err := pm.ReloadReplicas([]string{""}, 5, 60*time.Second, 30*time.Second, nil); err == nil {
		t.Error("ReloadReplicas with empty address should fail")
	}
	// Duplicate addresses → reload fails, old set preserved.
	dup := replica.Addr().String()
	if err := pm.ReloadReplicas([]string{dup, dup}, 5, 60*time.Second, 30*time.Second, nil); err == nil {
		t.Error("ReloadReplicas with duplicate addresses should fail")
	}

	if len(pm.ROPool) != 1 || pm.ROPool[0] != oldPool {
		t.Error("failed reload must keep the existing replica set")
	}
	if oldPool.IsClosed() {
		t.Error("failed reload must not close the existing pools")
	}

	// The old set still serves traffic.
	ctx := context.Background()
	conn, p, err := pm.GetRO(ctx)
	if err != nil {
		t.Fatalf("GetRO() after failed reload error: %v", err)
	}
	if p != oldPool {
		t.Error("GetRO() after failed reload should use the original pool")
	}
	pm.PutRO(conn, p)
}

func TestPoolManager_ReloadKeepsExistingPool(t *testing.T) {
	primary := startMockBackend(t)
	defer primary.Close()
	replica1 := startMockBackend(t)
	defer replica1.Close()
	replica2 := startMockBackend(t)
	defer replica2.Close()

	pm := NewPoolManager(PoolManagerConfig{
		PrimaryAddr:     primary.Addr().String(),
		ReplicaAddrs:    []string{replica1.Addr().String()},
		PrimarySize:     5,
		ReplicaSize:     5,
		IdleTimeout:     60 * time.Second,
		CleanupInterval: 30 * time.Second,
	})
	defer pm.Close()

	kept := pm.ROPool[0]

	if err := pm.ReloadReplicas(
		[]string{replica1.Addr().String(), replica2.Addr().String()},
		5, 60*time.Second, 30*time.Second, nil,
	); err != nil {
		t.Fatalf("ReloadReplicas() error: %v", err)
	}

	if pm.ROPool[0] != kept {
		t.Error("pool for an address that survives the reload should be reused")
	}
	if kept.IsClosed() {
		t.Error("surviving pool must not be closed by reload")
	}
}

func TestPoolManager_GetRW(t *testing.T) {
	ln := startMockBackend(t)
	defer ln.Close()

	pm := NewPoolManager(PoolManagerConfig{
		PrimaryAddr:     ln.Addr().String(),
		ReplicaAddrs:    []string{},
		PrimarySize:     5,
		ReplicaSize:     5,
		IdleTimeout:     60 * time.Second,
		CleanupInterval: 30 * time.Second,
	})
	defer pm.Close()

	ctx := context.Background()
	conn, err := pm.GetRW(ctx)
	if err != nil {
		t.Fatalf("GetRW() error: %v", err)
	}
	if conn == nil {
		t.Fatal("expected non-nil connection")
	}
	pm.PutRW(conn)
}

// Integration test: simulate a proxy-like flow
func TestPoolManager_ProxyFlow(t *testing.T) {
	primary := startMockBackend(t)
	defer primary.Close()
	replica := startMockBackend(t)
	defer replica.Close()

	pm := NewPoolManager(PoolManagerConfig{
		PrimaryAddr:     primary.Addr().String(),
		ReplicaAddrs:    []string{replica.Addr().String()},
		PrimarySize:     5,
		ReplicaSize:     5,
		IdleTimeout:     60 * time.Second,
		CleanupInterval: 30 * time.Second,
	})
	defer pm.Close()

	ctx := context.Background()

	// Simulate: auth goes to primary
	rwConn, err := pm.GetRW(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate: SELECT goes to replica
	roConn, roPool, err := pm.GetRO(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate: write data
	_, err = rwConn.Write([]byte("INSERT INTO test VALUES (1)"))
	if err != nil {
		t.Fatal(err)
	}

	// Simulate: read data
	_, err = roConn.Write([]byte("SELECT * FROM test"))
	if err != nil {
		t.Fatal(err)
	}

	// Return connections
	pm.PutRW(rwConn)
	pm.PutRO(roConn, roPool)

	// Verify connections are back in pool
	if pm.RWPool.IdleCount() == 0 {
		t.Error("expected idle RW connection after put")
	}
}

// Concurrent access test
func TestPoolManager_Concurrent(t *testing.T) {
	ln := startMockBackend(t)
	defer ln.Close()

	pm := NewPoolManager(PoolManagerConfig{
		PrimaryAddr:     ln.Addr().String(),
		ReplicaAddrs:    []string{ln.Addr().String()},
		PrimarySize:     10,
		ReplicaSize:     10,
		IdleTimeout:     60 * time.Second,
		CleanupInterval: 30 * time.Second,
	})
	defer pm.Close()

	ctx := context.Background()
	done := make(chan struct{})

	for i := 0; i < 20; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 10; j++ {
				var conn net.Conn
				var err error
				var p *Pool

				if j%2 == 0 {
					conn, err = pm.GetRW(ctx)
					if err == nil {
						pm.PutRW(conn)
					}
				} else {
					conn, p, err = pm.GetRO(ctx)
					if err == nil {
						pm.PutRO(conn, p)
					}
				}
			}
		}()
	}

	for i := 0; i < 20; i++ {
		<-done
	}
}
