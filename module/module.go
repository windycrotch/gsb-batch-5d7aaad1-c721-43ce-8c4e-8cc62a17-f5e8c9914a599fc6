package module

import (
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Cyinx/einx/agent"
	"github.com/Cyinx/einx/component"
	"github.com/Cyinx/einx/context"
	"github.com/Cyinx/einx/event"
	"github.com/Cyinx/einx/network"
	"github.com/Cyinx/einx/slog"
	"github.com/Cyinx/einx/timer"
)

type Agent = agent.Agent
type AgentID = agent.AgentID
type Component = component.Component
type ComponentID = component.ComponentID
type EventMsg = event.EventMsg
type EventType = event.EventType
type ComponentEventMsg = event.ComponentEventMsg
type SessionEventMsg = event.SessionEventMsg
type DataEventMsg = event.DataEventMsg
type RpcEventMsg = event.RpcEventMsg
type AwaitRpcEventMsg = event.AwaitRpcEventMsg
type CustomActionEventMsg = event.CustomActionEventMsg
type EventQueue = event.EventQueue
type TimerHandler = timer.TimerHandler
type TimerManager = timer.TimerManager
type SessionMgr = network.SessionMgr
type Module = context.Module
type Context = context.Context
type ProtoTypeID = uint32
type MsgHandler func(Context, interface{})
type RpcHandler func(Context, *ArgsVar)

type ModuleRouter interface {
	RouterMsg(Agent, ProtoTypeID, interface{})
	RouterRpc(Agent, string, []interface{})
	RegisterHandler(ProtoTypeID, MsgHandler)
	RegisterRpcHandler(string, RpcHandler)
}

type ModuleWoker interface {
	Close()
	Run(*sync.WaitGroup)
}

var (
	MODULE_TIMER_INTERVAL = 1
	MODULE_EVENT_LENGTH   = 128

	// ModuleCloseTimeout bounds every shutdown wait (per module worker and
	// the global worker group). Healthy modules finish draining and exit in
	// milliseconds; the timeout is only a safety net so a wedged worker can
	// never pin process shutdown. Tests may shrink it.
	ModuleCloseTimeout = 5 * time.Second

	// ErrModuleShuttingDown is returned to awaiting RPC callers when the
	// module has already begun shutdown and the request could not be queued.
	ErrModuleShuttingDown = errors.New("einx: module is shutting down, rpc request rejected")
	// ErrRpcHandlerNotFound is returned to awaiting RPC callers when no
	// handler is registered for the rpc name.
	ErrRpcHandlerNotFound = errors.New("einx: rpc handler not registered")
)

// ShutdownStats makes the shutdown path observable: every event enqueued
// before/during close is either counted as processed (including events whose
// handler panicked and was recovered) or explicitly discarded.
type ShutdownStats struct {
	Processed int64
	Dropped   int64
	Panics    int64
	Closing   bool
}

type module struct {
	id            AgentID
	evQueue       *EventQueue
	name          string
	msgHandlerMap map[ProtoTypeID]MsgHandler
	rpcHandlerMap map[string]RpcHandler
	agentMap      map[AgentID]Agent
	commgrMap     map[ComponentID]ComponentMgr
	componentMap  map[ComponentID]Component
	awaitMsgPool  *sync.Pool
	rpcMsgPool    *sync.Pool
	dataMsgPool   *sync.Pool
	eventMsgPool  *sync.Pool
	timerManager  *TimerManager
	opCount       int64

	// Shutdown coordination. closeCh is closed once by Close and broadcasts
	// the shutdown request to the worker. workerDone is closed once when the
	// Run goroutine has fully exited, so Close can wait for a real, bounded
	// termination instead of sending on an unbuffered channel that may have
	// no receiver.
	closeOnce      sync.Once
	closeCh        chan struct{}
	workerDone     chan struct{}
	workerDoneOnce sync.Once
	closing        int32

	// Observability counters (atomic).
	processedCount int64
	droppedCount   int64
	panicCount     int64

	context    *ModuleContext
	args       ArgsVar
	eventList  []interface{}
	eventCount uint32
	eventIndex uint32
	beginTime  int64
}

