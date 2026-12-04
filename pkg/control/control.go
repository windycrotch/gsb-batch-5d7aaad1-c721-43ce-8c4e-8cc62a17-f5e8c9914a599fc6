package control

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"sync"
	"time"

	"github.com/Glimesh/waveguide/config"
	"github.com/Glimesh/waveguide/pkg/h264"
	"github.com/Glimesh/waveguide/pkg/keyframer"
	"github.com/Glimesh/waveguide/pkg/orchestrator"
	"github.com/Glimesh/waveguide/pkg/service"
	"github.com/Glimesh/waveguide/pkg/types"
	"github.com/pion/rtp"

	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
)

const defaultHeartbeatInterval = 15 * time.Second

type Pipe struct {
	Input        string
	Output       string
	Orchestrator string
}

type Control struct {
	ctx          context.Context
	service      service.Service
	orchestrator orchestrator.Orchestrator

	// streamsMu guards the stream registry. Per-stream lifecycle fields are
	// guarded by Stream.mu.
	streamsMu sync.RWMutex
	streams   map[types.ChannelID]*Stream

	// heartbeatInterval overrides defaultHeartbeatInterval when non-zero.
	// Tests use it to exercise heartbeat shutdown without waiting 15 seconds.
	heartbeatInterval time.Duration

	// ingestFunc overrides Stream.Ingest when non-nil. Tests use it to keep
	// streams up without dialing a real media endpoint.
	ingestFunc func(ctx context.Context, stream *Stream) error

	log     logrus.FieldLogger
	httpMux *http.ServeMux

	Hostname       string
	HTTPServerType string `mapstructure:"http_server_type"`
	HTTPAddress    string `mapstructure:"http_address"`
	HTTPS          bool
	HTTPSHostname  string `mapstructure:"https_hostname"`
	HTTPSCert      string `mapstructure:"https_cert"`
	HTTPSKey       string `mapstructure:"https_key"`

	// Flag to enable saving video stream to file
	// Currently it's global flag toggled from the config file
	SaveVideo bool `mapstructure:"save_video"`
}

func New(
	ctx context.Context,
	cfg config.Config,
	hostname string,
	logger *logrus.Logger,
) (*Control, error) {
	svc := service.New(cfg, logger)
	if err := svc.Connect(); err != nil {
		return nil, fmt.Errorf("service: %w", err)
	}

	or := orchestrator.New(cfg, hostname, logger)
	if err := or.Connect(); err != nil {
		return nil, fmt.Errorf("orchestrator: %w", err)
	}

	httpCfg := cfg.Control

	return &Control{
		ctx:          ctx,
		service:      svc,
		orchestrator: or,

		streams: make(map[types.ChannelID]*Stream),
		httpMux: http.NewServeMux(),
		log: logger.WithFields(logrus.Fields{
			"control": "waveguide",
		}),

		Hostname:       hostname,
		HTTPServerType: httpCfg.HTTPServerType,
		HTTPAddress:    httpCfg.Address,
		HTTPSHostname:  httpCfg.HTTPSHostname,
		HTTPSCert:      httpCfg.HTTPSCert,
		HTTPSKey:       httpCfg.HTTPSKey,

		// this should be controlled at a stream level
		SaveVideo: cfg.Control.SaveVideo,
	}, nil
}

func (ctrl *Control) Context() context.Context {
	return ctrl.ctx
}

func (ctrl *Control) ContextErr() error {
	return ctrl.Context().Err()
}

// Shutdown stops every stream still registered locally. Streams whose stop
// already completed were removed from local state and are not notified again.
// A remote teardown failure leaves the stream registered so the failure is
// visible in the logs; the process is exiting regardless.
func (ctrl *Control) Shutdown() {
	for _, channelID := range ctrl.channelIDs() {
		if err := ctrl.StopStream(channelID); err != nil {
			ctrl.log.WithField("channel_id", channelID).Error(err)
		}
	}
}

func (ctrl *Control) channelIDs() []types.ChannelID {
	ctrl.streamsMu.RLock()
	defer ctrl.streamsMu.RUnlock()

	ids := make([]types.ChannelID, 0, len(ctrl.streams))
	for id := range ctrl.streams {
		ids = append(ids, id)
	}

	return ids
}

func (ctrl *Control) GetTracks(channelID types.ChannelID) ([]StreamTrack, error) {
	stream, err := ctrl.getStream(channelID)
	if err != nil {
		return nil, err
	}

	return stream.Tracks(), nil
}

func (ctrl *Control) GetHmacKey(channelID types.ChannelID) (string, error) {
	actualKey, err := ctrl.service.GetHmacKey(channelID)
	if err != nil {
		return "", err
	}

	return string(actualKey), nil
}

