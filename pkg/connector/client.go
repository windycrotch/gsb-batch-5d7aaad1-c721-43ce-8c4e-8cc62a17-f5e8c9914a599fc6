package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/util/exerrors"
	"go.mau.fi/util/exsync"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	waTypes "go.mau.fi/whatsmeow/types"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
	"go.mau.fi/mautrix-meta/pkg/metaid"
)

type MetaClient struct {
	Main      *MetaConnector
	Client    *messagix.Client
	LoginMeta *metaid.UserLoginMetadata
	UserLogin *bridgev2.UserLogin
	Ghost     *bridgev2.Ghost

	stopHandlingTables   atomic.Pointer[context.CancelFunc]
	initialTable         atomic.Pointer[table.LSTable]
	initialTableHandled  atomic.Bool
	unhandledTables      atomic.Int32
	parsedTables         []*parsedTable
	parsedTablesLock     sync.Mutex
	parsedTablesWake     chan struct{}
	tableLoopLock        sync.Mutex
	backfillCollectors   map[int64]*BackfillCollector
	historyReadStates    *exsync.Map[int64, historyReadState]
	backfillLock         sync.Mutex
	mediaRefreshLock     exsync.KeyedMutex[int64]
	connectLock          sync.Mutex
	pushRegistrationLock sync.Mutex
	stopConnectAttempt   atomic.Pointer[context.CancelFunc]
	permanentErrored     atomic.Bool
	reconnectGate        reconnectGate
	reconnectGen         connectionGeneration
	e2eeReconnectGen     connectionGeneration
	connState            *connectionState
	// reconnectStateStore overrides Main.DB for tests; nil means use Main.DB.
	testReconnectStateStore reconnectStateStore
	// reconnectTestHook replaces the connect step in tests; nil means use connect.
	reconnectTestHook func()

	editChannels *exsync.Map[string, chan *FBEditEvent]

	connectBackgroundEvt           chan connectBackgroundEvent
	connectBackgroundWAOfflineSync *exsync.Event
	connectBackgroundWAEventCount  atomic.Uint32

	stopPeriodicReconnect atomic.Pointer[context.CancelFunc]
	lastFullReconnect     time.Time
	lastError24Reconnect  time.Time
	connectWaiter         *exsync.Event
	e2eeConnectWaiter     *exsync.Event
	firstE2EEConnectDone  bool

	lastStateSave     time.Time
	lastStateSaveLock sync.Mutex

	E2EEClient            *whatsmeow.Client
	WADevice              *store.Device
	e2eeConnectLock       sync.Mutex
	stopE2EEReconnect     atomic.Pointer[context.CancelFunc]
	e2eeReconnectAttempts atomic.Int32
	e2eeLogoutRetried     atomic.Bool

	waLastPresence waTypes.Presence

	pollSendLock sync.Mutex
	pendingPoll  atomic.Pointer[pendingPollSend]

	pollQueries sync.Map

	requestedThreads    *exsync.Set[int64]
	requestedHybridKeys *exsync.Set[int64]
	typingThreads       *exsync.Set[int64]
}

func (m *MetaConnector) getMessagixConfig() *messagix.Config {
	return &messagix.Config{
		ClientSettings:            m.Bridge.GetHTTPClientSettings(),
		LogRedactedLoginResponses: m.Config.LogRedactedLoginResponses,
	}
}

func (m *MetaConnector) LoadUserLogin(ctx context.Context, login *bridgev2.UserLogin) error {
	loginMetadata := login.Metadata.(*metaid.UserLoginMetadata)
	if err := validateNativeSession(loginMetadata.NativeSession); err != nil {
		return err
	}
	if login.Client != nil {
		login.Client.Disconnect()
	}
	c := &MetaClient{
		Main:      m,
		LoginMeta: loginMetadata,
		UserLogin: login,

		parsedTablesWake:    make(chan struct{}, 1),
		backfillCollectors:  make(map[int64]*BackfillCollector),
		historyReadStates:   exsync.NewMap[int64, historyReadState](),
		requestedThreads:    exsync.NewSet[int64](),
		requestedHybridKeys: exsync.NewSet[int64](),
		typingThreads:       exsync.NewSet[int64](),

		connectBackgroundWAOfflineSync: exsync.NewEvent(),

		connectWaiter:     exsync.NewEvent(),
		e2eeConnectWaiter: exsync.NewEvent(),
	}
	c.editChannels = exsync.NewMap[string, chan *FBEditEvent]()
	c.connState = newConnectionState(bridgeStateSenderFunc(c.sendBridgeState))
	login.Client = c
	login.Client = c
	return nil
}

var (
	_ bridgev2.NetworkAPI      = (*MetaClient)(nil)
	_ status.BridgeStateFiller = (*MetaClient)(nil)
)

