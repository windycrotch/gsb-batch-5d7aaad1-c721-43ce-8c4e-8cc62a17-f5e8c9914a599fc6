// Package node assembles one imece node: its identity, the network secret,
// the queue of work it gives, the jobs it takes, and the peer API between
// members over the p2p layer.
package node

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"imece/internal/blob"
	"imece/internal/identity"
	"imece/internal/p2p"
	"imece/internal/proto"
	"imece/internal/queue"
	"imece/internal/store"
)

// Files of a node directory.
const (
	nodeKeyFile = "node.key"
	secretFile  = "network.secret" // the network's secret, mode 0600
	dbFile      = "node.db"
	blobDir     = "blobs"
	v1KeyFile   = "network.key" // a v1 founder's network key
)

// Options tune a node; the zero value is right outside tests.
type Options struct {
	Now   func() time.Time
	Lease time.Duration
	// MaxBlobBytes caps the size of one file a node accepts or fetches;
	// zero means DefaultMaxBlobBytes.
	MaxBlobBytes int64
	// PeerRate and PeerBurst limit the requests of one member to the peer
	// API; zero means DefaultPeerRate and DefaultPeerBurst.
	PeerRate  float64
	PeerBurst int
	// AuthFails is how many failed handshakes one address may cause before it
	// must wait; one more is allowed every AuthRefill. Zero means the defaults.
	AuthFails  int
	AuthRefill time.Duration
	// Local is for tests: the host listens on loopback only and uses no DHT,
	// relays, mDNS or port mapping. Members are linked with Reach.
	Local bool
	// DirectWait is how long a call waits for hole punching to give a direct
	// connection; zero means DefaultDirectWait.
	DirectWait time.Duration
	// Log, when set, hears how the node finds and reaches members: for the
	// operator's terminal. It never carries the secret.
	Log func(format string, args ...any)
}

// DefaultDirectWait bounds the wait for a direct connection to a member.
const DefaultDirectWait = 30 * time.Second

func (o Options) peerLimiter() *limiter {
	rate, burst := o.PeerRate, o.PeerBurst
	if rate <= 0 {
		rate = DefaultPeerRate
	}
	if burst <= 0 {
		burst = DefaultPeerBurst
	}
	return newLimiter(o.now(), rate, burst)
}

func (o Options) authLimiter() *limiter {
	fails, refill := o.AuthFails, o.AuthRefill
	if fails <= 0 {
		fails = DefaultAuthFails
	}
	if refill <= 0 {
		refill = DefaultAuthRefill
	}
	return newLimiter(o.now(), 1/refill.Seconds(), fails)
}

func (o Options) now() func() time.Time {
	if o.Now != nil {
		return o.Now
	}
	return time.Now
}

// Setup is what a new node directory is created with.
type Setup struct {
	Name string
	Port int // UDP and TCP port; 0 means p2p.DefaultPort, or any free one
}

// Node is an open node directory with its running host.
type Node struct {
	Queue *queue.Queue

	dir        string
	unlock     func() // releases the folder's lock (lock.go)
	db         *sql.DB
	key        *identity.Key
	secret     p2p.Secret
	name       string
	setup      Setup
	now        func() time.Time
	blobs      *blob.Store
	maxBlob    atomic.Int64
	peerLim    atomic.Pointer[limiter] // requests per member
	authLim    atomic.Pointer[limiter] // failed handshakes per address
	directWait time.Duration
	local      bool
	log        func(format string, args ...any)

	net  *p2p.Node
	auth *p2p.Auth

	// Pushes of results to workers run while the peer API is served; Serve
	// waits for them before it returns.
	pushMu  sync.Mutex
	pushCtx context.Context
	pushes  sync.WaitGroup

	// A job taken, the sweep of the work folders and the carry of ignored
	// files between clones: one at a time.
	workMu   sync.Mutex
	trashSeq int // makes trash names unique

	mu       sync.Mutex
	clients  map[identity.PublicKey]*http.Client
	hints    map[peer.ID][]string // addresses other members told; capped, in memory
	lan      map[peer.ID][]string // addresses mDNS found; capped, in memory
	reaching map[reachKey]bool
	lastLog  map[peer.ID]string // the last thing logged about each peer, to log changes only
}

func setJSON(db *sql.DB, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return store.Set(db, key, raw)
}

func getJSON(db *sql.DB, key string, v any) (bool, error) {
	raw, ok, err := store.Get(db, key)
	if err != nil || !ok {
		return false, err
	}
	return true, json.Unmarshal(raw, v)
}

