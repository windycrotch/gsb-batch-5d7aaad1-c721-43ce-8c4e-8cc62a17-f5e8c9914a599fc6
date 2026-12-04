// Package server implements TCP (RESP protocol) and HTTP/REST API servers
// for the Kache data store. The TCP server handles Redis-compatible commands
// including strings, hashes, lists, pub/sub, and MULTI/EXEC transactions.
package server

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hoangNguyenDev3/kache/pubsub"
	"github.com/hoangNguyenDev3/kache/resp"
	"github.com/hoangNguyenDev3/kache/store"
)

// Client represents a connected TCP client and its session state.
type Client struct {
	lastSeen      time.Time
	conn          net.Conn
	server        *TCPServer
	txQueue       []resp.Value
	inTransaction bool
}

// TCPServer accepts TCP connections and processes RESP protocol commands.
// It supports pipelining, transactions, pub/sub, and automatic client timeouts.
type TCPServer struct {
	listener   net.Listener
	store      *store.Store
	config     *Config
	done       chan struct{}
	stopOnce   sync.Once
	pubsub     *pubsub.PubSub
	conns      sync.Map // map[net.Conn]struct{} — all accepted connections
	connWG     sync.WaitGroup
	reqTracker *activeTracker
}

// Config holds TCP server configuration.
type Config struct {
	TLSConfig     *tls.Config
	ClientTimeout time.Duration
}

// NewTCPServer creates and returns a new TCPServer backed by the given store.
// If ps is nil, a new PubSub instance is created automatically.
func NewTCPServer(store *store.Store, config *Config, ps *pubsub.PubSub) *TCPServer {
	if ps == nil {
		ps = pubsub.New()
	}
	return &TCPServer{
		store:      store,
		config:     config,
		done:       make(chan struct{}),
		pubsub:     ps,
		reqTracker: newActiveTracker(),
	}
}

// Start binds the TCP server to addr and begins accepting connections.
// It returns immediately; connections are handled in background goroutines.
func (s *TCPServer) Start(addr string) error {
	var err error
	s.listener, err = net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to start TCP server: %w", err)
	}

	if s.config.TLSConfig != nil {
		s.listener = tls.NewListener(s.listener, s.config.TLSConfig)
		slog.Info("tcp server listening with TLS", "addr", addr, "component", "tcp")
	} else {
		slog.Info("tcp server listening", "addr", addr, "component", "tcp")
	}

	go s.acceptConnections()
	return nil
}

// Stop forcibly shuts the TCP server down without a drain deadline. It is
// kept for tests and utilities; the production path uses Shutdown.
func (s *TCPServer) Stop() error {
	return s.Shutdown(context.Background())
}

// Shutdown performs a graceful TCP shutdown in the required order:
// close the listener (new connections are refused), wait for in-flight
// commands to finish and flush their replies (bounded by ctx), then close
// all remaining connections and wait for handler goroutines to exit.
func (s *TCPServer) Shutdown(ctx context.Context) error {
	s.stopOnce.Do(func() {
		close(s.done)
	})

	// 1. Stop accepting new connections.
	s.closeListener()

	// 2. Wait for commands already being dispatched to complete. Their
	//    responses are flushed inside the handler before the tracker leaves.
	s.reqTracker.close()
	if !s.reqTracker.wait(ctx) {
		slog.Warn("tcp shutdown: deadline exceeded while waiting for in-flight commands", "component", "tcp")
	}

	// 3. Close every remaining connection (idle readers and subscriptions
	//    unblock) and wait for the handler goroutines to finish.
	s.conns.Range(func(key, _ interface{}) bool {
		if conn, ok := key.(net.Conn); ok {
			_ = conn.Close()
		}
		return true
	})

	waitDone := make(chan struct{})
	go func() {
		s.connWG.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-ctx.Done():
		slog.Warn("tcp shutdown: deadline exceeded while waiting for connection handlers", "component", "tcp")
	}
	return nil
}

func (s *TCPServer) closeListener() {
	if s.listener != nil {
		if err := s.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			slog.Warn("failed to close tcp listener", "error", err, "component", "tcp")
		}
		s.listener = nil
	}
}