func (ctrl *Control) Authenticate(channelID types.ChannelID, streamKey types.StreamKey) error {
	actualKey, err := ctrl.service.GetHmacKey(channelID)
	if err != nil {
		return err
	}
	if string(streamKey) != string(actualKey) {
		return errors.New("incorrect stream key")
	}

	return nil
}

func (ctrl *Control) StartStream(channelID types.ChannelID) (*Stream, error) {
	ctx, cancel := context.WithCancel(ctrl.Context())

	stream, err := ctrl.newStream(channelID, cancel)
	if err != nil {
		cancel()
		return nil, err
	}

	ctrl.log.Infof("Starting stream for %s", channelID)

	err = ctrl.startStream(ctx, stream)
	// Release any stop request that arrived while the stream was starting.
	stream.finishStart()
	if err != nil {
		return nil, err
	}

	return stream, nil
}

// startStream brings a registered stream up on the service and orchestrator.
// On failure it tears down whatever was already started and removes the local
// registration, so a failed start never leaves a half-registered stream behind.
//
// Concurrent stop requests wait for startFinished (closed by StartStream), so
// they never interleave with this goroutine. That means the stream is still
// running here when the orchestrator accepts the start.
func (ctrl *Control) startStream(ctx context.Context, stream *Stream) error {
	streamID, err := ctrl.service.StartStream(stream.ChannelID)
	if err != nil {
		ctrl.abortStart(stream, false)
		return err
	}

	stream.mu.Lock()
	stream.StreamID = streamID
	stream.mu.Unlock()

	if err := ctrl.orchestrator.StartStream(stream.ChannelID, streamID); err != nil {
		ctrl.log.Error(err)
		// The orchestrator rejected the start, so it has nothing to stop. Only
		// the service-side stream needs ending.
		ctrl.abortStart(stream, true)
		return err
	}

	stream.mu.Lock()
	stream.orchestratorStarted = true
	stream.mu.Unlock()

	stream.startHeartbeat(func() {
		ctrl.setupHeartbeat(stream)
	})

	go func() {
		if err := ctrl.ingest(ctx, stream); err != nil { //nolint not shadowed
			stream.log.Error(err)
			ctrl.StopStream(stream.ChannelID)
		}
	}()

	return nil
}

func (ctrl *Control) ingest(ctx context.Context, stream *Stream) error {
	if ctrl.ingestFunc != nil {
		return ctrl.ingestFunc(ctx, stream)
	}

	return stream.Ingest(ctx)
}

// abortStart undoes a stream whose start failed before it became fully
// running. endService indicates the service-side stream was created and must
// be ended; the orchestrator is never notified here because this path is only
// reached when the orchestrator rejected the start.
func (ctrl *Control) abortStart(stream *Stream, endService bool) {
	stream.mu.Lock()
	streamID := stream.StreamID
	alreadyEnded := stream.serviceEnded
	stream.state = streamStateStopped
	stream.mu.Unlock()

	stream.signalHeartbeatStop()

	if stream.cancelFunc != nil {
		stream.cancelFunc()
	}

	if endService && streamID != 0 && !alreadyEnded {
		if err := ctrl.service.EndStream(streamID); err != nil {
			stream.log.Error(err)
		}
		stream.mu.Lock()
		stream.serviceEnded = true
		stream.mu.Unlock()
	}

	ctrl.removeStream(stream.ChannelID)
}

// StopStream tears down a channel exactly once. Concurrent or repeated calls
// either return immediately (the stream is already stopped) or wait for the
// in-flight attempt and share its outcome, so the service end and orchestrator
// stop notifications are never duplicated for one running stream.
//
// A stop that arrives while the stream is still starting waits for startup to
// finish. If remote teardown fails, the stream remains registered locally so a
// later call can retry; steps that already succeeded are not repeated.
func (ctrl *Control) StopStream(channelID types.ChannelID) error {
	ctrl.log.WithField("channel_id", channelID).Debug("Stop Stream")

	for {
		stream, err := ctrl.getStream(channelID)
		if err != nil {
			if errors.Is(err, errStreamRemoved) {
				// Nothing left to stop. This is the successful outcome of a
				// duplicate/concurrent stop, not an error.
				return nil
			}
			return err
		}

		stream.mu.Lock()

		if !stream.startFinished {
			// Startup is in flight; wait for it so the stream cannot be
			// removed locally while it is still being started remotely.
			startDone := stream.startDone
			stream.mu.Unlock()
			<-startDone
			continue
		}

		switch stream.state {
		case streamStateStopped:
			stream.mu.Unlock()
			return nil
		case streamStateStopping:
			attempt := stream.attempt
			stream.mu.Unlock()
			if attempt != nil {
				<-attempt.done
				return attempt.err
			}
			// A stopping state without an attempt should not happen; loop so
			// the next observation picks up the settled state.
			continue
		}

		attempt := &stopAttempt{done: make(chan struct{})}
		stream.attempt = attempt
		stream.state = streamStateStopping
		stream.mu.Unlock()

		stopErr := ctrl.doStop(stream)

		stream.mu.Lock()
		stream.attempt = nil
		if stopErr != nil {
			// Keep the stream registered (and in-play) so it can be retried.
			stream.state = streamStateRunning
			attempt.err = stopErr
			close(attempt.done)
			stream.mu.Unlock()

			stream.log.Error(stopErr)
			return stopErr
		}

		// Local state is removed only after every remote teardown step has
		// succeeded, so the orchestrator never sees "locally gone, still live".
		// The registry entry is deleted before waiting callers are released, so
		// they cannot observe a half-removed stream.
		stream.state = streamStateStopped
		ctrl.streamsMu.Lock()
		delete(ctrl.streams, channelID)
		ctrl.streamsMu.Unlock()
		attempt.err = nil
		close(attempt.done)
		stream.mu.Unlock()

		stream.log.Debug("stream stopped and removed from local state")

		return nil
	}
}

