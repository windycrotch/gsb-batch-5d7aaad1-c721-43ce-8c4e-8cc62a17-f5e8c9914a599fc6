package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"

	"imece/internal/identity"
	"imece/internal/p2p"
	"imece/internal/proto"
	"imece/internal/store"
)

// Limits on what other members may make this node remember.
const (
	maxHints        = 256 // peers known only from others' word
	maxHintsPerCall = 64
	maxAddrs        = 16
	maxLANAddrs     = 8 // of maxAddrs, kept for LAN addresses so public and relay ones cannot crowd them out
)

// Peer is another member this node knows: one that proved the network's
// secret to it.
type Peer struct {
	NodeKey   identity.PublicKey `json:"node_key"`
	Name      string             `json:"name"` // what the member calls itself; it proves nothing
	Addrs     []string           `json:"addrs"`
	Conn      string             `json:"conn"` // "direct", "relayed" (met, no direct path yet) or "" (not connected)
	LastSeen  int64              `json:"last_seen,omitempty"`
	LastError string             `json:"last_error,omitempty"`
}

// Connection states of a member.
const (
	ConnDirect  = "direct"
	ConnRelayed = "relayed"
)

// proved records a member that proved the secret on a direct connection.
func (n *Node) proved(pid peer.ID) {
	key, err := p2p.KeyOf(pid)
	if err != nil {
		return
	}
	now := n.now().Unix()
	res, err := n.db.Exec(`INSERT INTO peers (node_key, last_seen) VALUES (?, ?) ON CONFLICT(node_key) DO NOTHING`, key, now)
	if err == nil {
		if added, _ := res.RowsAffected(); added > 0 {
			store.Event(n.db, now, "member", "", string(key), "proved the network's secret")
			n.logPeer(pid, "proved the secret: a new member")
		} else {
			n.logPeer(pid, "proved the secret")
		}
	}
	_, _ = n.db.Exec(`UPDATE peers SET last_seen=?, last_error='' WHERE node_key=?`, now, key)
	n.mu.Lock()
	delete(n.hints, pid)
	n.mu.Unlock()
}