func create(dir string, s Setup, secret p2p.Secret) (err error) {
	if s.Name == "" {
		return errors.New("node: a name is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	key, err := identity.Generate()
	if err != nil {
		return err
	}
	keyPath, secretPath, dbPath := filepath.Join(dir, nodeKeyFile), filepath.Join(dir, secretFile), filepath.Join(dir, dbFile)
	// A database left in the folder holds another node's members, queue and
	// receipts. A new node does not take them over.
	if _, err := os.Lstat(dbPath); err == nil {
		return fmt.Errorf("node: %s already holds a node: %s is there", dir, dbFile)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := key.Save(keyPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("node: %s already holds a node: %w", dir, err)
		}
		return err
	}
	// The folder now holds this node's key. When a later step fails (the
	// database does not open, say), remove what this call made: with a key
	// and a secret left behind, the folder looks like a node to the launcher,
	// and the next init or join says it already holds one.
	_, statErr := os.Stat(secretPath)
	hadSecret := statErr == nil
	defer func() {
		if err == nil {
			return
		}
		// Report what could not be removed: with those files still there,
		// the folder is not clean, and the next init or join can fail.
		err = errors.Join(err, os.Remove(keyPath))
		if !hadSecret {
			if rerr := os.Remove(secretPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				err = errors.Join(err, rerr)
			}
		}
		err = errors.Join(err, os.RemoveAll(dbPath))
	}()
	if err := writeSecret(dir, secret, false); err != nil {
		return err
	}
	db, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	return setJSON(db, "setup", s)
}

// writeSecret stores the secret readable by its owner only. replace allows
// overwriting the one there (changing the network's secret).
func writeSecret(dir string, s p2p.Secret, replace bool) error {
	path := filepath.Join(dir, secretFile)
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if replace {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(s.String() + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(path, 0o600)
	}
	return err
}

// ReadSecret reads a node directory's network secret. It is for the user's
// terminal and the launcher's page only: nothing an agent reaches (local API,
// MCP, event log) ever shows it.
func ReadSecret(dir string) (p2p.Secret, error) {
	raw, err := os.ReadFile(filepath.Join(dir, secretFile))
	if err != nil {
		return p2p.Secret{}, err
	}
	return p2p.ParseSecret(string(raw))
}

// Init creates a node in dir with a new network: a fresh secret, which it
// returns for the user to give to the other members.
func Init(dir string, s Setup) (p2p.Secret, error) {
	secret, err := p2p.NewSecret()
	if err != nil {
		return secret, err
	}
	return secret, create(dir, s, secret)
}

// Join creates a node in dir that belongs to the network of secret. Nothing
// is sent anywhere: holding the secret is membership.
func Join(dir string, s Setup, secret p2p.Secret) error { return create(dir, s, secret) }

// Remove deletes the node in dir: its key, its network secret, its queue and
// every file it holds. It needs a node there (a network secret), and the node
// must not run (ErrRunning). The files named in keep stay (the launcher's
// own), and so does the lock file, which Remove holds while it deletes.
func Remove(dir string, keep ...string) error {
	if _, err := ReadSecret(dir); err != nil {
		return fmt.Errorf("no node in %s", dir)
	}
	unlock, err := Lock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	keep = append(keep, lockFile)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if slices.Contains(keep, e.Name()) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// SetSecret moves the node to another network secret (after the members
// changed it to shut someone out). The node keeps its key, queue, jobs and
// receipts; it forgets the members it knew. The node must not be running
// (ErrRunning).
func SetSecret(dir string, secret p2p.Secret) error {
	if _, err := ReadSecret(dir); err != nil {
		return err
	}
	unlock, err := Lock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	db, err := store.Open(filepath.Join(dir, dbFile))
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec(`DELETE FROM peers`); err != nil {
		return err
	}
	return writeSecret(dir, secret, true)
}

// Open opens an initialised node directory and starts its host. It holds the
// folder's lock until Close: a node that runs already gives ErrRunning.
func Open(dir string, opts Options) (n *Node, err error) {
	if _, err := os.Stat(filepath.Join(dir, secretFile)); errors.Is(err, os.ErrNotExist) {
		if _, v1 := os.Stat(filepath.Join(dir, v1KeyFile)); v1 == nil || fileExists(filepath.Join(dir, dbFile)) {
			return nil, fmt.Errorf("node: %s holds a v1 node (invites and certificates); v2 cannot open it: make a new node with imece init or imece join", dir)
		}
	}
	key, err := identity.Load(filepath.Join(dir, nodeKeyFile))
	if err != nil {
		return nil, err
	}
	// Lock after the key, so a folder with no node gets no lock file, and
	// before the secret, which SetSecret changes under the lock.
	unlock, err := Lock(dir)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			unlock()
		}
	}()
	secret, err := ReadSecret(dir)
	if err != nil {
		return nil, err
	}
	db, err := store.OpenLog(filepath.Join(dir, dbFile), opts.Log)
	if err != nil {
		return nil, err
	}
	n = &Node{
		dir: dir, unlock: unlock, db: db, key: key, secret: secret, now: opts.now(),
		blobs:      blob.New(filepath.Join(dir, blobDir)),
		local:      opts.Local,
		directWait: opts.DirectWait,
		clients:    map[identity.PublicKey]*http.Client{}, hints: map[peer.ID][]string{}, lan: map[peer.ID][]string{}, reaching: map[reachKey]bool{},
		lastLog: map[peer.ID]string{}, log: opts.Log,
	}
	n.maxBlob.Store(opts.maxBlob())
	n.peerLim.Store(opts.peerLimiter())
	n.authLim.Store(opts.authLimiter())
	if n.directWait <= 0 {
		n.directWait = DefaultDirectWait
	}
	if ok, err := getJSON(db, "setup", &n.setup); err != nil || !ok {
		db.Close()
		return nil, fmt.Errorf("node: %s is not initialised: %v", dir, err)
	}
	n.name = n.setup.Name
	n.Queue = queue.New(db, key, n.now, opts.Lease)

	pk, err := p2p.PrivKey(key)
	if err != nil {
		db.Close()
		return nil, err
	}
	n.net, err = p2p.NewHost(context.Background(), p2p.Config{Key: pk, Port: n.setup.Port, Local: opts.Local, Trace: opts.Log,
		TracePeer: n.isMemberOrCandidate})
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("node: cannot start the network host: %w", err)
	}
	n.auth = p2p.NewAuth(n.net.Host, secret)
	n.auth.Refuse = func(c network.Conn) bool { empty, _ := n.authLim.Load().empty(remoteIP(c)); return empty }
	n.auth.Failed = func(c network.Conn) { n.authLim.Load().take(remoteIP(c)) }
	n.auth.Proved = n.proved
	return n, nil
}

func fileExists(path string) bool { _, err := os.Stat(path); return err == nil }

// Close stops the host and then releases the database.
func (n *Node) Close() error {
	n.auth.Close()
	err := n.net.Close()
	n.pushes.Wait()
	err = errors.Join(err, n.db.Close())
	n.unlock() // last: the folder is free once the database is closed
	return err
}

// Key is the node's public key.
func (n *Node) Key() identity.PublicKey { return n.key.Public() }

// Network is the network's id: a short label derived from the secret, safe
// to show (it does not let anyone in).
func (n *Node) Network() string { return n.secret.NetworkID() }

// Name is the node's label.
func (n *Node) Name() string { return n.name }

// AddrInfo is how to reach this node directly: its peer ID and listen
// addresses (tests and same-machine use; members find each other otherwise).
func (n *Node) AddrInfo() peer.AddrInfo {
	return peer.AddrInfo{ID: n.net.Host.ID(), Addrs: n.net.Host.Addrs()}
}

// Serve runs the peer API and the node's background work until ctx ends.
func (n *Node) Serve(ctx context.Context) error {
	ln := p2p.Listen(n.net.Host, n.auth.Allowed)
	srv := &http.Server{
		Handler:           n.handler(),
		ConnContext:       p2p.ConnContext,
		ReadHeaderTimeout: 10 * time.Second,
	}
	n.pushMu.Lock()
	n.pushCtx = ctx
	n.pushMu.Unlock()
	defer func() {
		n.pushMu.Lock()
		n.pushCtx = nil
		n.pushMu.Unlock()
		n.pushes.Wait()
	}()
	go n.background(ctx)
	go func() {
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(stop)
		ln.Close()
	}()
	err := srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// background delivers results, finds and reconnects members, swaps
// member lists with them and removes the work folders no job uses.
func (n *Node) background(ctx context.Context) {
	if !n.local {
		n.net.Discover(ctx, n.secret, func(ai peer.AddrInfo, where string) {
			if where == p2p.FoundLAN {
				n.sawOnLAN(ai)
			}
			if !n.auth.Has(ai.ID) {
				n.logPeer(ai.ID, "found (%s), %d address(es); trying", where, len(ai.Addrs))
			}
			go n.reachQuietly(ctx, ai, where)
		}, n.log)
	}
	n.reconnect(ctx)
	n.sweepWork()
	n.Flush(ctx) // results and questions that waited across a restart go now
	flush := time.NewTicker(5 * time.Second)
	sync := time.NewTicker(time.Minute)
	sweep := time.NewTicker(workSweepEvery)
	defer flush.Stop()
	defer sync.Stop()
	defer sweep.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-flush.C:
			n.Flush(ctx)
		case <-sync.C:
			n.reconnect(ctx)
			n.SyncPeers(ctx)
		case <-sweep.C:
			n.sweepWork()
		}
	}
}