// doStop performs the remote teardown of a stream that has been marked stopping.
// Each step is recorded on the stream when it succeeds so a retry after a
// partial failure does not repeat notifications that already went out.
func (ctrl *Control) doStop(stream *Stream) error {
	// The heartbeat must be told to stop and must have exited before local
	// state can be removed. Waiting for its exit guarantees it will never send
	// metadata or an orchestrator heartbeat for a stream that no longer exists.
	stream.signalHeartbeatStop()

	if stream.cancelFunc != nil {
		stream.cancelFunc()
	}
	stream.log.Debug("canceled stream ctx")

	stream.mu.Lock()
	serviceEnded := stream.serviceEnded
	orchestratorStarted := stream.orchestratorStarted
	orchestratorStopped := stream.orchestratorStopped
	streamID := stream.StreamID
	stream.mu.Unlock()

	var serviceErr, orchestratorErr error

	if !serviceEnded && streamID != 0 {
		serviceErr = ctrl.service.EndStream(streamID)
		if serviceErr == nil {
			stream.mu.Lock()
			stream.serviceEnded = true
			stream.mu.Unlock()
		}
	}

	if orchestratorStarted && !orchestratorStopped {
		orchestratorErr = ctrl.orchestrator.StopStream(stream.ChannelID, streamID)
		if orchestratorErr == nil {
			stream.mu.Lock()
			stream.orchestratorStopped = true
			stream.mu.Unlock()
		}
	}

	switch {
	case serviceErr != nil && orchestratorErr != nil:
		return fmt.Errorf("service: %v; orchestrator: %w", serviceErr, orchestratorErr)
	case serviceErr != nil:
		return fmt.Errorf("service: %w", serviceErr)
	case orchestratorErr != nil:
		return fmt.Errorf("orchestrator: %w", orchestratorErr)
	}

	return nil
}

var (
	ErrHeartbeatThumbnail             = errors.New("error sending thumbnail")
	ErrHeartbeatSendMetadata          = errors.New("error sending metadata")
	ErrHeartbeatOrchestratorHeartbeat = errors.New("error sending orchestrator heartbeat")
)

func (ctrl *Control) heartbeatPeriod() time.Duration {
	if ctrl.heartbeatInterval > 0 {
		return ctrl.heartbeatInterval
	}
	return defaultHeartbeatInterval
}

func (ctrl *Control) setupHeartbeat(stream *Stream) {
	ticker := time.NewTicker(ctrl.heartbeatPeriod())
	defer ticker.Stop()
	// Always release anyone waiting on heartbeat exit, even on early return.
	defer stream.finishHeartbeat()

	tickFailed := 0

	for {
		select {
		case <-stream.heartbeatStop:
			stream.log.Debug("heartbeat received stop signal")
			return
		case <-ticker.C:
			// Never touch a stream that is stopping or already gone.
			if stream.heartbeatShouldExit() {
				return
			}

			stream.log.Infof("Collecting metadata tickFailed=%d", tickFailed)
			var err error
			hasErrors := false

			err = ctrl.sendThumbnail(stream)
			if err != nil {
				stream.log.Error(errors.Wrap(err, ErrHeartbeatThumbnail.Error()))
				hasErrors = true
			}

			err = ctrl.sendMetadata(stream)
			if err != nil {
				stream.log.Error(errors.Wrap(err, ErrHeartbeatSendMetadata.Error()))
				hasErrors = true
			}

			// Check again before the orchestrator call so a stop that started
			// mid-tick is respected.
			if stream.heartbeatShouldExit() {
				return
			}

			err = ctrl.orchestrator.Heartbeat(stream.ChannelID)
			if err != nil {
				stream.log.Error(errors.Wrap(err, ErrHeartbeatOrchestratorHeartbeat.Error()))
				hasErrors = true
			}

			if hasErrors {
				tickFailed++
			} else if tickFailed > 0 {
				tickFailed--
			}

			// Look for 3 consecutive failures
			if tickFailed >= 5 {
				stream.log.Warn("Stopping stream due to excessive heartbeat errors")
				// Stop from a separate goroutine: this goroutine must be able to
				// return so the stop flow waiting on its exit can proceed.
				go ctrl.StopStream(stream.ChannelID)
				return
			}
		}
	}
}