func (n *Node) peerRows() ([]Peer, error) {
	rows, err := n.db.Query(`SELECT node_key, name, addrs, last_seen, last_error FROM peers ORDER BY name, node_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Peer{}
	for rows.Next() {
		var p Peer
		var addrs string
		if err := rows.Scan(&p.NodeKey, &p.Name, &addrs, &p.LastSeen, &p.LastError); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(addrs), &p.Addrs)
		out = append(out, p)
	}
	return out, rows.Err()
}

// Peers lists the members this node knows, without itself, with how each is
// connected now.
func (n *Node) Peers() ([]Peer, error) {
	ps, err := n.peerRows()
	for i := range ps {
		ps[i].Conn = n.connState(ps[i].NodeKey)
	}
	return ps, err
}

func (n *Node) connState(key identity.PublicKey) string {
	pid, err := p2p.PeerOf(key)
	if err != nil {
		return ""
	}
	if p2p.DirectConn(n.net.Host, pid) != nil && n.auth.Has(pid) {
		return ConnDirect
	}
	if len(n.net.Host.Network().ConnsToPeer(pid)) > 0 {
		return ConnRelayed
	}
	return ""
}

func (n *Node) sawPeer(key identity.PublicKey, problem string) {
	if problem == "" {
		_, _ = n.db.Exec(`UPDATE peers SET last_seen=?, last_error='' WHERE node_key=?`, n.now().Unix(), key)
		return
	}
	_, _ = n.db.Exec(`UPDATE peers SET last_error=? WHERE node_key=?`, problem, key)
}

// knownAddrs are the addresses to try for a peer: what it told us itself
// (stored), what other members said (hints) and what mDNS found on the LAN.
func (n *Node) knownAddrs(pid peer.ID) []ma.Multiaddr {
	var texts []string
	if key, err := p2p.KeyOf(pid); err == nil {
		var raw string
		if n.db.QueryRow(`SELECT addrs FROM peers WHERE node_key=?`, key).Scan(&raw) == nil {
			_ = json.Unmarshal([]byte(raw), &texts)
		}
	}
	n.mu.Lock()
	texts = append(texts, n.hints[pid]...)
	texts = append(texts, n.lan[pid]...)
	n.mu.Unlock()
	var out []ma.Multiaddr
	for _, t := range texts {
		if a, err := ma.NewMultiaddr(t); err == nil {
			out = append(out, a)
		}
	}
	return out
}

// ready makes sure pid can be called: connected (through a relay if need
// be), then directly (hole punching runs on its own once a relayed
// connection exists), then proved. It fails with p2p.ErrNoDirectPath when
// the two meet but cannot connect directly.
func (n *Node) ready(ctx context.Context, pid peer.ID) error {
	h := n.net.Host
	if p2p.DirectConn(h, pid) == nil {
		if len(h.Network().ConnsToPeer(pid)) == 0 {
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			ai := peer.AddrInfo{ID: pid, Addrs: n.knownAddrs(pid)}
			if len(ai.Addrs) == 0 && len(h.Peerstore().Addrs(pid)) == 0 && n.net.DHT != nil {
				if found, err := n.net.DHT.FindPeer(cctx, pid); err == nil {
					ai = found
				}
			}
			err := h.Connect(cctx, ai)
			cancel()
			if err != nil {
				n.logPeer(pid, "does not answer (gone, or a stale record): %.160s", err)
				return fmt.Errorf("node: cannot reach %s: %w", pid, err)
			}
		}
		if p2p.DirectConn(h, pid) == nil {
			n.logPeer(pid, "met through a relay; waiting up to %v for hole punching", n.directWait)
		}
		start := time.Now()
		wctx, cancel := context.WithTimeout(ctx, n.directWait)
		err := p2p.WaitDirect(wctx, h, pid)
		cancel()
		if err != nil {
			n.logPeer(pid, "no direct path: %v", err)
			return err
		}
		if c := p2p.DirectConn(h, pid); c != nil {
			n.logPeer(pid, "direct connection after %.1fs via %s", time.Since(start).Seconds(), c.RemoteMultiaddr())
		}
	}
	if err := n.auth.Prove(ctx, pid); err != nil {
		n.logPeer(pid, "handshake failed: %v", err)
		return err
	}
	return nil
}

// Reach connects to a member at the given addresses, proves the secret both
// ways and swaps member lists. Discovery uses it; so do tests, which link
// local nodes with it.
func (n *Node) Reach(ctx context.Context, ai peer.AddrInfo) error {
	if ai.ID == n.net.Host.ID() {
		return nil
	}
	if len(ai.Addrs) > 0 && p2p.DirectConn(n.net.Host, ai.ID) == nil {
		// Dial these addresses even when a relayed connection exists: Connect
		// would otherwise return at once and never try them (a LAN address
		// found by mDNS while the two already met through a relay).
		// A failure here is not the end: ready still tries the addresses this
		// node knows and, through the DHT, a relay.
		dctx := network.WithForceDirectDial(ctx, "addresses to try")
		if err := n.net.Host.Connect(dctx, ai); err != nil {
			n.logPeer(ai.ID, "direct dial to the %d address(es) given failed: %.200s", len(ai.Addrs), err)
		}
	}
	if err := n.ready(ctx, ai.ID); err != nil {
		return err
	}
	key, err := p2p.KeyOf(ai.ID)
	if err != nil {
		return err
	}
	return n.syncWith(ctx, key)
}

// reachQuietly is Reach for discovery: one attempt per peer and source at
// a time (a LAN find must not wait behind a rendezvous attempt that is still
// waiting on hole punching), failures only remembered (a candidate may be a
// stale record).
func (n *Node) reachQuietly(ctx context.Context, ai peer.AddrInfo, source string) {
	if ai.ID == n.net.Host.ID() || (n.auth.Has(ai.ID) && p2p.DirectConn(n.net.Host, ai.ID) != nil) {
		return
	}
	key := reachKey{ai.ID, source}
	n.mu.Lock()
	if n.reaching[key] {
		n.mu.Unlock()
		return
	}
	n.reaching[key] = true
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		delete(n.reaching, key)
		n.mu.Unlock()
	}()
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := n.Reach(cctx, ai); err != nil {
		n.logPeer(ai.ID, "not reached (%s): %.200s", source, err)
		if key, kerr := p2p.KeyOf(ai.ID); kerr == nil {
			n.sawPeer(key, err.Error())
		}
	}
}

type reachKey struct {
	pid    peer.ID
	source string
}

// reconnect reaches every known member that is not connected.
func (n *Node) reconnect(ctx context.Context) {
	rows, err := n.peerRows()
	if err != nil {
		return
	}
	for _, r := range rows {
		pid, err := p2p.PeerOf(r.NodeKey)
		if err != nil || n.connState(r.NodeKey) == ConnDirect {
			continue
		}
		go n.reachQuietly(ctx, peer.AddrInfo{ID: pid, Addrs: n.knownAddrs(pid)}, "known")
	}
}

// ownAddrs are the addresses this node tells members: for members on the
// same LAN, the local ones, then its public and relay ones. The local ones
// come first: a node behind NAT has many relay addresses, and they would
// otherwise fill the list and leave a member on the LAN only a relay.
func (n *Node) ownAddrs() []string {
	h := n.net.Host
	ia, _ := h.Network().InterfaceListenAddresses()
	return pickAddrs(ia, h.Addrs())
}

// pickAddrs is ownAddrs without the host: up to maxLANAddrs LAN addresses
// from iface, then public and relay ones until maxAddrs.
func pickAddrs(iface, public []ma.Multiaddr) []string {
	var out []string
	add := func(as []ma.Multiaddr, limit int) {
		for _, a := range as {
			s := a.String()
			if strings.HasPrefix(s, "/p2p-circuit") { // a relay address without its relay: no use to anyone
				continue
			}
			if !slices.Contains(out, s) && len(out) < limit {
				out = append(out, s)
			}
		}
	}
	add(lanAddrs(iface), maxLANAddrs)
	add(public, maxAddrs)
	return out
}

// lanAddrs keeps the addresses another machine on the LAN could dial:
// not loopback, not link-local, not public (those come from h.Addrs).
func lanAddrs(as []ma.Multiaddr) []ma.Multiaddr {
	var out []ma.Multiaddr
	for _, a := range as {
		if manet.IsIPLoopback(a) || manet.IsIP6LinkLocal(a) || manet.IsPublicAddr(a) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// sawOnLAN remembers the addresses mDNS found for a peer. mDNS reports a
// peer once, when it first sees it; without this, a node that loses its
// connection later (a VPN goes down, a machine sleeps) would try only the
// addresses the peer told it, and reach a peer on the same LAN through a
// relay at best.
func (n *Node) sawOnLAN(ai peer.AddrInfo) {
	var texts []string
	for _, a := range ai.Addrs {
		if len(texts) < maxAddrs {
			texts = append(texts, a.String())
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, known := n.lan[ai.ID]; known || len(n.lan) < maxHints {
		n.lan[ai.ID] = texts
	}
}

// memberList is what this node tells a member about itself and the others.
func (n *Node) memberList() (proto.MemberList, error) {
	rows, err := n.peerRows()
	if err != nil {
		return proto.MemberList{}, err
	}
	out := proto.MemberList{Name: n.name, Addrs: n.ownAddrs()}
	for _, r := range rows {
		pid, err := p2p.PeerOf(r.NodeKey)
		if err != nil {
			continue
		}
		hint := proto.MemberHint{NodeKey: r.NodeKey}
		for _, a := range n.net.Host.Peerstore().Addrs(pid) {
			if len(hint.Addrs) < maxAddrs {
				hint.Addrs = append(hint.Addrs, a.String())
			}
		}
		out.Members = append(out.Members, hint)
	}
	return out, nil
}

// absorb takes in what member key said: its own name and addresses, which
// are stored, and the members it knows, which are only hints to try.
func (n *Node) absorb(key identity.PublicKey, in proto.MemberList) {
	if len(in.Name) > 100 {
		in.Name = in.Name[:100]
	}
	if len(in.Addrs) > maxAddrs {
		in.Addrs = in.Addrs[:maxAddrs]
	}
	addrs, _ := json.Marshal(in.Addrs)
	_, _ = n.db.Exec(`UPDATE peers SET name=?, addrs=? WHERE node_key=?`, in.Name, string(addrs), key)

	n.pushMu.Lock()
	ctx := n.pushCtx
	n.pushMu.Unlock()
	for i, h := range in.Members {
		if i >= maxHintsPerCall {
			break
		}
		pid, err := p2p.PeerOf(h.NodeKey)
		if err != nil || pid == n.net.Host.ID() || n.auth.Has(pid) {
			continue
		}
		if len(h.Addrs) > maxAddrs {
			h.Addrs = h.Addrs[:maxAddrs]
		}
		n.mu.Lock()
		_, known := n.hints[pid]
		if known || len(n.hints) < maxHints {
			n.hints[pid] = h.Addrs
		}
		n.mu.Unlock()
		if ctx != nil {
			go n.reachQuietly(ctx, peer.AddrInfo{ID: pid, Addrs: n.knownAddrs(pid)}, "hint")
		}
	}
}

// syncWith swaps member lists with one member.
func (n *Node) syncWith(ctx context.Context, key identity.PublicKey) error {
	out, err := n.memberList()
	if err != nil {
		return err
	}
	var in proto.MemberList
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := n.call(cctx, key, http.MethodPost, "/v1/peers", out, &in); err != nil {
		return err
	}
	n.absorb(key, in)
	return nil
}

// SyncPeers swaps member lists with every member connected directly.
func (n *Node) SyncPeers(ctx context.Context) {
	rows, err := n.peerRows()
	if err != nil {
		return
	}
	for _, r := range rows {
		if n.connState(r.NodeKey) == ConnDirect {
			_ = n.syncWith(ctx, r.NodeKey)
		}
	}
}

// ErrUnknownPeer is a key this node has never seen prove the secret.
var ErrUnknownPeer = errors.New("node: not a member this node knows")

// Event is a row of the node's log.
type Event struct {
	ID     int64  `json:"id"`
	Kind   string `json:"kind"`
	Task   string `json:"task,omitempty"`
	Peer   string `json:"peer,omitempty"`
	Detail string `json:"detail,omitempty"`
	At     int64  `json:"at"`
}

// eventsClearedKey holds the ID of the last event the user cleared.
const eventsClearedKey = "events_cleared"

// ClearEvents marks every event so far as cleared and returns the ID of the
// last one. The dashboard shows only events after it. The log keeps the rows:
// agents read the history of a task from it.
func (n *Node) ClearEvents() (int64, error) {
	var last int64
	err := n.db.QueryRow(`SELECT id FROM events ORDER BY id DESC LIMIT 1`).Scan(&last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	return last, setJSON(n.db, eventsClearedKey, last)
}

// EventsCleared returns the ID of the last cleared event; 0 if none was.
func (n *Node) EventsCleared() (int64, error) {
	var last int64
	_, err := getJSON(n.db, eventsClearedKey, &last)
	return last, err
}

// Events returns up to limit events with an ID above after, oldest first.
func (n *Node) Events(after int64, limit int) ([]Event, error) {
	rows, err := n.db.Query(`SELECT id, kind, task, peer, detail, at FROM events WHERE id>? ORDER BY id LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.Kind, &e.Task, &e.Peer, &e.Detail, &e.At); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ReceiptRow is a stored receipt: work this node gave or did.
type ReceiptRow struct {
	Owner    identity.PublicKey `json:"owner"`
	TaskID   string             `json:"task_id"`
	Worker   identity.PublicKey `json:"worker"`
	Envelope identity.Envelope  `json:"envelope"`
	At       int64              `json:"at"`
}

// Receipts lists every receipt the node holds, newest first.
func (n *Node) Receipts() ([]ReceiptRow, error) {
	rows, err := n.db.Query(`SELECT owner, task_id, worker, envelope, at FROM receipts ORDER BY at DESC, seq DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReceiptRow{}
	for rows.Next() {
		var r ReceiptRow
		var raw string
		if err := rows.Scan(&r.Owner, &r.TaskID, &r.Worker, &raw, &r.At); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &r.Envelope); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