func (m *MetaClient) ensureMessagixClient() {
	m.ensureMessagixClientForGeneration(m.reconnectGen.Current())
}

// ensureMessagixClientForGeneration creates the messagix client with its event
// handler permanently bound to gen, so events from a superseded connection are
// dropped even if they arrive after the client was replaced.
func (m *MetaClient) ensureMessagixClientForGeneration(gen uint64) {
	if m.LoginMeta.Cookies != nil && m.Client == nil {
		m.LoginMeta.Cookies.Platform = m.LoginMeta.Platform
		m.Client = messagix.NewClient(
			m.LoginMeta.Cookies,
			m.UserLogin.Log.With().Str("component", "messagix").Logger(),
			m.Main.getMessagixConfig(),
		)
		m.Client.SetEventHandler(m.handleMetaEventHandlerForGeneration(gen))
		m.Client.MessengerLite.SetNativeSession(m.LoginMeta.NativeSession)
		if m.Main.Config.ProxyOther && m.Main.Bridge.Config.Proxy.IsConfigured() {
			m.Client.GetHTTP().GetNewProxy = m.Main.Bridge.GetProxy
		}
	}
}

func (m *MetaClient) handleMetaEventHandlerForGeneration(gen uint64) messagix.EventHandler {
	return func(ctx context.Context, rawEvt any) {
		m.handleMetaEventForGeneration(ctx, gen, rawEvt)
	}
}

func (m *MetaClient) Connect(ctx context.Context) {
	if !m.connectLock.TryLock() {
		zerolog.Ctx(ctx).Error().Msg("Connect called multiple times in parallel")
		return
	}
	defer m.connectLock.Unlock()
	m.connect(ctx)
}

func (m *MetaClient) connect(ctx context.Context) {
	m.historyReadStates.Clear()
	gen := m.reconnectGen.Next()
	if m.connState.Meta().StateEvent == "" && m.connState.WA().StateEvent == "" {
		// Ensure both states start at CONNECTING now
		connecting := status.BridgeState{StateEvent: status.StateConnecting}
		m.connState.SetMeta(connecting)
		m.connState.SetWA(connecting)
	}
	retryCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if oldCancel := m.stopConnectAttempt.Swap(&cancel); oldCancel != nil {
		(*oldCancel)()
	}
	m.connectWithRetry(retryCtx, ctx, gen, 0)
}

const MaxConnectRetries = 10