func (s *TCPServer) acceptConnections() {
	for {
		select {
		case <-s.done:
			return
		default:
			conn, err := s.listener.Accept()
			if err != nil {
				// Only log if not shutting down
				select {
				case <-s.done:
					return
				default:
					slog.Error("failed to accept connection", "error", err, "component", "tcp")
				}
				return
			}
			// Account for the handler before launching it so Shutdown's
			// WaitGroup can never observe an Add-after-Wait.
			s.connWG.Add(1)
			s.conns.Store(conn, struct{}{})
			go s.handleConnection(conn)
		}
	}
}

func (s *TCPServer) handleConnection(conn net.Conn) {
	defer s.connWG.Done()
	defer s.conns.Delete(conn)
	defer conn.Close()

	client := &Client{
		conn:     conn,
		server:   s,
		lastSeen: time.Now(),
	}

	reader := bufio.NewReader(conn)
	writer := bufio.NewWriter(conn)
	defer writer.Flush()

	for {
		select {
		case <-s.done:
			return
		default:
			// Set read deadline
			if err := conn.SetReadDeadline(time.Now().Add(s.config.ClientTimeout)); err != nil {
				return
			}

			// Parse RESP command
			value, err := resp.Parse(reader)
			if err != nil {
				if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
					return
				}
				if err == io.EOF {
					return
				}
				// Send error response to client
				if err = resp.WriteError(writer, fmt.Sprintf("ERR %v", err)); err != nil {
					writer.Flush()
					return
				}
				if reader.Buffered() == 0 {
					writer.Flush()
				}
				continue
			}

			// Get command name for transaction checks
			cmdName := ""
			if value.Type == resp.Array && len(value.Array) > 0 {
				cmdName = strings.ToUpper(value.Array[0].Str)
			}

			// Handle SUBSCRIBE specially - enters subscription mode
			if cmdName == "SUBSCRIBE" {
				if err := s.handleSubscribe(conn, reader, writer, value, client); err != nil {
					return
				}
				continue
			}

			// Track the dispatch so graceful shutdown waits for the command
			// to finish and its reply to be flushed before closing the conn.
			if !s.reqTracker.enter() {
				return
			}
			closeConn := s.dispatchCommand(client, reader, writer, value, cmdName)
			s.reqTracker.leave()
			if closeConn {
				return
			}
		}
	}
}

// dispatchCommand processes one parsed RESP command for a client and writes
// the reply. It preserves the pipeline flush behavior (a flush is deferred
// while the reader already holds more pipelined bytes). It returns true when
// the connection must be closed.
func (s *TCPServer) dispatchCommand(client *Client, reader *bufio.Reader, writer *bufio.Writer, value resp.Value, cmdName string) bool {
	// Transaction command queuing
	if client.inTransaction && cmdName != "EXEC" && cmdName != "DISCARD" && cmdName != "MULTI" {
		client.txQueue = append(client.txQueue, value)
		queuedResponse := resp.NewSimpleString("QUEUED")
		if err := resp.Write(writer, &queuedResponse); err != nil {
			writer.Flush()
			return true
		}
		if reader.Buffered() == 0 {
			writer.Flush()
		}
		client.lastSeen = time.Now()
		return false
	}

	var response resp.Value

	switch cmdName {
	case "MULTI":
		if client.inTransaction {
			response = resp.NewError(fmt.Errorf("ERR MULTI calls can not be nested"))
		} else {
			client.inTransaction = true
			client.txQueue = make([]resp.Value, 0)
			response = resp.NewSimpleString("OK")
		}
	case "EXEC":
		if !client.inTransaction {
			response = resp.NewError(fmt.Errorf("ERR EXEC without MULTI"))
		} else {
			s.store.LockAll()
			results := make([]resp.Value, 0, len(client.txQueue))
			for _, queuedValue := range client.txQueue {
				res, _ := s.processCommand(queuedValue, &unlockedStore{store: s.store})
				results = append(results, res)
			}
			s.store.UnlockAll()
			client.inTransaction = false
			client.txQueue = nil
			response = resp.NewArray(results)
		}
	case "DISCARD":
		if !client.inTransaction {
			response = resp.NewError(fmt.Errorf("ERR DISCARD without MULTI"))
		} else {
			client.inTransaction = false
			client.txQueue = nil
			response = resp.NewSimpleString("OK")
		}
	case "PUBLISH":
		if len(value.Array) != 3 {
			response = resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'publish' command"))
		} else {
			channel := value.Array[1].Str
			message := value.Array[2].Str
			count := s.pubsub.Publish(channel, message)
			response = resp.NewInteger(int64(count))
		}
	default:
		var procErr error
		response, procErr = s.processCommand(value, s.store)
		if procErr != nil {
			if err := resp.WriteError(writer, fmt.Sprintf("ERR %v", procErr)); err != nil {
				writer.Flush()
				return true
			}
			if reader.Buffered() == 0 {
				writer.Flush()
			}
			return false
		}
	}

	// Send response
	if err := resp.Write(writer, &response); err != nil {
		writer.Flush()
		return true
	}

	// Pipelining: flush only when no more buffered commands
	if reader.Buffered() == 0 {
		writer.Flush()
	}

	// Update last seen time
	client.lastSeen = time.Now()
	return false
}

