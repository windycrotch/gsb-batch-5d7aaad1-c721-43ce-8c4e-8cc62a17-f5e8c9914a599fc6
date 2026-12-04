package control

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Glimesh/waveguide/pkg/orchestrator"
	"github.com/Glimesh/waveguide/pkg/service"
	"github.com/Glimesh/waveguide/pkg/types"

	"github.com/sirupsen/logrus"
)

var _ service.Service = (*fakeService)(nil)
var _ orchestrator.Orchestrator = (*fakeOrchestrator)(nil)

// fakeService is a deterministic, in-memory service used by lifecycle tests.
type fakeService struct {
	mu sync.Mutex

	nextStreamID types.StreamID

	startCalls      []types.ChannelID
	endCalls        []types.StreamID
	metadataUpdates []types.StreamID
	previewImages   []types.StreamID

	startErr error
	endErr   error

	// startGate holds StartStream so a stop can race an in-flight start.
	startGate *gate
	// endGate holds EndStream so a concurrent stop can be observed.
	endGate *gate
}

func newFakeService() *fakeService {
	return &fakeService{nextStreamID: 100}
}

func (s *fakeService) SetLogger(logrus.FieldLogger)               {}
func (s *fakeService) Name() string                               { return "fake service" }
func (s *fakeService) Connect() error                             { return nil }
func (s *fakeService) GetHmacKey(types.ChannelID) ([]byte, error) { return []byte("key"), nil }

func (s *fakeService) StartStream(channelID types.ChannelID) (types.StreamID, error) {
	s.mu.Lock()
	gate := s.startGate
	startErr := s.startErr
	s.mu.Unlock()

	if gate != nil {
		gate.wait()
	}
	if startErr != nil {
		return 0, startErr
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	id := s.nextStreamID
	s.nextStreamID++
	s.startCalls = append(s.startCalls, channelID)
	return id, nil
}

func (s *fakeService) EndStream(streamID types.StreamID) error {
	s.mu.Lock()
	gate := s.endGate
	s.mu.Unlock()

	if gate != nil {
		gate.wait()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.endCalls = append(s.endCalls, streamID)
	return s.endErr
}

func (s *fakeService) UpdateStreamMetadata(streamID types.StreamID, metadata types.StreamMetadata) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.metadataUpdates = append(s.metadataUpdates, streamID)
	return nil
}

func (s *fakeService) SendJpegPreviewImage(streamID types.StreamID, img []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.previewImages = append(s.previewImages, streamID)
	return nil
}

func (s *fakeService) startCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.startCalls)
}

func (s *fakeService) endCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.endCalls)
}

func (s *fakeService) metadataCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.metadataUpdates)
}

func (s *fakeService) setEndGate(g *gate) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.endGate = g
}

// fakeOrchestrator is a locally controlled orchestrator stand-in. It records
// notifications and can be told to fail stops, to exercise retry paths.
type fakeOrchestrator struct {
	mu sync.Mutex

	connectCalls   int
	startCalls     []types.ChannelID
	stopCalls      []types.ChannelID
	heartbeatCalls []types.ChannelID

	startErr error
	// stopFailures is the number of upcoming stop calls that fail before
	// successes begin; stopErrAlways fails every call.
	stopFailures  int
	stopErrAlways error

	// stopGate holds StopStream so a concurrent stop can be observed.
	stopGate *gate
}

func newFakeOrchestrator() *fakeOrchestrator {
	return &fakeOrchestrator{}
}

func (o *fakeOrchestrator) Name() string                 { return "fake orchestrator" }
func (o *fakeOrchestrator) Connect() error               { o.connectCalls++; return nil }
func (o *fakeOrchestrator) Close() error                 { return nil }
func (o *fakeOrchestrator) SetLogger(logrus.FieldLogger) {}

func (o *fakeOrchestrator) StartStream(channelID types.ChannelID, streamID types.StreamID) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.startErr != nil {
		return o.startErr
	}
	o.startCalls = append(o.startCalls, channelID)
	return nil
}

func (o *fakeOrchestrator) StopStream(channelID types.ChannelID, streamID types.StreamID) error {
	o.mu.Lock()
	gate := o.stopGate
	o.mu.Unlock()

	if gate != nil {
		gate.wait()
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	o.stopCalls = append(o.stopCalls, channelID)

	if o.stopErrAlways != nil {
		return o.stopErrAlways
	}
	if o.stopFailures > 0 {
		o.stopFailures--
		return errFakeOrchestratorStop
	}
	return nil
}

func (o *fakeOrchestrator) Heartbeat(channelID types.ChannelID) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.heartbeatCalls = append(o.heartbeatCalls, channelID)
	return nil
}

func (o *fakeOrchestrator) startCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()

	return len(o.startCalls)
}

func (o *fakeOrchestrator) stopCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()

	return len(o.stopCalls)
}

func (o *fakeOrchestrator) heartbeatCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()

	return len(o.heartbeatCalls)
}

func (o *fakeOrchestrator) failNextStops(n int) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.stopFailures = n
}

func (o *fakeOrchestrator) setStopGate(g *gate) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.stopGate = g
}

var errFakeOrchestratorStop = errFake("orchestrator stop failed")

type errFake string

func (e errFake) Error() string { return string(e) }

// gate blocks a fake call until release is invoked, and signals entry through
// entered so tests can deterministically wait for the call to begin.
type gate struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGate() *gate {
	return &gate{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (g *gate) wait() {
	g.once.Do(func() { close(g.entered) })
	<-g.release
}

func (g *gate) open() {
	select {
	case <-g.release:
	default:
		close(g.release)
	}
}

// testControl constructs a Control wired to fakes. Ingest is replaced by a
// blocking loop that returns when the stream context ends, so no media
// endpoint is contacted. The returned Control is shut down when the test ends.
func testControl(t *testing.T, svc *fakeService, or *fakeOrchestrator, heartbeat time.Duration) *Control {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	logger := logrus.New()
	logger.SetOutput(testWriter{t})

	ctrl := &Control{
		ctx:          ctx,
		service:      svc,
		orchestrator: or,
		streams:      make(map[types.ChannelID]*Stream),
		httpMux:      http.NewServeMux(),
		log:          logger.WithField("test", t.Name()),
		Hostname:     "test-host",

		heartbeatInterval: heartbeat,
		ingestFunc: func(ctx context.Context, stream *Stream) error {
			<-ctx.Done()
			return nil
		},
	}

	t.Cleanup(func() {
		ctrl.Shutdown()
		cancel()
	})
	return ctrl
}

// testWriter forwards log output to the test log so failures are debuggable.
type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(string(p))
	return len(p), nil
}