func (m *MetaClient) connectWithRetry(retryCtx, ctx context.Context, gen uint64, attempts int) {
	if m.LoginMeta.Platform == types.Instagram {
		m.permanentErrored.Store(true)
		m.emitMetaState(gen, status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      IGNotSupported,
		})
		return
	}
	if m.LoginMeta.Cookies != nil && m.LoginMeta.Platform.IsMessengerLite() && m.LoginMeta.NativeSession == nil {
		m.permanentErrored.Store(true)
		m.emitMetaState(gen, status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      MetaNoNativeSession,
		})
		return
	}
	m.ensureMessagixClientForGeneration(gen)
	cli := m.Client
	if cli == nil {
		m.emitMetaState(gen, status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      MetaNotLoggedIn,
		})
		return
	}
	if attempts > 0 {
		retryIn := time.Duration(1<<attempts) * time.Second
		zerolog.Ctx(ctx).Debug().Stringer("retry_in", retryIn).Msg("Sleeping before retrying connection")
		select {
		case <-time.After(retryIn):
		case <-retryCtx.Done():
			zerolog.Ctx(ctx).Err(ctx.Err()).Msg("Connection cancelled during sleep")
			return
		}
	} else if state, lastUsed, err := m.Main.DB.GetReconnectionState(ctx, m.UserLogin.ID); err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to get reconnection state")
	} else if state != nil {
		if !m.Main.Config.CacheConnectionState {
			zerolog.Ctx(ctx).Debug().Msg("Not using saved reconnection state as it's disabled in the config")
		} else if err = cli.LoadState(state); err != nil {
			zerolog.Ctx(ctx).Err(err).
				Time("last_used", lastUsed).
				Msg("Failed to load reconnection state")
		} else {
			zerolog.Ctx(ctx).Debug().
				Time("last_used", lastUsed).
				Msg("Reconnecting with cached state")
			m.connectWithCache(ctx, gen)
			return
		}
	} else {
		zerolog.Ctx(ctx).Debug().Msg("No saved reconnection state")
	}
	if !cli.GetHTTP().UpdateProxy(ctx, "connect") {
		m.emitMetaState(gen, status.BridgeState{
			StateEvent: status.StateUnknownError,
			Error:      MetaProxyUpdateFail,
		})
		return
	}
	m.initialTableHandled.Store(false)
	m.permanentErrored.Store(false)
	currentUser, initialTable, err := cli.LoadMessagesPage(ctx)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to load messages page")
		if stopPeriodicReconnect := m.stopPeriodicReconnect.Swap(nil); stopPeriodicReconnect != nil {
			(*stopPeriodicReconnect)()
		}
		if errors.Is(err, httpclient.ErrTokenInvalidated) || errors.Is(err, httpclient.ErrUserIDIsZero) {
			state := status.BridgeState{
				StateEvent: status.StateBadCredentials,
				Error:      MetaCookieRemoved,
			}
			if errors.Is(err, httpclient.ErrTokenInvalidatedRedirect) {
				state.Error = MetaRedirectedToLoginPage
			} else if errors.Is(err, httpclient.ErrUserIDIsZero) {
				state.Error = MetaUserIDIsZero
			}
			m.emitMetaState(gen, state)
			m.Client = nil
			m.LoginMeta.Cookies = nil
			err = m.UserLogin.Save(ctx)
			if err != nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to save user login after clearing cookies")
			}
		} else if errors.Is(err, httpclient.ErrChallengeRequired) {
			// Note: this is probably exclusive to instagram
			m.permanentErrored.Store(true)
			m.emitMetaState(gen, status.BridgeState{
				StateEvent: status.StateBadCredentials,
				Error:      FBChallengeRequired,
				UserAction: status.UserActionRestart,
				Info:       map[string]any{"open_url": httpclient.GetErrorRedirectURL(err)},
			})
		} else if errors.Is(err, httpclient.ErrAccountSuspended) {
			// Note: this is probably exclusive to instagram
			m.permanentErrored.Store(true)
			m.emitMetaState(gen, status.BridgeState{
				StateEvent: status.StateBadCredentials,
				Error:      FBAccountSuspended,
				UserAction: status.UserActionRestart,
				Info:       map[string]any{"open_url": httpclient.GetErrorRedirectURL(err)},
			})
		} else if errors.Is(err, httpclient.ErrCheckpointRequired) {
			m.permanentErrored.Store(true)
			m.emitMetaState(gen, status.BridgeState{
				StateEvent: status.StateBadCredentials,
				Error:      FBCheckpointRequired,
				UserAction: status.UserActionRestart,
				Info:       map[string]any{"open_url": httpclient.GetErrorRedirectURL(err)},
			})
		} else if errors.Is(err, httpclient.ErrConsentRequired) {
			m.permanentErrored.Store(true)
			m.emitMetaState(gen, status.BridgeState{
				StateEvent: status.StateBadCredentials,
				Error:      FBConsentRequired,
				UserAction: status.UserActionRestart,
				Info:       map[string]any{"open_url": httpclient.GetErrorRedirectURL(err)},
			})
		} else if lsErr := (&types.ErrorResponse{}); errors.As(err, &lsErr) {
			stateEvt := status.StateUnknownError
			if lsErr.ErrorCode == 1357053 {
				stateEvt = status.StateBadCredentials
				m.permanentErrored.Store(true)
			} else if attempts < MaxConnectRetries {
				stateEvt = status.StateTransientDisconnect
			}
			m.emitMetaState(gen, status.BridgeState{
				StateEvent: stateEvt,
				Error:      status.BridgeStateErrorCode(fmt.Sprintf("meta-lserror-%d", lsErr.ErrorCode)),
				Message:    "Facebook returned an error while connecting",
				Info:       map[string]any{"go_error": lsErr.Error()},
			})
			if stateEvt == status.StateTransientDisconnect {
				m.connectWithRetry(retryCtx, ctx, gen, attempts+1)
			}
		} else if gqlErr := (&types.GraphQLError{}); errors.As(err, &gqlErr) {
			// TODO determine if this should retry
			m.emitMetaState(gen, status.BridgeState{
				StateEvent: status.StateUnknownError,
				Error:      MetaGraphQLError,
				Message:    gqlErr.Message,
			})
		} else if attempts < MaxConnectRetries && !errors.Is(err, httpclient.ErrVersionIDNotFound) {
			m.emitMetaState(gen, status.BridgeState{
				StateEvent: status.StateTransientDisconnect,
				Error:      MetaConnectError,
			})
			m.connectWithRetry(retryCtx, ctx, gen, attempts+1)
		} else if m.LoginMeta.Platform.IsMessengerLite() && errors.Is(err, httpclient.ErrPageInternalServerError) {
			m.emitMetaState(gen, status.BridgeState{
				StateEvent:         status.StateUnknownError,
				Error:              MetaInboxLoadFailed,
				BlockAutoReconnect: true,
				Info: map[string]any{
					"go_error": err.Error(),
				},
			})
		} else {
			m.emitMetaState(gen, status.BridgeState{
				StateEvent: status.StateUnknownError,
				Error:      MetaConnectError,
				Info: map[string]any{
					"go_error": err.Error(),
				},
			})
		}
		return
	}
	if retryCtx.Err() != nil {
		zerolog.Ctx(ctx).Err(ctx.Err()).Msg("Connection cancelled")
		return
	}
	m.connectWithTable(ctx, gen, initialTable, currentUser)
}