func (s *TCPServer) handleSubscribe(conn net.Conn, reader *bufio.Reader, writer *bufio.Writer, value resp.Value, client *Client) error {
	if len(value.Array) < 2 {
		errResp := resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'subscribe' command"))
		if err := resp.Write(writer, &errResp); err != nil {
			return err
		}
		writer.Flush()
		return nil
	}

	channels := make([]string, len(value.Array)-1)
	for i := 1; i < len(value.Array); i++ {
		channels[i-1] = value.Array[i].Str
	}

	subscriberID := conn.RemoteAddr().String()
	subscriber := s.pubsub.Subscribe(subscriberID, channels...)

	// Send confirmation for each channel
	for i, ch := range channels {
		count := i + 1
		confirmation := resp.NewArray([]resp.Value{
			resp.NewBulkString("subscribe"),
			resp.NewBulkString(ch),
			resp.NewInteger(int64(count)),
		})
		if err := resp.Write(writer, &confirmation); err != nil {
			return err
		}
	}
	writer.Flush()

	// Track subscribed channels locally
	subscribedChannels := make(map[string]bool)
	for _, ch := range channels {
		subscribedChannels[ch] = true
	}

	// Start goroutine to read commands from connection
	cmdChan := make(chan resp.Value, 1)
	goroutineDone := make(chan struct{})
	stopChan := make(chan struct{})

	var stopOnce sync.Once
	stopGoroutine := func() {
		stopOnce.Do(func() {
			close(stopChan)
			if err := conn.SetReadDeadline(time.Now()); err != nil {
				slog.Warn("failed to set read deadline", "error", err)
			}
			<-goroutineDone
			if err := conn.SetReadDeadline(time.Time{}); err != nil {
				slog.Warn("failed to clear read deadline", "error", err)
			}
		})
	}
	defer stopGoroutine()

	go func() {
		defer close(goroutineDone)
		defer close(cmdChan)
		for {
			value, err := resp.Parse(reader)
			if err != nil {
				return
			}
			select {
			case cmdChan <- value:
			case <-stopChan:
				return
			case <-s.done:
				return
			}
		}
	}()

	// Subscription loop
	for {
		select {
		case msg := <-subscriber.Messages:
			push := resp.NewArray([]resp.Value{
				resp.NewBulkString("message"),
				resp.NewBulkString(msg.Channel),
				resp.NewBulkString(fmt.Sprintf("%v", msg.Data)),
			})
			if err := resp.Write(writer, &push); err != nil {
				return err
			}
			writer.Flush()

		case <-subscriber.Done:
			return nil

		case <-s.done:
			return nil

		case <-goroutineDone:
			return nil

		case value, ok := <-cmdChan:
			if !ok {
				return nil
			}

			if value.Type != resp.Array || len(value.Array) == 0 {
				continue
			}

			cmdName := strings.ToUpper(value.Array[0].Str)
			switch cmdName {
			case "UNSUBSCRIBE":
				unsubChannels := make([]string, 0)
				if len(value.Array) == 1 {
					// Unsubscribe from all channels
					for ch := range subscribedChannels {
						unsubChannels = append(unsubChannels, ch)
					}
				} else {
					for i := 1; i < len(value.Array); i++ {
						unsubChannels = append(unsubChannels, value.Array[i].Str)
					}
				}

				s.pubsub.Unsubscribe(subscriberID, unsubChannels...)
				for _, ch := range unsubChannels {
					delete(subscribedChannels, ch)
				}

				remaining := len(subscribedChannels)
				for _, ch := range unsubChannels {
					confirmation := resp.NewArray([]resp.Value{
						resp.NewBulkString("unsubscribe"),
						resp.NewBulkString(ch),
						resp.NewInteger(int64(remaining)),
					})
					if err := resp.Write(writer, &confirmation); err != nil {
						return err
					}
				}
				writer.Flush()

				if len(subscribedChannels) == 0 {
					return nil
				}

			case "SUBSCRIBE":
				// Additional subscriptions
				newChannels := make([]string, len(value.Array)-1)
				for i := 1; i < len(value.Array); i++ {
					newChannels[i-1] = value.Array[i].Str
				}
				s.pubsub.Subscribe(subscriberID, newChannels...)
				for _, ch := range newChannels {
					subscribedChannels[ch] = true
				}
				for i, ch := range newChannels {
					count := len(subscribedChannels) - len(newChannels) + i + 1
					confirmation := resp.NewArray([]resp.Value{
						resp.NewBulkString("subscribe"),
						resp.NewBulkString(ch),
						resp.NewInteger(int64(count)),
					})
					if err := resp.Write(writer, &confirmation); err != nil {
						return err
					}
				}
				writer.Flush()
			}
		}
	}
}