func (m *module) GetID() AgentID {
	return m.id
}

func (m *module) GetName() string {
	return m.name
}
func (m *module) PushEventMsg(ev EventMsg) {
	m.pushEvent(ev)
}

// pushEvent is the single enqueue chokepoint. When the queue has already
// been closed for shutdown, the event never reaches the worker; it is given
// an explicit terminal fate by dropClosedEvent instead of being lost.
func (m *module) pushEvent(ev EventMsg) {
	if m.evQueue.Push(ev) {
		return
	}
	m.dropClosedEvent(ev)
}

// dropClosedEvent resolves/recycles an event that was rejected because the
// module is shutting down. Await RPC callers must always receive an explicit
// result (never block forever); other events are counted and recycled.
func (m *module) dropClosedEvent(ev EventMsg) {
	atomic.AddInt64(&m.droppedCount, 1)
	switch e := ev.(type) {
	case *AwaitRpcEventMsg:
		slog.LogWarning("module", "module [%s] rejected await rpc [%s] during shutdown: %v", m.name, e.RpcName, ErrModuleShuttingDown)
		m.resolveAwait(e, []interface{}{ErrModuleShuttingDown})
		// Do not Reset/recycle e here: the caller still reads e.Await and the
		// buffered channel carries the result. The pooled object is dropped
		// for GC, which is harmless for sync.Pool.
	default:
		slog.LogWarning("module", "module [%s] explicitly dropped event [type=%v] during shutdown", m.name, ev.GetType())
		m.recycleEvent(ev)
	}
}

// recycleEvent returns a dequeued/rejected message to its pool when the
// concrete type owns a pool. It mirrors the recycling done by the normal
// handlers and is safe to call on panic cleanup because the normal recycle
// statements are skipped when a handler panics.
func (m *module) recycleEvent(ev EventMsg) {
	switch e := ev.(type) {
	case *DataEventMsg:
		e.Reset()
		m.dataMsgPool.Put(e)
	case *RpcEventMsg:
		e.Reset()
		m.rpcMsgPool.Put(e)
	case *AwaitRpcEventMsg:
		e.Reset()
		m.awaitMsgPool.Put(e)
	case *SessionEventMsg:
		// PostEvent borrows from eventMsgPool but the regular handler path
		// never returns SessionEventMsg to it; keep the same ownership.
		e.Reset()
	}
}

func (m *module) Close() {
	m.closeOnce.Do(func() {
		atomic.StoreInt32(&m.closing, 1)
		// Close the enqueue gate BEFORE broadcasting to the worker so that
		// once the worker starts its drain, no new event can be accepted into
		// the queue; concurrent producers get an explicit rejection.
		m.evQueue.BeginClose()
		close(m.closeCh)
		slog.LogWarning("module", "module [%s] will close!", m.name)
	})

	// Wait for the worker goroutine to actually exit, bounded. The old
	// implementation sent on an unbuffered channel and could block forever if
	// the worker had already exited (e.g. panic restart accounting mismatch).
	select {
	case <-m.workerDone:
	case <-time.After(ModuleCloseTimeout):
		slog.LogError("module", "module [%s] worker did not exit within %v after close signal (stats=%+v)",
			m.name, ModuleCloseTimeout, m.Stats())
	}
	stats := m.Stats()
	slog.LogWarning("module", "module [%s] closed. shutdown stats: processed=%d dropped=%d panics=%d",
		m.name, stats.Processed, stats.Dropped, stats.Panics)
}

// Stats returns the observable shutdown/processing counters.
func (m *module) Stats() ShutdownStats {
	return ShutdownStats{
		Processed: atomic.LoadInt64(&m.processedCount),
		Dropped:   atomic.LoadInt64(&m.droppedCount),
		Panics:    atomic.LoadInt64(&m.panicCount),
		Closing:   atomic.LoadInt32(&m.closing) != 0,
	}
}

