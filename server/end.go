package server

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/jumboframes/armorigo/log"
	"github.com/singchia/geminio"
	"github.com/singchia/geminio/application"
	"github.com/singchia/geminio/conn"
	"github.com/singchia/geminio/multiplexer"
	"github.com/singchia/geminio/options"
	"github.com/singchia/geminio/packet"
	"github.com/singchia/geminio/pkg/id"
	"github.com/singchia/go-timer/v2"
)

// DefaultCloseTimeout bounds a graceful close when the peer has gone silent.
// It matches the dialogue-layer 30 s dismiss-ack wait; the watchdog simply
// guarantees Close() returns even if every layer underneath stalls.
const DefaultCloseTimeout = 30 * time.Second

type ServerEnd struct {
	// we need the opts to hold resources to close
	opts *EndOptions
	geminio.End

	// closeOnce makes Close idempotent at the ServerEnd layer: repeated
	// calls share one bounded shutdown and never re-send a disconnect
	// packet (the conn layer's own once guards the wire packet).
	closeOnce *sync.Once
	// closeDone is closed once the (possibly watchdog-escalated) shutdown
	// finishes; every Close caller blocks on it and then returns.
	closeDone chan struct{}
}

func NewEndWithConn(conn net.Conn, opts ...*EndOptions) (geminio.End, error) {
	return new(conn, opts...)
}

func new(netcn net.Conn, opts ...*EndOptions) (geminio.End, error) {
	// options
	eo := MergeEndOptions(opts...)
	initEndOptions(eo)
	se := &ServerEnd{
		opts:      eo,
		closeOnce: &sync.Once{},
		closeDone: make(chan struct{}),
	}
	if eo.Timer == nil {
		eo.Timer = timer.NewTimer()
		eo.TimerOwner = se
	}
	var (
		err error
		// connection
		cn     conn.Conn
		cnOpts []conn.ServerConnOption
		// multiplexer
		mp       multiplexer.Multiplexer
		mpOpts   []multiplexer.MultiplexerOption
		acceptfn func(multiplexer.Dialogue)
		closedfn func(multiplexer.Dialogue)
		// application
		ep     geminio.End
		epOpts []application.EndOption
	)
	// Publish the application end before asynchronous stream callbacks use it.
	ready := make(chan struct{})
	defer close(ready)
	// we share packet factory, log, timer and delegate for follow 3 layers.

	// connection layer
	cnOpts = []conn.ServerConnOption{
		conn.OptionServerConnPacketFactory(eo.PacketFactory),
		conn.OptionServerConnDelegate(eo.Delegate),
		conn.OptionServerConnLogger(eo.Log),
		conn.OptionServerConnTimer(eo.Timer),
		conn.OptionServerConnBufferSize(eo.ReadBufferSize, eo.WriteBufferSize),
	}
	if eo.ClientID != nil {
		cnOpts = append(cnOpts, conn.OptionServerConnClientID(*eo.ClientID))
	}
	if eo.idFactory != nil {
		cnOpts = append(cnOpts, conn.OptionServerConnIDFactory(eo.idFactory))
	}
	if eo.claimClientID != nil {
		cnOpts = append(cnOpts, conn.OptionServerConnClaimFunc(eo.claimClientID))
	}
	cn, err = conn.NewServerConn(netcn, cnOpts...)
	if err != nil {
		goto ERR
	}
	// multiplexer and application
	if eo.AcceptStreamFunc != nil {
		acceptfn = func(dg multiplexer.Dialogue) {
			<-ready
			if ep != nil {
				ep.(*application.End).AcceptDialogue(dg)
			}
		}
	}
	if eo.ClosedStreamFunc != nil {
		closedfn = func(dg multiplexer.Dialogue) {
			<-ready
			if ep != nil {
				ep.(*application.End).ClosedDialogue(dg)
			}
		}
	}
	// multiplexer
	mpOpts = []multiplexer.MultiplexerOption{
		multiplexer.OptionPacketFactory(eo.PacketFactory),
		multiplexer.OptionDelegate(eo.Delegate),
		multiplexer.OptionLogger(eo.Log),
		multiplexer.OptionTimer(eo.Timer),
		multiplexer.OptionBufferSize(eo.ReadBufferSize, eo.WriteBufferSize),
	}
	if eo.AcceptStreamFunc != nil {
		mpOpts = append(mpOpts, multiplexer.OptionMultiplexerAcceptFunc(acceptfn))
	} else {
		mpOpts = append(mpOpts, multiplexer.OptionMultiplexerAcceptDialogue())
	}
	if eo.ClosedStreamFunc != nil {
		mpOpts = append(mpOpts, multiplexer.OptionMultiplexerClosedFunc(closedfn))
	}
	mp, err = multiplexer.NewDialogueMgr(cn, mpOpts...)
	if err != nil {
		goto ERR
	}
	// application
	epOpts = []application.EndOption{
		application.OptionPacketFactory(eo.PacketFactory),
		application.OptionDelegate(eo.Delegate),
		application.OptionLogger(eo.Log),
		application.OptionTimer(eo.Timer),
		application.OptionWaitRemoteRPCs(eo.RemoteMethods...),
		application.OptionRegisterLocalRPCs(eo.LocalMethods...),
		application.OptionBufferSize(eo.ReadBufferSize, eo.WriteBufferSize),
	}
	if eo.AcceptStreamFunc != nil {
		epOpts = append(epOpts, application.OptionAcceptStreamFunc(eo.AcceptStreamFunc))
	}
	if eo.ClosedStreamFunc != nil {
		epOpts = append(epOpts, application.OptionClosedStreamFunc(eo.ClosedStreamFunc))
	}
	if eo.RemoteMethodCheck {
		epOpts = append(epOpts, application.OptionWithRemoteRPCCheck())
	}
	ep, err = application.NewEnd(cn, mp, epOpts...)
	if err != nil {
		goto ERR
	}
	se.End = ep
	return se, nil
ERR:
	if eo.TimerOwner == se {
		eo.Timer.Close()
	}
	return nil, err
}