type storeOps interface {
	Set(key string, value interface{}, expiry *time.Time) error
	Get(key string) (interface{}, error)
	Incr(key string) (int64, error)
	Del(keys ...string) (int, error)
	HSet(key, field, value string) (bool, error)
	HGet(key, field string) (string, error)
	HDel(key string, fields ...string) (int, error)
	HGetAll(key string) (map[string]string, error)
	HLen(key string) (int, error)
	Expire(key string, duration time.Duration) bool
	ExpireAt(key string, at time.Time) bool
	Persist(key string) bool
	TTL(key string) time.Duration
	Keys(pattern string) []string
	LPush(key string, values ...string) (int, error)
	RPush(key string, values ...string) (int, error)
	LPop(key string) (string, error)
	RPop(key string) (string, error)
	LLen(key string) (int, error)
	LRange(key string, start, stop int) ([]string, error)
	LIndex(key string, index int) (string, error)
	LTrim(key string, start, stop int) error
}

type unlockedStore struct {
	store *store.Store
}

func (u *unlockedStore) Set(key string, value interface{}, expiry *time.Time) error {
	return u.store.SetUnlocked(key, value, expiry)
}
func (u *unlockedStore) Get(key string) (interface{}, error) {
	return u.store.GetUnlocked(key)
}
func (u *unlockedStore) Incr(key string) (int64, error) {
	return u.store.IncrUnlocked(key)
}
func (u *unlockedStore) Del(keys ...string) (int, error) {
	return u.store.DelUnlocked(keys...)
}
func (u *unlockedStore) HSet(key, field, value string) (bool, error) {
	return u.store.HSetUnlocked(key, field, value)
}
func (u *unlockedStore) HGet(key, field string) (string, error) {
	return u.store.HGetUnlocked(key, field)
}
func (u *unlockedStore) HDel(key string, fields ...string) (int, error) {
	return u.store.HDelUnlocked(key, fields...)
}
func (u *unlockedStore) HGetAll(key string) (map[string]string, error) {
	return u.store.HGetAllUnlocked(key)
}
func (u *unlockedStore) HLen(key string) (int, error) {
	return u.store.HLenUnlocked(key)
}
func (u *unlockedStore) Expire(key string, duration time.Duration) bool {
	return u.store.ExpireUnlocked(key, duration)
}
func (u *unlockedStore) ExpireAt(key string, at time.Time) bool {
	return u.store.ExpireAtUnlocked(key, at)
}
func (u *unlockedStore) Persist(key string) bool {
	return u.store.PersistUnlocked(key)
}
func (u *unlockedStore) TTL(key string) time.Duration {
	return u.store.TTLUnlocked(key)
}
func (u *unlockedStore) Keys(pattern string) []string {
	return u.store.KeysUnlocked(pattern)
}
func (u *unlockedStore) LPush(key string, values ...string) (int, error) {
	return u.store.LPushUnlocked(key, values...)
}
func (u *unlockedStore) RPush(key string, values ...string) (int, error) {
	return u.store.RPushUnlocked(key, values...)
}
func (u *unlockedStore) LPop(key string) (string, error) {
	return u.store.LPopUnlocked(key)
}
func (u *unlockedStore) RPop(key string) (string, error) {
	return u.store.RPopUnlocked(key)
}
func (u *unlockedStore) LLen(key string) (int, error) {
	return u.store.LLenUnlocked(key)
}
func (u *unlockedStore) LRange(key string, start, stop int) ([]string, error) {
	return u.store.LRangeUnlocked(key, start, stop)
}
func (u *unlockedStore) LIndex(key string, index int) (string, error) {
	return u.store.LIndexUnlocked(key, index)
}
func (u *unlockedStore) LTrim(key string, start, stop int) error {
	return u.store.LTrimUnlocked(key, start, stop)
}