func (m *module) IsClosing() bool {
	return atomic.LoadInt32(&m.closing) != 0
}

func (m *module) AddTimer(delay uint64, op TimerHandler, args ...interface{}) uint64 {
	return m.timerManager.AddTimer(delay, op, args...)
}

func (m *module) RemoveTimer(timerId uint64) bool {
	return m.timerManager.DeleteTimer(timerId)
}

func (m *module) PostEvent(eventType EventType, agent Agent, cid ComponentID, args ...interface{}) {
	e := m.eventMsgPool.Get().(*SessionEventMsg)
	e.MsgType = eventType
	e.Sender = agent
	e.Cid = cid
	e.Args = args
	m.pushEvent(e)
}

func (m *module) PostData(eventType EventType, typeID ProtoTypeID, agent Agent, data interface{}) {
	event := m.dataMsgPool.Get().(*DataEventMsg)
	event.MsgType = eventType
	event.Sender = agent
	event.TypeID = typeID
	event.MsgData = data
	m.pushEvent(event)
}

func (m *module) RpcCall(name string, args ...interface{}) {
	rpc_msg := m.rpcMsgPool.Get().(*RpcEventMsg)
	rpc_msg.MsgType = event.EVENT_MODULE_RPC
	rpc_msg.Sender = m
	rpc_msg.Data = args
	rpc_msg.RpcName = name
	m.pushEvent(rpc_msg)
}

func (m *module) AwaitRpcCall(name string, args ...interface{}) []interface{} {
	rpc_msg := m.awaitMsgPool.Get().(*AwaitRpcEventMsg)
	rpc_msg.MsgType = event.EVENT_MODULE_AWAITRPC
	rpc_msg.Sender = m
	rpc_msg.Data = args
	rpc_msg.RpcName = name
	// Buffered capacity 1: the worker (or the shutdown rejection path) can
	// deliver the single result without a rendezvous with this goroutine,
	// and a duplicate Done can never block the worker.
	await := make(chan []interface{}, 1)
	rpc_msg.Await = await
	m.pushEvent(rpc_msg)
	// Receive from the local channel rather than re-reading rpc_msg.Await:
	// the worker may Reset/recycle the pooled message (and nil its Await
	// field) as soon as the handler finishes, which would race the field read
	// and could hand us a nil channel.
	return <-await
}

func (m *module) RouterMsg(agent Agent, msgID ProtoTypeID, msg interface{}) {
	m.PostData(event.EVENT_TCP_READ_MSG, msgID, agent, msg)
}

func (m *module) RouterRpc(agent Agent, name string, args []interface{}) {
	rpc_msg := m.rpcMsgPool.Get().(*RpcEventMsg)
	rpc_msg.MsgType = event.EVENT_MODULE_RPC
	rpc_msg.Sender = agent
	rpc_msg.Data = args
	rpc_msg.RpcName = name
	m.pushEvent(rpc_msg)
}

func (m *module) RegisterHandler(typeID ProtoTypeID, handler MsgHandler) {
	_, ok := m.msgHandlerMap[typeID]
	if ok == true {
		slog.LogWarning("module", "MsgID[%d] has been registered", typeID)
		return
	}
	m.msgHandlerMap[typeID] = handler
}

func (m *module) RegisterRpcHandler(rpcName string, handler RpcHandler) {
	_, ok := m.rpcHandlerMap[rpcName]
	if ok == true {
		slog.LogWarning("module", "Rpc[%s] has been registered", rpcName)
		return
	}
	m.rpcHandlerMap[rpcName] = handler
}