func (m *MetaClient) connectWithTable(ctx context.Context, gen uint64, initialTable *table.LSTable, currentUser types.UserInfo) {
	zerolog.Ctx(ctx).Debug().Msg("Loaded messages page, connecting to MQTT with initial table")
	go m.handleTableLoop(ctx, gen)
	m.permanentErrored.Store(false)

	var err error
	m.Ghost, err = m.Main.Bridge.GetGhostByID(ctx, networkid.UserID(m.UserLogin.ID))
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to get own ghost")
		m.emitMetaState(gen, status.BridgeState{
			StateEvent: status.StateUnknownError,
			Error:      MetaConnectError,
		})
		return
	}
	m.UserLogin.RemoteName = currentUser.GetName()
	m.UserLogin.RemoteProfile.Name = currentUser.GetName()
	m.UserLogin.RemoteProfile.Avatar = m.Ghost.AvatarMXC

	m.initialTable.Store(initialTable)

	cli := m.Client
	if cli == nil {
		zerolog.Ctx(ctx).Warn().Msg("Client was disconnected before connecting with initial table")
		return
	}
	err = cli.Connect(ctx)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to connect")
		m.emitMetaState(gen, status.BridgeState{
			StateEvent: status.StateUnknownError,
			Error:      MetaConnectError,
		})
		return
	}
	if m.Client != cli {
		zerolog.Ctx(ctx).Warn().Msg("Client was disconnected while connecting with initial table")
		cli.Disconnect()
		return
	}

	go m.periodicReconnect(gen)
}

func (m *MetaClient) connectWithCache(ctx context.Context, gen uint64) {
	go m.handleTableLoop(ctx, gen)

	m.initialTableHandled.Store(true)
	err := m.Client.Connect(ctx)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to connect")
		m.emitMetaState(gen, status.BridgeState{
			StateEvent: status.StateUnknownError,
			Error:      MetaConnectError,
		})
		return
	}

	go m.periodicReconnect(gen)
}

func (m *MetaClient) periodicReconnect(gen uint64) {
	if m.Main.Config.ForceRefreshIntervalSeconds <= 0 {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if oldCancel := m.stopPeriodicReconnect.Swap(&cancel); oldCancel != nil {
		(*oldCancel)()
	}
	interval := time.Duration(m.Main.Config.ForceRefreshIntervalSeconds) * time.Second
	interval -= rand.N(interval / 10)
	timer := time.NewTimer(interval)
	defer timer.Stop()
	m.UserLogin.Log.Info().Stringer("interval", interval).Msg("Starting periodic reconnect loop")
	for {
		select {
		case <-timer.C:
			if !m.reconnectGen.IsCurrent(gen) {
				m.UserLogin.Log.Debug().Msg("Periodic reconnect timer belongs to a previous connection, ignoring")
				return
			}
			m.UserLogin.Log.Info().Msg("Doing periodic reconnect")
			m.FullReconnect()
		case <-ctx.Done():
			return
		}
	}
}

func (m *MetaClient) tryConnectE2EE(fromConnectFailure bool) {
	gen := m.e2eeReconnectGen.Current()
	m.tryConnectE2EEForGeneration(gen, fromConnectFailure)
}

// tryConnectE2EEForGeneration connects the encrypted socket on behalf of gen.
// If a newer generation exists by the time this is called (or the connection
// attempt changes while it runs) the work is stale and must not touch the client.
func (m *MetaClient) tryConnectE2EEForGeneration(gen uint64, fromConnectFailure bool) {
	if !m.e2eeReconnectGen.IsCurrent(gen) {
		m.UserLogin.Log.Debug().Msg("Ignoring stale e2ee connect attempt")
		return
	}
	defer func() {
		if v := recover(); v != nil {
			m.UserLogin.Log.Err(exerrors.RecoverToError(v)).
				Bytes(zerolog.ErrorStackFieldName, debug.Stack()).
				Msg("Panic in e2ee connector")
			m.emitWAState(gen, status.BridgeState{
				StateEvent: status.StateUnknownError,
				Error:      WAConnectError,
				Info: map[string]any{
					"go_error": fmt.Sprintf("panic: %v", v),
				},
			})
			m.scheduleE2EEReconnect(gen)
		}
	}()
	err := m.connectE2EEForGeneration(gen)
	if err != nil {
		if m.connState.WA().StateEvent != status.StateBadCredentials && m.connState.WA().StateEvent != status.StateUnknownError {
			m.emitWAState(gen, status.BridgeState{
				StateEvent: status.StateUnknownError,
				Error:      WAConnectError,
				Info: map[string]any{
					"go_error": err.Error(),
				},
			})
		}
		if fromConnectFailure {
			m.UserLogin.Log.Err(err).Msg("Failed to connect to e2ee after 415 error")
		} else {
			m.UserLogin.Log.Err(err).Msg("Failed to connect to e2ee")
		}
		if errors.Is(err, messagix.ErrICDCUnauthorized) {
			if !m.permanentErrored.Load() && m.canReconnect() {
				m.UserLogin.Log.Debug().Msg("Doing full reconnect after e2ee device registration was unauthorized")
				go m.FullReconnect()
			}
			return
		}
		m.scheduleE2EEReconnect(gen)
	}
}

// scheduleE2EEReconnect arms an encrypted-connection retry tied to gen. A timer
// armed by an older connection attempt is cancelled first, and the firing timer
// checks its generation before doing anything.
func (m *MetaClient) scheduleE2EEReconnect(gen uint64) {
	if !m.e2eeReconnectGen.IsCurrent(gen) {
		return
	}
	attempts := m.e2eeReconnectAttempts.Add(1)
	backoff := min(time.Duration(1<<min(attempts, 10))*time.Second, messagix.MaxConnectBackoff)
	backoff = backoff/2 + rand.N(backoff/2)
	ctx, cancel := context.WithCancel(context.Background())
	if oldCancel := m.stopE2EEReconnect.Swap(&cancel); oldCancel != nil {
		(*oldCancel)()
	}
	m.UserLogin.Log.Debug().Stringer("reconnect_in", backoff).Msg("Scheduling e2ee reconnect")
	go func() {
		defer cancel()
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return
		}
		if m.stopE2EEReconnect.CompareAndSwap(&cancel, nil) &&
			m.e2eeReconnectGen.IsCurrent(gen) &&
			m.Client != nil && m.connState.WA().StateEvent == status.StateUnknownError {
			m.reconnectE2EEForGeneration(gen)
		}
	}()
}

