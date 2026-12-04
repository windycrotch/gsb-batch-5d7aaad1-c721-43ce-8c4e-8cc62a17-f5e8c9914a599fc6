package control

import (
	"context"
	"errors"
	"sync"

	"github.com/Glimesh/waveguide/pkg/keyframer"
	"github.com/Glimesh/waveguide/pkg/types"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v3"
	"github.com/sirupsen/logrus"
)

type StreamTrack struct {
	Type  webrtc.RTPCodecType
	Codec string
	Track webrtc.TrackLocal
}

// streamState describes where a stream is in its lifecycle.
//
// A stream is either running (registered locally and considered in-play),
// stopping (a stop attempt is in flight and concurrent callers must wait for
// its outcome), or stopped (remote teardown completed and the stream was
// removed from local state).
type streamState int

const (
	streamStateRunning streamState = iota
	streamStateStopping
	streamStateStopped
)

// stopAttempt carries the result of one stop attempt so every caller waiting on
// that attempt observes the same outcome, even if a later retry starts a new
// attempt.
type stopAttempt struct {
	done chan struct{}
	err  error
}

type Stream struct {
	log logrus.FieldLogger

	// mu guards lifecycle state and all metadata that is read by the heartbeat
	// goroutine and written by the ingest goroutines.
	mu    sync.Mutex
	state streamState
	// attempt is the in-flight stop attempt, if any.
	attempt *stopAttempt

	// Startup coordination. startFinished is set and startDone closed once
	// StartStream has brought the stream up or aborted it; a stop request that
	// arrives during startup waits on startDone, so the stream can never be
	// removed locally while it is still being started remotely.
	startFinished bool
	startDone     chan struct{}

	// serviceEnded and orchestratorStarted/orchestratorStopped make remote
	// teardown idempotent across retries: a failed orchestrator stop can be
	// retried without ending the service-side stream twice.
	serviceEnded        bool
	orchestratorStarted bool
	orchestratorStopped bool

	// Heartbeat lifecycle. heartbeatStop is closed to ask the goroutine to exit;
	// heartbeatDone is closed by the goroutine once it has exited.
	heartbeatStarted  bool
	heartbeatSignaled bool
	heartbeatStop     chan struct{}
	heartbeatDone     chan struct{}
	heartbeatDoneOnce sync.Once

	cancelFunc context.CancelFunc

	// authenticated is set after the stream has successfully authed with a remote service
	authenticated bool

	whepURI string

	saveVideo   bool
	videoWriter FileWriter

	// mediaStarted is set after media bytes have come in from the client
	mediaStarted bool
	hasSomeAudio bool
	hasSomeVideo bool

	kf            *keyframer.Keyframer
	rtpIngest     chan *rtp.Packet
	lastThumbnail chan []byte
	// channel used to signal thumbnailer to stop
	stopThumbnailer   chan struct{}
	requestThumbnail  chan struct{}
	thumbnailReceiver chan *rtp.Packet

	videoWriterChan chan *rtp.Packet

	ChannelID types.ChannelID
	StreamID  types.StreamID
	StreamKey types.StreamKey

	tracks []StreamTrack

	// Raw Metadata
	startTime           int64
	lastTime            int64 // Last time the metadata collector ran
	audioBps            int
	videoBps            int
	totalAudioPackets   int
	totalVideoPackets   int
	lastAudioPackets    int
	lastVideoPackets    int
	clientVendorName    string
	clientVendorVersion string
	videoCodec          string
	audioCodec          string
	videoHeight         int
	videoWidth          int
}