// Run is the module worker entry. It is launched exactly once per module by
// module.Start / ModuleWorkerPool.Start (and by tests through the same entry).
//
// Message-handler panics are contained per event in dispatchEvent, so a panic
// never tears down this goroutine and never triggers a re-spawn with extra
// WaitGroup accounting. The WaitGroup passed by the caller is therefore
// balanced by exactly one Add/Done pair for the lifetime of the worker.
func (m *module) Run(wait *sync.WaitGroup) {
	runtime.LockOSThread()
	wait.Add(1)
	defer wait.Done()
	// Signal full exit only after the loop has returned; registered before
	// wait.Done so it runs first (LIFO), letting Close observe termination
	// while the caller's WaitGroup is released immediately afterwards.
	defer m.signalWorkerExited()

	m.beginTime = time.Now().UnixNano() / 1e9
	m.runLoop()
}

func (m *module) signalWorkerExited() {
	m.workerDoneOnce.Do(func() {
		close(m.workerDone)
	})
}

func (m *module) runLoop() {
	timerManager := m.timerManager
	evQueue := m.evQueue
	eventChan := evQueue.SemaChan()
	timerTick := time.NewTimer(time.Duration(MODULE_TIMER_INTERVAL) * time.Millisecond)
	defer timerTick.Stop()
	tickC := timerTick.C
	nextWake := 0
	eventList := m.eventList

	for {
		// Drain every batch currently available in the queue.
		for {
			if m.eventIndex >= m.eventCount {
				m.eventCount = evQueue.Get(eventList, uint32(MODULE_EVENT_LENGTH))
				m.eventIndex = 0
			}
			for m.eventIndex < m.eventCount {
				eventMsg := eventList[m.eventIndex].(EventMsg)
				eventList[m.eventIndex] = nil
				m.eventIndex++
				m.dispatchEvent(eventMsg)
				atomic.AddInt64(&m.processedCount, 1)
				m.opCount++
			}
			nextWake = timerManager.Execute(100)
			if m.eventCount <= 0 && nextWake > 0 {
				break
			}
		}

		// Fast path: close was requested while we were draining. The queue
		// gate is already closed (Close closes BeginClose before closeCh),
		// so drainRemaining has a strict quiescent boundary.
		select {
		case <-m.closeCh:
			m.shutdownDrain(eventList)
			m.doClose()
			return
		default:
		}

		if evQueue.WaitNotify() == false {
			continue
		}

		timerTick.Reset(time.Duration(nextWake) * time.Millisecond)
		select {
		case <-m.closeCh:
			m.shutdownDrain(eventList)
			m.doClose()
			return
		case <-eventChan:
		case <-tickC:
		}

		evQueue.WaiterWake()
	}
}

// shutdownDrain processes all events that were accepted into the queue before
// the shutdown gate closed. It runs on the worker goroutine, preserving the
// serial handler execution model. Because the gate rejects every later push,
// the queue is guaranteed to reach zero and the drain terminates even if
// producers are concurrently calling Push.
func (m *module) shutdownDrain(eventList []interface{}) {
	for {
		n := m.evQueue.Get(eventList, uint32(MODULE_EVENT_LENGTH))
		for i := uint32(0); i < n; i++ {
			eventMsg := eventList[i].(EventMsg)
			eventList[i] = nil
			m.dispatchEvent(eventMsg)
			atomic.AddInt64(&m.processedCount, 1)
		}
		if n == 0 {
			return
		}
	}
}

// dispatchEvent runs one event through the normal handler switch with a
// per-event panic guard. A panicking handler is logged and the event is given
// a terminal cleanup: awaiting RPC callers receive an explicit error result,
// pooled messages are recycled, and the worker immediately continues with the
// next event.
func (m *module) dispatchEvent(eventMsg EventMsg) {
	defer func() {
		if r := recover(); r != nil {
			atomic.AddInt64(&m.panicCount, 1)
			slog.LogError("module_recovery", "recover error :%v", r)
			slog.LogError("module_recovery", "%s", string(debug.Stack()))
			m.failEvent(eventMsg, fmt.Errorf("module [%s] message handler panic: %v", m.name, r))
		}
	}()
	m.handleEvent(eventMsg)
}