func (m *MetaClient) reconnectE2EE() {
	m.reconnectE2EEForGeneration(m.e2eeReconnectGen.Current())
}

func (m *MetaClient) reconnectE2EEForGeneration(gen uint64) {
	if !m.e2eeReconnectGen.IsCurrent(gen) {
		m.UserLogin.Log.Debug().Msg("Ignoring stale e2ee reconnect")
		return
	}
	m.UserLogin.Log.Debug().Msg("Reconnecting e2ee client after error")
	m.e2eeConnectWaiter.Clear()
	m.e2eeConnectLock.Lock()
	if cli := m.E2EEClient; cli != nil {
		cli.Disconnect()
		m.E2EEClient = nil
	}
	// The store may have deleted the device, so load it again by ID
	m.WADevice = nil
	m.e2eeConnectLock.Unlock()
	m.tryConnectE2EEForGeneration(gen, false)
}

func (m *MetaClient) connectE2EE() error {
	return m.connectE2EEForGeneration(m.e2eeReconnectGen.Current())
}

func (m *MetaClient) connectE2EEForGeneration(gen uint64) error {
	m.e2eeConnectLock.Lock()
	defer m.e2eeConnectLock.Unlock()
	if m.E2EEClient != nil {
		return fmt.Errorf("already connected to e2ee")
	}
	log := m.UserLogin.Log.With().Str("component", "e2ee").Logger()
	ctx := log.WithContext(m.Main.Bridge.BackgroundCtx)
	var err error
	if m.WADevice == nil && m.LoginMeta.WADeviceID != 0 {
		m.WADevice, err = m.Main.DeviceStore.GetDevice(ctx, waTypes.JID{User: string(m.UserLogin.ID), Device: m.LoginMeta.WADeviceID, Server: waTypes.MessengerServer})
		if err != nil {
			return fmt.Errorf("failed to get whatsmeow device: %w", err)
		} else if m.WADevice == nil {
			log.Warn().Uint16("device_id", m.LoginMeta.WADeviceID).Msg("Existing device not found in store")
		}
	}
	isNew := false
	if m.WADevice == nil {
		isNew = true
		m.WADevice = m.Main.DeviceStore.NewDevice()
		if session := m.LoginMeta.NativeSession; session != nil {
			m.WADevice.FacebookUUID = session.DeviceID
		} else if suggested := m.Client.MessengerLite.GetSuggestedDeviceID(); suggested != uuid.Nil {
			m.WADevice.FacebookUUID = suggested
		}
	}
	m.Client.SetDevice(m.WADevice)

	if isNew {
		fbid := metaid.ParseUserLoginID(m.UserLogin.ID)
		log.Info().Msg("Registering new e2ee device")
		err = m.Client.RegisterE2EE(ctx, fbid)
		if err != nil {
			return fmt.Errorf("failed to register e2ee device: %w", err)
		}
		m.LoginMeta.WADeviceID = m.WADevice.ID.Device
		staleDevice, err := m.Main.DeviceStore.GetDevice(ctx, *m.WADevice.ID)
		if err != nil {
			return fmt.Errorf("failed to check for existing whatsmeow device: %w", err)
		} else if staleDevice != nil {
			log.Warn().
				Stringer("jid", m.WADevice.ID).
				Msg("Meta reissued an existing device ID, deleting old device keys from store")
			err = m.Main.DeviceStore.DeleteDevice(ctx, staleDevice)
			if err != nil {
				return fmt.Errorf("failed to delete old whatsmeow device: %w", err)
			}
		}
		err = m.WADevice.Save(ctx)
		if err != nil {
			return fmt.Errorf("failed to save whatsmeow device store: %w", err)
		}
		err = m.UserLogin.Save(ctx)
		if err != nil {
			return fmt.Errorf("failed to save device ID to user login: %w", err)
		}
	}
	m.E2EEClient, err = m.Client.PrepareE2EEClient()
	if err != nil {
		return fmt.Errorf("failed to prepare e2ee client: %w", err)
	}
	if m.Main.Config.ProxyE2EE && m.Main.Bridge.Config.Proxy.URL != "" {
		m.E2EEClient.SetProxyAddress(m.Main.Bridge.Config.Proxy.URL)
	}
	if m.Main.Bridge.Config.PortalEventBuffer == 0 {
		m.E2EEClient.SynchronousAck = true
		m.E2EEClient.EnableDecryptedEventBuffer = true
	}
	m.E2EEClient.AddEventHandlerWithSuccessStatus(func(rawEvt any) bool {
		return m.e2eeEventHandlerForGeneration(gen, rawEvt)
	})
	err = m.E2EEClient.Connect()
	if err != nil {
		return fmt.Errorf("failed to connect to e2ee socket: %w", err)
	}
	return nil
}

