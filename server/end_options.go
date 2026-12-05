package server

import (
	"time"

	"github.com/jumboframes/armorigo/log"

	"github.com/singchia/geminio"
	"github.com/singchia/geminio/delegate"
	"github.com/singchia/geminio/packet"
	"github.com/singchia/geminio/pkg/id"
	"github.com/singchia/go-timer/v2"
)

type EndOptions struct {
	Timer             timer.Timer
	TimerOwner        interface{}
	PacketFactory     packet.PacketFactory
	Log               log.Logger
	Delegate          delegate.ServerDelegate
	ClientID          *uint64
	RemoteMethods     []string
	RemoteMethodCheck bool
	LocalMethods      []*geminio.MethodRPC
	// If set AcceptStreamFunc, the AcceptStream should never be called
	AcceptStreamFunc                func(geminio.Stream)
	ClosedStreamFunc                func(geminio.Stream)
	ReadBufferSize, WriteBufferSize int

	// CloseTimeout bounds how long End.Close waits for the graceful close
	// handshake to complete before escalating to ForceClose. Zero means use
	// the default (DefaultCloseTimeout). A negative value disables the
	// watchdog and restores unbounded waits.
	CloseTimeout time.Duration

	// idFactory and claimClientID are listener-scoped wiring, set by
	// server.Listen through unexported options. Direct callers of
	// NewEndWithConn leave them nil and keep the historical behavior.
	idFactory     id.IDFactory
	claimClientID func(clientID uint64, meta []byte) (uint64, error)
}

func (eo *EndOptions) SetTimer(timer timer.Timer) {
	eo.Timer = timer
	eo.TimerOwner = nil
}

func (eo *EndOptions) SetPacketFactory(packetFactory packet.PacketFactory) {
	eo.PacketFactory = packetFactory
}

func (eo *EndOptions) SetLog(log log.Logger) {
	eo.Log = log
}

func (eo *EndOptions) SetDelegate(delegate delegate.ServerDelegate) {
	eo.Delegate = delegate
}

func (eo *EndOptions) SetClientID(clientID uint64) {
	eo.ClientID = &clientID
}

func (eo *EndOptions) SetWaitRemoteRPCs(methods ...string) {
	eo.RemoteMethods = methods
}

func (eo *EndOptions) SetRemoteRPCCheck() {
	eo.RemoteMethodCheck = true
}

func (eo *EndOptions) SetRegisterLocalRPCs(methodRPCs ...*geminio.MethodRPC) {
	eo.LocalMethods = methodRPCs
}

func (eo *EndOptions) SetAcceptStreamFunc(fn func(geminio.Stream)) {
	eo.AcceptStreamFunc = fn
}

func (eo *EndOptions) SetClosedStreamFunc(fn func(geminio.Stream)) {
	eo.ClosedStreamFunc = fn
}

func (eo *EndOptions) SetBufferSize(read, write int) {
	eo.ReadBufferSize = read
	eo.WriteBufferSize = write
}

// SetCloseTimeout bounds End.Close when the peer is unreachable: once the
// timeout elapses without a completed close handshake, the session is force
// closed locally so Close always returns in finite time.
func (eo *EndOptions) SetCloseTimeout(timeout time.Duration) {
	eo.CloseTimeout = timeout
}

func NewEndOptions() *EndOptions {
	return &EndOptions{
		ReadBufferSize:  -1,
		WriteBufferSize: -1,
	}
}

func MergeEndOptions(opts ...*EndOptions) *EndOptions {
	eo := &EndOptions{
		ReadBufferSize:  -1,
		WriteBufferSize: -1,
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		eo.RemoteMethodCheck = opt.RemoteMethodCheck
		if opt.Timer != nil {
			eo.Timer = opt.Timer
			eo.TimerOwner = opt.TimerOwner
		}
		if opt.PacketFactory != nil {
			eo.PacketFactory = opt.PacketFactory
		}
		if opt.Log != nil {
			eo.Log = opt.Log
		}
		if opt.Delegate != nil {
			eo.Delegate = opt.Delegate
		}
		if opt.ClientID != nil {
			eo.ClientID = opt.ClientID
		}
		if opt.RemoteMethods != nil {
			eo.RemoteMethods = opt.RemoteMethods
		}
		if opt.LocalMethods != nil {
			eo.LocalMethods = opt.LocalMethods
		}
		if opt.AcceptStreamFunc != nil {
			eo.AcceptStreamFunc = opt.AcceptStreamFunc
		}
		if opt.ClosedStreamFunc != nil {
			eo.ClosedStreamFunc = opt.ClosedStreamFunc
		}
		if opt.ReadBufferSize > 0 {
			eo.ReadBufferSize = opt.ReadBufferSize
		}
		if opt.WriteBufferSize > 0 {
			eo.WriteBufferSize = opt.WriteBufferSize
		}
		if opt.CloseTimeout != 0 {
			eo.CloseTimeout = opt.CloseTimeout
		}
		if opt.idFactory != nil {
			eo.idFactory = opt.idFactory
		}
		if opt.claimClientID != nil {
			eo.claimClientID = opt.claimClientID
		}
	}
	return eo
}