// failEvent resolves an event whose handler panicked. Await RPC waiters must
// never be left blocked; other pooled messages are returned to their pools.
func (m *module) failEvent(eventMsg EventMsg, cause error) {
	switch e := eventMsg.(type) {
	case *AwaitRpcEventMsg:
		m.resolveAwait(e, []interface{}{cause})
		e.Reset()
		m.awaitMsgPool.Put(e)
	case *RpcEventMsg:
		e.Reset()
		m.rpcMsgPool.Put(e)
	case *DataEventMsg:
		e.Reset()
		m.dataMsgPool.Put(e)
	case *SessionEventMsg:
		e.Reset()
	}
}

// resolveAwait delivers an RPC result to the awaiting caller exactly once in
// effect. The await channel has capacity 1; the non-blocking send means a
// handler that already called Done (and then panicked) cannot overwrite or
// block.
func (m *module) resolveAwait(rpcMsg *AwaitRpcEventMsg, result []interface{}) {
	if rpcMsg == nil || rpcMsg.Await == nil {
		return
	}
	select {
	case rpcMsg.Await <- result:
	default:
	}
}

func (m *module) doClose() {
	for _, c := range m.componentMap {
		c.Close()
	}
	for _, a := range m.agentMap {
		a.Close()
	}
	if PerfomancePrint == true {
		elaspTime := time.Now().UnixNano()/1e9 - m.beginTime
		slog.LogError("perfomance", "module perfomance [%s] %d %d %d", m.name, elaspTime, m.opCount, m.opCount/elaspTime)
	}
	//slog.LogWarning("module", "module [%s] closed!", m.name)
}

func (m *module) handleEvent(eventMsg EventMsg) {
	switch eventMsg.GetType() {
	case event.EVENT_TCP_READ_MSG:
		m.handleDataEvent(eventMsg)
	case event.EVENT_COMPONENT_CREATE:
		m.handleComponentEvent(eventMsg)
	case event.EVENT_COMPONENT_ERROR:
		m.handleComponentError(eventMsg)
	case event.EVENT_TCP_ACCEPTED:
		m.handleAgentEnter(eventMsg)
	case event.EVENT_TCP_CONNECTED:
		m.handleAgentEnter(eventMsg)
	case event.EVENT_TCP_CLOSED:
		m.handleAgentClosed(eventMsg)
	case event.EVENT_MODULE_RPC:
		m.handleRpc(eventMsg)
	case event.EVENT_MODULE_AWAITRPC:
		m.handleAwaitRpc(eventMsg)
	case event.EVENT_COMPONENT_CUSTOM:
		m.handleCustomAction(eventMsg)
	default:
		slog.LogError("einx", "handleEvent unknow event msg [%v]", eventMsg.GetType())
	}
}

func (m *module) handleDataEvent(eventMsg EventMsg) {
	dataEventMsg := eventMsg.(*DataEventMsg)
	handler, ok := m.msgHandlerMap[dataEventMsg.TypeID]
	if ok == true {
		ctx := m.context
		ctx.s = dataEventMsg.Sender
		defer ctx.Reset()
		handler(ctx, dataEventMsg.MsgData)
	} else {
		slog.LogError("module", "module [%s] unregister msg handler msg type id[%d] %v!", m.name, dataEventMsg.TypeID, ok)
	}
	eventMsg.Reset()
	m.dataMsgPool.Put(eventMsg)
}

func (m *module) handleComponentEvent(eventMsg EventMsg) {
	comEvent := eventMsg.(*ComponentEventMsg)
	c := comEvent.Sender
	if _, ok := m.componentMap[c.GetID()]; ok == true {
		slog.LogError("pakage", "module[%v] register pakage[%v]", m.name, c.GetID())
		return
	}
	mgr := comEvent.Attach.(ComponentMgr)
	m.commgrMap[c.GetID()] = mgr
	m.componentMap[c.GetID()] = c
	ctx := m.context
	ctx.c = c
	mgr.OnComponentCreate(ctx, c.GetID())
	ctx.Reset()
}