func (m *MetaClient) reconnectStateStore() reconnectStateStore {
	if m.testReconnectStateStore != nil {
		return m.testReconnectStateStore
	}
	if m.Main != nil && m.Main.DB != nil {
		return m.Main.DB
	}
	return nil
}

func (m *MetaClient) saveConnectionState(ctx context.Context, state json.RawMessage) {
	if !m.Main.Config.CacheConnectionState {
		return
	}
	m.lastStateSaveLock.Lock()
	ratelimited := time.Since(m.lastStateSave) < time.Minute
	if !ratelimited {
		m.lastStateSave = time.Now()
	}
	m.lastStateSaveLock.Unlock()
	if state == nil {
		if ratelimited {
			return
		}
		if m.Client == nil {
			return
		}
		var err error
		state, err = m.Client.DumpState()
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to dump reconnection state")
			return
		}
		if state == nil {
			return
		}
	}
	// Never let a failed cache write (or a hanging store) block the caller.
	saveReconnectStateBestEffort(ctx, m.reconnectStateStore(), m.UserLogin.ID, state, zerolog.Ctx(ctx))
}

func (m *MetaClient) Disconnect() {
	state := m.disconnect(true)
	m.persistStateOnDisconnect(state)
	m.connState.Clear()
}

// persistStateOnDisconnect writes the reconnection cache only for a clean teardown
// and never lets a cache failure (or a slow store) block the disconnect.
func (m *MetaClient) persistStateOnDisconnect(state json.RawMessage) {
	pendingInitialTable := m.initialTable.Load() != nil
	handled := m.initialTableHandled.Load()
	unhandled := m.unhandledTables.Load()
	if state == nil {
		return
	}
	if !shouldSaveConnectionState(handled, pendingInitialTable, unhandled) {
		switch {
		case !handled:
			m.UserLogin.Log.Warn().Msg("Initial table wasn't handled before disconnect, not saving reconnection state")
		case pendingInitialTable:
			m.UserLogin.Log.Warn().Msg("Cached initial table wasn't handled before disconnect, not saving reconnection state")
		default:
			m.UserLogin.Log.Warn().Msg("Some tables weren't handled before disconnect, not saving reconnection state")
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), reconnectStateSaveTimeout)
	defer cancel()
	m.saveConnectionState(m.UserLogin.Log.WithContext(ctx), state)
}