func (s *TCPServer) processCommand(value resp.Value, st storeOps) (resp.Value, error) {
	if value.Type != resp.Array {
		return resp.NewError(fmt.Errorf("ERR Protocol error: expected array, got %c", value.Type)), nil
	}

	if len(value.Array) == 0 {
		return resp.NewError(fmt.Errorf("ERR Protocol error: empty command")), nil
	}

	// Get command name
	cmdName := strings.ToUpper(value.Array[0].Str)
	if cmdName == "" {
		return resp.NewError(fmt.Errorf("ERR Protocol error: invalid command name")), nil
	}

	switch cmdName {
	case "PING":
		return resp.NewSimpleString("PONG"), nil

	case "SET":
		if len(value.Array) < 3 || len(value.Array) > 5 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'set' command")), nil
		}

		key := value.Array[1].Str
		if key == "" {
			return resp.NewError(fmt.Errorf("ERR Protocol error: invalid key")), nil
		}

		val := value.Array[2].Str

		var expiry *time.Time
		if len(value.Array) >= 4 {
			if len(value.Array) != 5 {
				return resp.NewError(fmt.Errorf("ERR syntax error")), nil
			}
			exp, err := parseExpiryModifier(value.Array[3].Str, value.Array[4].Str)
			if err != nil {
				return resp.NewError(err), nil
			}
			expiry = exp
		}

		if err := st.Set(key, val, expiry); err != nil {
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}
		return resp.NewSimpleString("OK"), nil

	case "GET":
		if len(value.Array) != 2 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'get' command")), nil
		}

		key := value.Array[1].Str
		if key == "" {
			return resp.NewError(fmt.Errorf("ERR Protocol error: invalid key")), nil
		}

		val, err := st.Get(key)
		if err != nil {
			if err == store.ErrKeyNotFound || err == store.ErrKeyExpired {
				return resp.NewBulkString(""), nil
			}
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}

		// Convert value to string based on type
		var strVal string
		switch v := val.(type) {
		case string:
			strVal = v
		case int64:
			strVal = fmt.Sprintf("%d", v)
		case float64:
			strVal = fmt.Sprintf("%f", v)
		case map[string]string:
			return resp.NewError(store.ErrWrongType), nil
		default:
			return resp.NewError(store.ErrWrongType), nil
		}

		return resp.NewBulkString(strVal), nil

	case "INCR":
		if len(value.Array) != 2 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'incr' command")), nil
		}

		key := value.Array[1].Str
		if key == "" {
			return resp.NewError(fmt.Errorf("ERR Protocol error: invalid key")), nil
		}

		// Call store Incr which handles atomicity
		val, err := st.Incr(key)
		if err != nil {
			if err == store.ErrWrongType {
				return resp.NewError(fmt.Errorf("ERR value is not an integer or out of range")), nil
			}
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}

		// Return the new value as an integer
		return resp.NewInteger(val), nil

	case "DEL":
		if len(value.Array) < 2 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'del' command")), nil
		}

		keys := make([]string, len(value.Array)-1)
		for i := 1; i < len(value.Array); i++ {
			keys[i-1] = value.Array[i].Str
		}

		count, err := st.Del(keys...)
		if err != nil {
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}
		return resp.NewInteger(int64(count)), nil

	case "HSET":
		if len(value.Array) != 4 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'hset' command")), nil
		}

		key := value.Array[1].Str
		field := value.Array[2].Str
		val := value.Array[3].Str

		created, err := st.HSet(key, field, val)
		if err != nil {
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}
		if created {
			return resp.NewInteger(1), nil
		}
		return resp.NewInteger(0), nil

	case "HGET":
		if len(value.Array) != 3 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'hget' command")), nil
		}

		key := value.Array[1].Str
		field := value.Array[2].Str

		val, err := st.HGet(key, field)
		if err != nil {
			if err == store.ErrKeyNotFound || err == store.ErrKeyExpired {
				return resp.NewBulkString(""), nil
			}
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}
		return resp.NewBulkString(val), nil

	case "HDEL":
		if len(value.Array) < 3 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'hdel' command")), nil
		}

		key := value.Array[1].Str
		fields := make([]string, len(value.Array)-2)
		for i := 2; i < len(value.Array); i++ {
			fields[i-2] = value.Array[i].Str
		}

		count, err := st.HDel(key, fields...)
		if err != nil {
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}
		return resp.NewInteger(int64(count)), nil

	case "HGETALL":
		if len(value.Array) != 2 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'hgetall' command")), nil
		}

		key := value.Array[1].Str
		fields, err := st.HGetAll(key)
		if err != nil {
			if err == store.ErrKeyNotFound || err == store.ErrKeyExpired {
				return resp.NewArray([]resp.Value{}), nil
			}
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}

		// Convert map to array of field-value pairs
		result := make([]resp.Value, 0, len(fields)*2)
		for field, value := range fields {
			result = append(result, resp.NewBulkString(field))
			result = append(result, resp.NewBulkString(value))
		}
		return resp.NewArray(result), nil

	case "HLEN":
		if len(value.Array) != 2 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'hlen' command")), nil
		}

		key := value.Array[1].Str
		length, err := st.HLen(key)
		if err != nil {
			if err == store.ErrKeyNotFound || err == store.ErrKeyExpired {
				return resp.NewInteger(0), nil
			}
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}
		return resp.NewInteger(int64(length)), nil

	case "EXPIRE":
		if len(value.Array) != 3 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'expire' command")), nil
		}

		key := value.Array[1].Str
		seconds, err := strconv.Atoi(value.Array[2].Str)
		if err != nil {
			return resp.NewError(fmt.Errorf("ERR value is not an integer or out of range")), nil
		}

		ok := st.Expire(key, time.Duration(seconds)*time.Second)
		if ok {
			return resp.NewInteger(1), nil
		}
		return resp.NewInteger(0), nil

	case "TTL":
		if len(value.Array) != 2 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'ttl' command")), nil
		}

		key := value.Array[1].Str
		ttl := st.TTL(key)
		return resp.NewInteger(ttlSecondsReply(ttl)), nil

	case "PTTL":
		if len(value.Array) != 2 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'pttl' command")), nil
		}

		key := value.Array[1].Str
		ttl := st.TTL(key)
		return resp.NewInteger(ttlMillisReply(ttl)), nil

	case "EXPIREAT":
		if len(value.Array) != 3 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'expireat' command")), nil
		}
		key := value.Array[1].Str
		seconds, err := strconv.ParseInt(value.Array[2].Str, 10, 64)
		if err != nil {
			return resp.NewError(fmt.Errorf("ERR value is not an integer or out of range")), nil
		}
		if st.ExpireAt(key, time.Unix(seconds, 0)) {
			return resp.NewInteger(1), nil
		}
		return resp.NewInteger(0), nil

	case "PEXPIREAT":
		if len(value.Array) != 3 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'pexpireat' command")), nil
		}
		key := value.Array[1].Str
		millis, err := strconv.ParseInt(value.Array[2].Str, 10, 64)
		if err != nil {
			return resp.NewError(fmt.Errorf("ERR value is not an integer or out of range")), nil
		}
		if st.ExpireAt(key, time.UnixMilli(millis)) {
			return resp.NewInteger(1), nil
		}
		return resp.NewInteger(0), nil

	case "PERSIST":
		if len(value.Array) != 2 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'persist' command")), nil
		}
		if st.Persist(value.Array[1].Str) {
			return resp.NewInteger(1), nil
		}
		return resp.NewInteger(0), nil

	case "KEYS":
		if len(value.Array) != 2 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'keys' command")), nil
		}

		pattern := value.Array[1].Str
		keys := st.Keys(pattern)
		result := make([]resp.Value, len(keys))
		for i, key := range keys {
			result[i] = resp.NewBulkString(key)
		}
		return resp.NewArray(result), nil

	case "LPUSH":
		if len(value.Array) < 3 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'lpush' command")), nil
		}

		key := value.Array[1].Str
		values := make([]string, len(value.Array)-2)
		for i := 2; i < len(value.Array); i++ {
			values[i-2] = value.Array[i].Str
		}

		length, err := st.LPush(key, values...)
		if err != nil {
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}
		return resp.NewInteger(int64(length)), nil

	case "RPUSH":
		if len(value.Array) < 3 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'rpush' command")), nil
		}

		key := value.Array[1].Str
		values := make([]string, len(value.Array)-2)
		for i := 2; i < len(value.Array); i++ {
			values[i-2] = value.Array[i].Str
		}

		length, err := st.RPush(key, values...)
		if err != nil {
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}
		return resp.NewInteger(int64(length)), nil

	case "LPOP":
		if len(value.Array) != 2 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'lpop' command")), nil
		}

		key := value.Array[1].Str
		val, err := st.LPop(key)
		if err != nil {
			if err == store.ErrKeyNotFound || err == store.ErrKeyExpired {
				return resp.NewBulkString(""), nil
			}
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}
		return resp.NewBulkString(val), nil

	case "RPOP":
		if len(value.Array) != 2 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'rpop' command")), nil
		}

		key := value.Array[1].Str
		val, err := st.RPop(key)
		if err != nil {
			if err == store.ErrKeyNotFound || err == store.ErrKeyExpired {
				return resp.NewBulkString(""), nil
			}
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}
		return resp.NewBulkString(val), nil

	case "LLEN":
		if len(value.Array) != 2 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'llen' command")), nil
		}

		key := value.Array[1].Str
		length, err := st.LLen(key)
		if err != nil {
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}
		return resp.NewInteger(int64(length)), nil

	case "LRANGE":
		if len(value.Array) != 4 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'lrange' command")), nil
		}

		key := value.Array[1].Str
		start, err := strconv.Atoi(value.Array[2].Str)
		if err != nil {
			return resp.NewError(fmt.Errorf("ERR value is not an integer or out of range")), nil
		}
		stop, err := strconv.Atoi(value.Array[3].Str)
		if err != nil {
			return resp.NewError(fmt.Errorf("ERR value is not an integer or out of range")), nil
		}

		values, err := st.LRange(key, start, stop)
		if err != nil {
			if err == store.ErrKeyNotFound || err == store.ErrKeyExpired {
				return resp.NewArray([]resp.Value{}), nil
			}
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}

		result := make([]resp.Value, len(values))
		for i, v := range values {
			result[i] = resp.NewBulkString(v)
		}
		return resp.NewArray(result), nil

	case "LINDEX":
		if len(value.Array) != 3 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'lindex' command")), nil
		}

		key := value.Array[1].Str
		index, err := strconv.Atoi(value.Array[2].Str)
		if err != nil {
			return resp.NewError(fmt.Errorf("ERR value is not an integer or out of range")), nil
		}

		val, err := st.LIndex(key, index)
		if err != nil {
			if err == store.ErrKeyNotFound || err == store.ErrKeyExpired {
				return resp.NewBulkString(""), nil
			}
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}
		return resp.NewBulkString(val), nil

	case "BGSAVE":
		s.store.SaveRDBBackground()
		return resp.NewSimpleString("Background saving started"), nil

	case "BGREWRITEAOF":
		s.store.RewriteAOFBackground()
		return resp.NewSimpleString("Background append only file rewriting started"), nil

	case "DEBUG":
		// DEBUG SLEEP <seconds> is a test/ops hook that holds the command
		// dispatch for the given duration. It is used to prove that graceful
		// shutdown waits for an in-flight request instead of cutting the conn.
		if len(value.Array) >= 3 && strings.EqualFold(value.Array[1].Str, "SLEEP") {
			secs, err := strconv.ParseFloat(value.Array[2].Str, 64)
			if err != nil || secs < 0 || secs > 3600 {
				return resp.NewError(fmt.Errorf("ERR invalid DEBUG SLEEP duration")), nil
			}
			time.Sleep(time.Duration(secs * float64(time.Second)))
			return resp.NewSimpleString("OK"), nil
		}
		return resp.NewError(fmt.Errorf("ERR unknown DEBUG subcommand '%s'", func() string {
			if len(value.Array) >= 2 {
				return value.Array[1].Str
			}
			return ""
		}())), nil

	case "LTRIM":
		if len(value.Array) != 4 {
			return resp.NewError(fmt.Errorf("ERR wrong number of arguments for 'ltrim' command")), nil
		}

		key := value.Array[1].Str
		start, err := strconv.Atoi(value.Array[2].Str)
		if err != nil {
			return resp.NewError(fmt.Errorf("ERR value is not an integer or out of range")), nil
		}
		stop, err := strconv.Atoi(value.Array[3].Str)
		if err != nil {
			return resp.NewError(fmt.Errorf("ERR value is not an integer or out of range")), nil
		}

		if err := st.LTrim(key, start, stop); err != nil {
			if err == store.ErrWrongNode {
				return resp.NewError(fmt.Errorf("MOVED")), nil
			}
			return resp.NewError(err), nil
		}
		return resp.NewSimpleString("OK"), nil

	default:
		return resp.NewError(fmt.Errorf("ERR unknown command '%s'", cmdName)), nil
	}
}