func (m *module) handleComponentError(eventMsg EventMsg) {
	comEvent := eventMsg.(*ComponentEventMsg)
	c := comEvent.Sender
	if mgr, ok := m.commgrMap[c.GetID()]; ok == true {
		ctx := m.context
		ctx.c = c
		ctx.t = comEvent.Attach
		mgr.OnComponentError(ctx, comEvent.Err)
		ctx.Reset()
		return
	}
	slog.LogError("pakage", "module[%v] not register pakage[%v] manager cant handle error:%v", m.name, c.GetID(), comEvent.Attach)
}

func (m *module) handleAgentEnter(eventMsg EventMsg) {
	s := eventMsg.(*SessionEventMsg)
	a := s.Sender.(Agent)
	m.agentMap[a.GetID()] = a

	if sesMgr, ok := m.commgrMap[s.Cid]; ok == true {
		sesMgr.(SessionMgr).OnLinkerConnected(a.GetID(), a)
		return
	}

	slog.LogError("agent", "module[%v] agent enter not found pakage[%v]", m.name, s.Cid)
}

func (m *module) handleAgentClosed(eventMsg EventMsg) {
	s := eventMsg.(*SessionEventMsg)
	sender := s.Sender.(Agent)
	delete(m.agentMap, sender.GetID())
	if sesMgr, ok := m.commgrMap[s.Cid]; ok == true {
		var err error = nil
		if len(s.Args) > 0 {
			err, _ = s.Args[0].(error)
		}
		sesMgr.(SessionMgr).OnLinkerClosed(sender.GetID(), sender, err)
		return
	}

	slog.LogError("agent", "module[%v] agent closed not found pakage[%v]", m.name, s.Cid)
}

func (m *module) handleRpc(eventMsg EventMsg) {
	rpcMsg := eventMsg.(*RpcEventMsg)
	if handler, ok := m.rpcHandlerMap[rpcMsg.RpcName]; ok == true {
		ctx := m.context
		args := &m.args
		ctx.s = rpcMsg.Sender
		args.ref(rpcMsg.Data)
		defer func() {
			args.clear()
			ctx.Reset()
		}()
		handler(ctx, args)
	} else {
		slog.LogError("module", "module [%v] unregister rpc handler! rpc name:[%v]", m.name, rpcMsg.RpcName)
	}
	eventMsg.Reset()
	m.rpcMsgPool.Put(rpcMsg)
}

func (m *module) handleAwaitRpc(eventMsg EventMsg) {
	rpcMsg := eventMsg.(*AwaitRpcEventMsg)
	if handler, ok := m.rpcHandlerMap[rpcMsg.RpcName]; ok == true {
		ctx := &ModuleContext{}
		args := &m.args
		ctx.s = rpcMsg.Sender
		ctx.u = rpcMsg.Await
		args.ref(rpcMsg.Data)
		// Clear shared arg state even if the handler panics; the per-event
		// guard in dispatchEvent then resolves the waiter with the panic.
		defer args.clear()
		handler(ctx, args)
	} else {
		slog.LogError("module", "module [%v] unregister rpc handler! rpc name:[%v]", m.name, rpcMsg.RpcName)
		// Always backfill a definite result so AwaitRpcCall never hangs.
		m.resolveAwait(rpcMsg, []interface{}{ErrRpcHandlerNotFound})
	}
	eventMsg.Reset()
	m.awaitMsgPool.Put(rpcMsg)
}

func (m *module) handleCustomAction(eventMsg EventMsg) {
	customMsg := eventMsg.(CustomActionEventMsg)
	action := customMsg.GetAction()
	if action != nil {
		action(customMsg)
	}
}