func (s *Stream) AddTrack(track webrtc.TrackLocal, codec string) error {
	if track.Kind() != webrtc.RTPCodecTypeAudio && track.Kind() != webrtc.RTPCodecTypeVideo {
		return errors.New("unexpected track kind")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// TODO: Needs better support for tracks with different codecs
	if track.Kind() == webrtc.RTPCodecTypeAudio {
		s.hasSomeAudio = true
		s.audioCodec = codec
	} else {
		s.hasSomeVideo = true
		s.videoCodec = codec
	}

	s.tracks = append(s.tracks, StreamTrack{
		Type:  track.Kind(),
		Track: track,
		Codec: codec,
	})

	return nil
}

func (s *Stream) ReportMetadata(metadatas ...Metadata) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, metadata := range metadatas {
		metadata(s)
	}

	return nil
}

// Tracks returns a copy of the stream's tracks.
func (s *Stream) Tracks() []StreamTrack {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]StreamTrack(nil), s.tracks...)
}

// Stopped reports whether the stream has completed its stop flow and been
// removed from local state. A stream whose stop is in flight, or whose remote
// teardown failed and is awaiting a retry, is not stopped: it is still
// registered locally.
func (s *Stream) Stopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.state == streamStateStopped
}

// heartbeatShouldExit reports whether the heartbeat goroutine should stop:
// a stop was signaled, or the stream is no longer running.
func (s *Stream) heartbeatShouldExit() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.heartbeatSignaled || s.state != streamStateRunning
}

// signalHeartbeatStop asks the heartbeat goroutine to exit and waits until it
// has actually returned. It is idempotent: repeated or concurrent calls are
// safe, and only the first call sends the termination signal.
//
// It must not be called from the heartbeat goroutine itself, which would wait
// on its own exit.
func (s *Stream) signalHeartbeatStop() {
	s.mu.Lock()
	started := s.heartbeatStarted
	if started && !s.heartbeatSignaled {
		s.heartbeatSignaled = true
		close(s.heartbeatStop)
	}
	done := s.heartbeatDone
	s.mu.Unlock()

	if started {
		<-done
	}
}

// startHeartbeat marks the heartbeat as running and launches it. It refuses to
// start if the stream is already stopping or stopped.
func (s *Stream) startHeartbeat(run func()) {
	s.mu.Lock()
	if s.heartbeatStarted || s.state != streamStateRunning {
		s.mu.Unlock()
		return
	}
	s.heartbeatStarted = true
	s.mu.Unlock()

	go run()
}

// finishHeartbeat is deferred by the heartbeat goroutine to release waiters.
func (s *Stream) finishHeartbeat() {
	s.heartbeatDoneOnce.Do(func() {
		close(s.heartbeatDone)
	})
}

// finishStart closes startDone exactly once and records that startup is over.
// Callers must hold no lock.
func (s *Stream) finishStart() {
	s.mu.Lock()
	if !s.startFinished {
		s.startFinished = true
		close(s.startDone)
	}
	s.mu.Unlock()
}

// id returns the service-side stream ID. It is zero until the service has
// accepted the start.
func (s *Stream) id() types.StreamID {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.StreamID
}

// writer returns the stream's media file writer, which is installed by Ingest.
func (s *Stream) writer() FileWriter {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.videoWriter == nil {
		return &noopFileWriter{}
	}
	return s.videoWriter
}

func (s *Stream) metadataSnapshot() types.StreamMetadata {
	s.mu.Lock()
	defer s.mu.Unlock()

	return types.StreamMetadata{
		AudioCodec:        s.audioCodec,
		IngestViewers:     0,
		LostPackets:       0, // Don't exist
		NackPackets:       0, // Don't exist
		RecvPackets:       s.totalAudioPackets + s.totalVideoPackets,
		SourceBitrate:     0, // Likely just need to calculate the bytes between two 5s snapshots?
		SourcePing:        0, // Not accessible unless we ping them manually
		StreamTimeSeconds: int(s.lastTime - s.startTime),
		VendorName:        s.clientVendorName,
		VendorVersion:     s.clientVendorVersion,
		VideoCodec:        s.videoCodec,
		VideoHeight:       s.videoHeight,
		VideoWidth:        s.videoWidth,
	}
}