// parseExpiryModifier parses a SET expiry modifier and returns the absolute
// expiration instant. Supported forms (Redis-compatible):
//
//	EX <seconds>   relative, seconds
//	PX <millis>    relative, milliseconds
//	EXAT <unix-s>  absolute Unix seconds
//	PXAT <unix-ms> absolute Unix milliseconds
func parseExpiryModifier(mode, arg string) (*time.Time, error) {
	n, err := strconv.ParseInt(arg, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("ERR value is not an integer or out of range")
	}
	now := time.Now()
	var at time.Time
	switch strings.ToUpper(mode) {
	case "EX":
		at = now.Add(time.Duration(n) * time.Second)
	case "PX":
		at = now.Add(time.Duration(n) * time.Millisecond)
	case "EXAT":
		at = time.Unix(n, 0)
	case "PXAT":
		at = time.UnixMilli(n)
	default:
		return nil, fmt.Errorf("ERR syntax error")
	}
	return &at, nil
}

// ttlSecondsReply maps the store TTL duration to the RESP TTL integer,
// preserving Redis sentinels: -2 missing/expired, -1 persistent.
func ttlSecondsReply(ttl time.Duration) int64 {
	switch ttl {
	case -2 * time.Second:
		return -2
	case -1 * time.Second:
		return -1
	default:
		return int64(ttl.Seconds())
	}
}

// ttlMillisReply maps the store TTL duration to the RESP PTTL integer with
// millisecond precision and the same -2/-1 sentinels.
func ttlMillisReply(ttl time.Duration) int64 {
	switch ttl {
	case -2 * time.Second:
		return -2
	case -1 * time.Second:
		return -1
	default:
		return ttl.Milliseconds()
	}
}