// RemoteError is a refusal the other node answered with.
type RemoteError struct {
	Status int
	Msg    string
}

func (e *RemoteError) Error() string { return fmt.Sprintf("remote %d: %s", e.Status, e.Msg) }

const maxBody = 4 << 20

// doJSON sends one JSON request and decodes the answer.
func doJSON(ctx context.Context, client *http.Client, method, url string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e proto.ErrorResponse
		_ = json.Unmarshal(raw, &e)
		return &RemoteError{Status: resp.StatusCode, Msg: e.Error}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// client returns the HTTP client bound to one member: each of its
// connections is a stream on a direct, authenticated connection.
func (n *Node) client(member identity.PublicKey) (*http.Client, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if c, ok := n.clients[member]; ok {
		return c, nil
	}
	pid, err := p2p.PeerOf(member)
	if err != nil {
		return nil, err
	}
	c := p2p.Client(n.net.Host, pid, func(ctx context.Context) error { return n.ready(ctx, pid) })
	n.clients[member] = c
	return c, nil
}

// call sends a request to a member.
func (n *Node) call(ctx context.Context, member identity.PublicKey, method, path string, in, out any) error {
	c, err := n.client(member)
	if err != nil {
		return err
	}
	err = doJSON(ctx, c, method, p2p.BaseURL+path, in, out)
	var remote *RemoteError
	switch {
	case err == nil || errors.As(err, &remote):
		n.sawPeer(member, "")
	case ctx.Err() == nil:
		n.sawPeer(member, err.Error())
	}
	return err
}

// remoteIP is the address a connection comes from, for per-address limits.
func remoteIP(c network.Conn) string {
	s := c.RemoteMultiaddr().String() // /ip4/1.2.3.4/udp/... or /ip6/...
	parts := strings.SplitN(strings.TrimPrefix(s, "/"), "/", 3)
	if len(parts) >= 2 {
		return parts[1]
	}
	return s
}

func (n *Node) logf(format string, args ...any) {
	if n.log != nil {
		n.log(format, args...)
	}
}

// logPeer logs a line about a peer unless it is what was last logged about
// it: a member that stays offline is retried every minute and logged once.
func (n *Node) logPeer(pid peer.ID, format string, args ...any) {
	if n.log == nil {
		return
	}
	msg := fmt.Sprintf(format, args...)
	n.mu.Lock()
	same := n.lastLog[pid] == msg
	n.lastLog[pid] = msg
	n.mu.Unlock()
	if !same {
		n.log("%s %s", shortPeer(pid), msg)
	}
}

func shortPeer(pid peer.ID) string {
	if k, err := p2p.KeyOf(pid); err == nil {
		return k.Short()
	}
	return pid.String()
}

// isMemberOrCandidate says whether a peer is one this node knows as a member
// or is trying to reach (a hint or a discovery candidate). The host may call
// it before Open has finished, so it touches only what exists by then.
func (n *Node) isMemberOrCandidate(pid peer.ID) bool {
	n.mu.Lock()
	_, hinted := n.hints[pid]
	reaching := false
	for k := range n.reaching {
		reaching = reaching || k.pid == pid
	}
	n.mu.Unlock()
	if hinted || reaching { // a proved member is in the peers table (proved writes it)
		return true
	}
	key, err := p2p.KeyOf(pid)
	if err != nil {
		return false
	}
	var one int
	return n.db.QueryRow(`SELECT 1 FROM peers WHERE node_key=?`, key).Scan(&one) == nil
}