func initEndOptions(eo *EndOptions) {
	if eo.Log == nil {
		eo.Log = log.DefaultLog
	}
	if eo.PacketFactory == nil {
		eo.PacketFactory = packet.NewPacketFactory(id.NewIDCounter(id.Even))
	}
}

// Close shuts the session down independently of every other session.
//
// The first call starts one graceful close: queued messages are drained to
// the peer and a single disconnect packet is sent (idempotency of the wire
// packet is enforced inside the conn layer). If the peer is unreachable and
// the handshake cannot complete within CloseTimeout, the local transport is
// force-closed so Close still returns in finite time.
//
// Every subsequent call returns the same result without sending another
// disconnect packet and without re-triggering the offline callback.
func (se *ServerEnd) Close() error {
	se.closeOnce.Do(func() {
		go se.shutdown()
	})
	<-se.closeDone
	return nil
}

func (se *ServerEnd) shutdown() {
	defer close(se.closeDone)

	timeout := se.opts.CloseTimeout
	if timeout == 0 {
		timeout = DefaultCloseTimeout
	}

	// Graceful path: multiplexer drains dialogues, conn sends exactly one
	// disconnect packet. It runs fully detached: when the peer is unreachable
	// the dialogue layer's own 30 s dismiss-ack timeout is what would block
	// it, and Close must not wait on that.
	gracefulDone := make(chan struct{})
	go func() {
		defer close(gracefulDone)
		_ = se.End.Close()
	}()

	if timeout > 0 {
		timer := time.NewTimer(timeout)
		select {
		case <-gracefulDone:
			if !timer.Stop() {
				<-timer.C
			}
		case <-timer.C:
			// Peer lost: escalate instead of waiting the dialogue layer's
			// full 30 s dismiss timeout. ForceClose aborts the multiplexer's
			// blocked Close and cancels the transport locally. It is
			// idempotent and never sends a second disconnect packet.
			_ = se.End.ForceClose()
			<-gracefulDone
		}
	} else {
		<-gracefulDone
	}

	if se.opts.TimerOwner == se {
		// TODO in case of timer closed before connection closed
		se.opts.Timer.Close()
	}
}

func (end *ServerEnd) OpenStreamContext(ctx context.Context, opts ...*options.OpenStreamOptions) (geminio.Stream, error) {
	return geminio.OpenStreamContext(ctx, end.End, opts...)
}