func (ctrl *Control) sendMetadata(stream *Stream) error {
	stream.mu.Lock()
	stream.lastTime = time.Now().Unix()
	stream.mu.Unlock()

	metadata := stream.metadataSnapshot()
	metadata.IngestServer = ctrl.Hostname

	return ctrl.service.UpdateStreamMetadata(stream.id(), metadata)
}

func (ctrl *Control) sendThumbnail(stream *Stream) (err error) {
	// signal the stream thumnailer to get me some thumbnails
	select {
	case stream.requestThumbnail <- struct{}{}:
	default:
	}

	ctrl.log.Debug("thumbnail requested")

	var data []byte
	// Since stream.lastThumbnail is a buffered chan, let's read all values to get the newest
	for len(stream.lastThumbnail) > 0 {
		data = <-stream.lastThumbnail
	}

	if len(data) == 0 {
		return nil
	}

	var img image.Image
	h264dec, err := h264.NewH264Decoder()
	if err != nil {
		return err
	}
	defer h264dec.Close()
	img, err = h264dec.Decode(data)
	if err != nil {
		return err
	}
	if img == nil {
		ctrl.log.WithField("channel_id", stream.ChannelID).Debug("img is nil")
		return nil
	}

	buff := new(bytes.Buffer)
	err = jpeg.Encode(buff, img, &jpeg.Options{
		Quality: 75,
	})
	if err != nil {
		return err
	}

	err = ctrl.service.SendJpegPreviewImage(stream.id(), buff.Bytes())
	if err != nil {
		return err
	}

	ctrl.log.WithField("channel_id", stream.ChannelID).Debug("Got screenshot!")

	// Also update our metadata
	stream.mu.Lock()
	stream.videoWidth = img.Bounds().Dx()
	stream.videoHeight = img.Bounds().Dy()
	stream.mu.Unlock()

	return nil
}

func (ctrl *Control) newStream(channelID types.ChannelID, cancelFunc context.CancelFunc) (*Stream, error) {
	stream := &Stream{ //nolint exhaustive struct
		ChannelID: channelID,

		log:           ctrl.log.WithField("channel_id", channelID),
		whepURI:       ctrl.HTTPServerURL() + "/whep/endpoint/" + channelID.String(),
		authenticated: true,

		cancelFunc:        cancelFunc,
		kf:                keyframer.New(),
		rtpIngest:         make(chan *rtp.Packet),
		stopThumbnailer:   make(chan struct{}, 1),
		thumbnailReceiver: make(chan *rtp.Packet, 50),
		requestThumbnail:  make(chan struct{}, 1),

		heartbeatStop: make(chan struct{}),
		heartbeatDone: make(chan struct{}),
		startDone:     make(chan struct{}),

		lastThumbnail: make(chan []byte, 1),

		startTime: time.Now().Unix(),
	}

	// TODO: this shouldn't be a global flag
	// but rather configured on per stream basis
	if ctrl.SaveVideo {
		stream.saveVideo = true
		stream.videoWriterChan = make(chan *rtp.Packet, 100) // not sure what the buffer size here should be
	}

	ctrl.streamsMu.Lock()
	defer ctrl.streamsMu.Unlock()

	if _, exists := ctrl.streams[channelID]; exists {
		return nil, errors.New("stream already exists in stream manager state")
	}
	ctrl.streams[channelID] = stream

	return stream, nil
}

func (ctrl *Control) removeStream(id types.ChannelID) {
	ctrl.streamsMu.Lock()
	defer ctrl.streamsMu.Unlock()

	delete(ctrl.streams, id)
}

var errStreamRemoved = errors.New("stream does not exist in state")

func (ctrl *Control) getStream(id types.ChannelID) (*Stream, error) {
	ctrl.streamsMu.RLock()
	defer ctrl.streamsMu.RUnlock()

	stream, exists := ctrl.streams[id]
	if !exists {
		return nil, errStreamRemoved
	}
	return stream, nil
}