// disconnect tears down both sockets and all timers/callbacks belonging to the
// current connection. It bumps the generation first so nothing from the old
// connection can act on the client after this returns.
func (m *MetaClient) disconnect(dumpState bool) (state json.RawMessage) {
	m.reconnectGen.Next()
	m.e2eeReconnectGen.Next()
	m.permanentErrored.Store(false)
	if stopConnectAttempt := m.stopConnectAttempt.Swap(nil); stopConnectAttempt != nil {
		(*stopConnectAttempt)()
	}
	if cli := m.Client; cli != nil {
		cli.SetEventHandler(nil)
		cli.Disconnect()
		if dumpState && m.Main.Config.CacheConnectionState {
			var err error
			state, err = cli.DumpState()
			if err != nil {
				m.UserLogin.Log.Err(err).Msg("Failed to dump state")
			}
		}
		m.Client = nil
	}
	if ecli := m.E2EEClient; ecli != nil {
		ecli.Disconnect()
		m.E2EEClient = nil
	}
	if stopTableLoop := m.stopHandlingTables.Swap(nil); stopTableLoop != nil {
		(*stopTableLoop)()
	}
	if stopPeriodicReconnect := m.stopPeriodicReconnect.Swap(nil); stopPeriodicReconnect != nil {
		(*stopPeriodicReconnect)()
	}
	if stopE2EEReconnect := m.stopE2EEReconnect.Swap(nil); stopE2EEReconnect != nil {
		(*stopE2EEReconnect)()
	}
	m.e2eeReconnectAttempts.Store(0)
	m.e2eeLogoutRetried.Store(false)
	m.firstE2EEConnectDone = false
	return
}

func (m *MetaClient) IsLoggedIn() bool {
	return m.LoginMeta.Cookies != nil && !m.permanentErrored.Load()
}

func (m *MetaClient) IsThisUser(ctx context.Context, userID networkid.UserID) bool {
	return networkid.UserLoginID(userID) == m.UserLogin.ID
}

func (m *MetaClient) LogoutRemote(ctx context.Context) {
	cli := m.Client
	if cli == nil && m.LoginMeta.Platform != types.Instagram {
		m.ensureMessagixClient()
		if cli = m.Client; !cli.GetHTTP().UpdateProxy(ctx, "logout") {
			cli = nil
		}
	}
	if ecli := m.E2EEClient; ecli != nil && ecli.IsConnected() {
		ecli.RemoveEventHandlers()
		if err := ecli.Logout(ctx); err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to remove encrypted chat device")
		}
	}
	m.disconnect(false)
	if cli != nil {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		switch {
		case m.LoginMeta.NativeSession != nil:
			if token := m.LoginMeta.NativePushToken; token != "" {
				if err := cli.Facebook.UnregisterNativePushNotifications(ctx, m.LoginMeta.NativeSession, token); err != nil {
					zerolog.Ctx(ctx).Err(err).Msg("Failed to unregister native push")
				}
			}
			if err := cli.MessengerLite.Logout(ctx); err != nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to log out of Messenger app session")
			}
		case m.LoginMeta.Platform == types.Messenger:
			if err := cli.Facebook.Logout(ctx); err != nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to log out of Messenger web session")
			}
		}
	}
	if dev := m.WADevice; dev != nil {
		err := dev.Delete(ctx)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to delete device from store")
		}
	}
	m.resetWADevice()
	m.connState.Clear()
	m.LoginMeta.Cookies = nil
	m.lastFullReconnect = time.Time{}
}

func (m *MetaClient) canReconnect() bool {
	return time.Since(m.lastFullReconnect) > time.Duration(m.Main.Config.MinFullReconnectIntervalSeconds)*time.Second && m.LoginMeta.Cookies != nil
}

//lint:ignore U1000 pending re-reversing of disconnect codes
func (m *MetaClient) canReconnectError24() bool {
	if !m.canReconnect() && time.Since(m.lastError24Reconnect) < 10*time.Minute {
		return false
	}
	m.lastError24Reconnect = time.Now()
	return true
}

func (m *MetaClient) reconnectAfterNetworkReset() {
	if !m.reconnectGate.TryStart() {
		return
	}
	defer m.reconnectGate.Finish()
	m.UserLogin.BridgeState.StopUnknownErrorReconnect()
	m.Disconnect()
	m.Connect(m.UserLogin.Log.WithContext(m.Main.Bridge.BackgroundCtx))
}

// FullReconnect performs a single reconnect hand-off. Concurrent or repeated
// callers return immediately; only one reconnect is ever in flight per login.
func (m *MetaClient) FullReconnect() {
	// Take the gate before touching any connection fields so losing callers don't
	// read (or race with) state that the winning reconnect is tearing down.
	if !m.reconnectGate.TryStart() {
		m.UserLogin.Log.Debug().Msg("Not doing full reconnect as another reconnect is in progress")
		return
	}
	defer m.reconnectGate.Finish()
	if m.LoginMeta.Cookies == nil || m.Client == nil {
		return
	}
	ctx := m.UserLogin.Log.WithContext(m.backgroundContext())
	m.connectWaiter.Clear()
	m.e2eeConnectWaiter.Clear()
	runner := m.reconnectRunner(ctx)
	if m.reconnectTestHook != nil {
		// Tests keep the real hand-off (cancellation, clearing, cache deletion) but
		// replace the network connect so no client or bridge is needed.
		runner.connect = func(context.Context) { m.reconnectTestHook() }
	}
	runner.run(ctx)
	m.lastFullReconnect = time.Now()
}

// reconnectRunner builds the serialised reconnect hand-off for this login. All
// of its steps go through the client's own cancel/clear/store hooks so tests can
// observe the ordering and substitute the connect step.
func (m *MetaClient) backgroundContext() context.Context {
	if m.Main != nil && m.Main.Bridge != nil && m.Main.Bridge.BackgroundCtx != nil {
		return m.Main.Bridge.BackgroundCtx
	}
	return context.Background()
}

func (m *MetaClient) reconnectRunner(ctx context.Context) *reconnectRunner {
	return &reconnectRunner{
		gate: &m.reconnectGate,
		log:  m.UserLogin.Log,
		prepare: reconnectPreparation{
			cancelConnectAttempt: func() {
				if stop := m.stopConnectAttempt.Swap(nil); stop != nil {
					(*stop)()
				}
			},
			cancelPeriodicReconnect: func() {
				if stop := m.stopPeriodicReconnect.Swap(nil); stop != nil {
					(*stop)()
				}
			},
			cancelE2EEReconnect: func() {
				if stop := m.stopE2EEReconnect.Swap(nil); stop != nil {
					(*stop)()
				}
			},
			clearConnectionState: func() {
				m.disconnect(false)
				m.clearTableState()
				m.connState.Clear()
			},
			clearCachedState: func() error {
				if store := m.reconnectStateStore(); store != nil {
					return store.DeleteReconnectionState(ctx, m.UserLogin.ID)
				}
				return nil
			},
		},
		afterPrepare: func() {
			m.connState.SetMeta(status.BridgeState{StateEvent: status.StateConnecting})
			m.connState.SetWA(status.BridgeState{StateEvent: status.StateConnecting})
		},
		connect: func(ctx context.Context) {
			m.connectLock.Lock()
			defer m.connectLock.Unlock()
			m.connect(ctx)
		},
	}
}

// clearTableState drops any table work that belongs to the connection being
// replaced, so the next connection starts with an empty queue and doesn't inherit
// the old connection's unprocessed history.
func (m *MetaClient) clearTableState() {
	m.initialTable.Store(nil)
	m.initialTableHandled.Store(false)
	m.parsedTablesLock.Lock()
	m.parsedTables = nil
	m.parsedTablesLock.Unlock()
	m.unhandledTables.Store(0)
}

func (m *MetaClient) resetWADevice() {
	m.WADevice = nil
	m.LoginMeta.WADeviceID = 0
}

func (m *MetaClient) FillBridgeState(state status.BridgeState) status.BridgeState {
	// The Meta bridge internally has two states - one for connection to meta and one for whatsapp;
	// as such we need to merge the two states when sending updates and pick the "worst case".
	// A whatsapp failure only affects encrypted chats, so it's reported on top of a connected meta state
	// instead of making the whole login look broken, and it can never invalidate the login.
	state = m.connState.Fill(state)

	if state.Info == nil {
		state.Info = make(map[string]any)
	}
	if _, ok := state.Info["mode"]; !ok {
		state.Info["mode"] = m.LoginMeta.Platform.String()
	}
	if m.LoginMeta.LoginUA != "" {
		if _, ok := state.Info["login_user_agent"]; !ok {
			state.Info["login_user_agent"] = m.LoginMeta.LoginUA
		}
	}
	return state
}

func cloneStateInfo(state status.BridgeState) status.BridgeState {
	state.Info = copyStateInfo(state.Info)
	return state
}

// emitMetaState records a main-connection state and sends the merged result. A
// state produced by an connect attempt that has since been replaced is dropped.
func (m *MetaClient) emitMetaState(gen uint64, state status.BridgeState) {
	if !m.reconnectGen.IsCurrent(gen) {
		m.UserLogin.Log.Debug().
			Str("state_event", string(state.StateEvent)).
			Msg("Dropping stale meta state from a previous connection attempt")
		return
	}
	m.connState.SetMeta(cloneStateInfo(state))
}

// emitWAState records an encrypted-connection state and sends the merged result.
// It is dropped if it belongs to a superseded encrypted connection generation.
func (m *MetaClient) emitWAState(gen uint64, state status.BridgeState) {
	if !m.e2eeReconnectGen.IsCurrent(gen) {
		m.UserLogin.Log.Debug().
			Str("state_event", string(state.StateEvent)).
			Msg("Dropping stale e2ee state from a previous connection attempt")
		return
	}
	m.connState.SetWA(cloneStateInfo(state))
}

func (m *MetaClient) sendBridgeState(state status.BridgeState) {
	m.UserLogin.BridgeState.Send(cloneStateInfo(state))
}

func (m *MetaClient) updateWAPresence(ctx context.Context, presence waTypes.Presence) error {
	err := m.E2EEClient.SendPresence(ctx, presence)
	if err == nil {
		m.waLastPresence = presence
	}
	return err
}
