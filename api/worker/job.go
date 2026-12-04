package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"strconv"
	"time"

	"github.com/alfg/openencoder/api/config"
	"github.com/alfg/openencoder/api/data"
	"github.com/alfg/openencoder/api/encoder"
	"github.com/alfg/openencoder/api/helpers"
	"github.com/alfg/openencoder/api/jobflow"
	"github.com/alfg/openencoder/api/net"
	"github.com/alfg/openencoder/api/notify"
	"github.com/alfg/openencoder/api/types"
)

// EncoderRunner is the encoder surface the encode stage depends on.
// *encoder.FFmpeg satisfies it; tests supply a controllable double while
// still entering through the real (*Context).SendJob worker entry.
type EncoderRunner interface {
	Run(input, output, options string) error
	Cancel()
	ProgressSnapshot() (frame int, fps float64, speed string)
}

// Pipeline seams. Production wiring points at the real implementations;
// tests replace these variables to exercise the real worker entry and the
// shared fenced transitions without running ffmpeg/network.
var (
	stageGeneratePresignedURL = generatePresignedURL
	stageDownload             = download
	stageProbe                = probe
	stageEncode               = encode
	stageUpload               = upload
	stageCleanup              = cleanup
	stageCompleted            = completed
	stageSendAlert            = sendAlert

	newEncoder = func() EncoderRunner { return &encoder.FFmpeg{} }

	// progressTickInterval is how often the progress tracker samples the
	// encoder and enforces the cancel/generation fence. Production uses
	// ProgressInterval (5s); tests shorten it for deterministic timing.
	progressTickInterval = ProgressInterval
)

func generatePresignedURL(exec *jobflow.Execution, job types.Job) (string, error) {
	log.Info("generating a presigned URL")

	// The fenced transition is the first state write of the execution; if
	// the job was cancelled or superseded before this stage, it rejects and
	// the pipeline aborts without touching external systems.
	if err := exec.Transition(types.JobDownloading); err != nil {
		return "", err
	}

	str, err := net.GetPresignedURL(job)
	if err != nil {
		log.Error(err)
		return str, err
	}
	return str, nil
}

func download(exec *jobflow.Execution, job types.Job, storageDriver string) error {
	log.Info("running download task for: ", storageDriver)

	if err := exec.Transition(types.JobDownloading); err != nil {
		return err
	}

	// Get job data (the encode id is carried by the execution snapshot).
	if err := net.Download(job); err != nil {
		log.Error(err)
		return err
	}

	// Set progress to 100 through the generation fence so a restarted
	// attempt's reset row cannot be touched by this old execution.
	if applied, err := exec.WriteTransferProgress(100); err != nil {
		log.Error(err)
		return err
	} else if !applied {
		return jobflow.ErrExecutionSuperseded
	}
	return nil
}

func probe(exec *jobflow.Execution, job types.Job) (*encoder.FFProbeResponse, error) {
	log.Info("running probe task")

	if err := exec.Transition(types.JobProbing); err != nil {
		return nil, err
	}

	// Run FFProbe.
	f := encoder.FFProbe{}
	probeData := f.Run(job.Source)

	// Add probe data to DB.
	b, err := json.Marshal(probeData)
	if err != nil {
		log.Error(err)
	}
	if err := data.New().Jobs.UpdateEncodeProbeByID(exec.Record().EncodeID, string(b)); err != nil {
		return nil, err
	}

	return probeData, nil
}

func encode(exec *jobflow.Execution, job types.Job, probeData *encoder.FFProbeResponse) error {
	log.Info("running encode task")

	if err := exec.Transition(types.JobEncoding); err != nil {
		return err
	}

	db := data.New()
	p, err := db.Presets.GetPresetByName(job.Preset)
	if err != nil {
		return err
	}
	dest := path.Dir(job.LocalSource) + "/dst/" + p.Output

	// Update encode options in DB.
	if err := db.Jobs.UpdateEncodeOptionsByID(exec.Record().EncodeID, p.Data); err != nil {
		return err
	}

	// Run FFmpeg through the injectable factory.
	runner := newEncoder()

	// Per-execution tracker lifecycle: no package-global channel, so
	// concurrent jobs and superseded attempts can never cross-wire.
	stopTracker := make(chan struct{})
	trackerDone := make(chan struct{})
	go func() {
		runProgressTracker(exec, probeData, runner, stopTracker)
		close(trackerDone)
	}()

	runErr := runner.Run(job.Source, dest, p.Data)

	// Stop sampling and wait for the tracker's in-flight fenced write to
	// finish before the pipeline moves to its next state.
	close(stopTracker)
	<-trackerDone

	if runErr != nil {
		if errors.Is(runErr, encoder.ErrCancelled) {
			return jobflow.ErrExecutionCancelled
		}
		return runErr
	}
	return nil
}

func upload(exec *jobflow.Execution, job types.Job) error {
	log.Info("running upload task")

	if err := exec.Transition(types.JobUploading); err != nil {
		return err
	}

	if err := net.Upload(job); err != nil {
		log.Error(err)
		return err
	}

	// Set progress to 100 through the fence.
	if applied, err := exec.WriteTransferProgress(100); err != nil {
		log.Error(err)
		return err
	} else if !applied {
		return jobflow.ErrExecutionSuperseded
	}
	return nil
}

func cleanup(job types.Job) error {
	log.Info("running cleanup task")

	tmpPath := helpers.GetTmpPath(config.Get().WorkDirectory, job.GUID)
	err := os.RemoveAll(tmpPath)
	if err != nil {
		return err
	}
	return nil
}

func completed(_ types.Job) error {
	log.Info("job completed")
	// The authoritative completed status write is the fenced transition
	// performed by runEncodeJob before this seam is invoked.
	return nil
}

func sendAlert(job types.Job) error {
	log.Info("sending alert")

	db := data.New()
	webhook, err := db.Settings.GetSetting(types.SlackWebhook)
	if err != nil {
		return err
	}

	// Only send Slack alert if configured.
	if webhook.Value != "" {
		message := fmt.Sprintf(AlertMessageFormat, job.GUID, job.Preset, job.Source, job.Destination)
		if err := notify.SendSlackMessage(webhook.Value, message); err != nil {
			return err
		}
	}
	return nil
}

// runEncodeJob runs the full download -> probe -> encode -> upload ->
// cleanup -> complete pipeline for one queue delivery. The execution guard
// enforces the shared state rules and generation fencing on every
// status/progress write.
func runEncodeJob(job types.Job, generation int64, registry *jobflow.Registry) {
	db := data.New()

	// The guard applies the same rules as the HTTP API at the real worker
	// entry: cancelled/terminal jobs and stale generations are acked
	// without starting the pipeline or writing anything.
	exec, err := jobflow.StartExecution(db.Jobs, job.GUID, generation, registry)
	if err != nil {
		log.Error(err)
		return
	}
	if exec == nil {
		log.Infof("worker: skipping delivery for guid=%s (stale generation or terminal/cancelled state)", job.GUID)
		return
	}
	defer exec.Finish()

	// Set local src path.
	job.LocalSource = helpers.CreateLocalSourcePath(
		config.Get().WorkDirectory, job.Source, job.GUID)
	job.Generation = exec.Generation()

	storageDriver, err := db.Settings.GetSetting(types.StorageDriver)
	if err != nil {
		log.Error(err)
		return
	}

	// If STREAMING setting is enabled, get a presigned URL and update the
	// job.Source.
	s3Streaming, err := db.Settings.GetSetting(types.S3Streaming)
	if err != nil {
		log.Error(err)
		return
	}

	if s3Streaming.Value == "enabled" && storageDriver.Value == "s3" {
		// 1a. Get presigned URL.
		presigned, err := stageGeneratePresignedURL(exec, job)
		if err != nil {
			log.Error(err)
			abortExecution(exec)
			return
		}

		// Update source with presigned URL.
		job.Source = presigned
	} else {
		// 1b. Download.
		err := stageDownload(exec, job, storageDriver.Value)
		if err != nil {
			log.Error(err)
			abortExecution(exec)
			return
		}

		job.Source = job.LocalSource
	}

	// 2. Probe data.
	probeData, err := stageProbe(exec, job)
	if err != nil {
		log.Error(err)
		abortExecution(exec)
		return
	}

	// 3. Encode.
	err = stageEncode(exec, job, probeData)
	if err != nil {
		log.Error(err)
		if cleanupErr := stageCleanup(job); cleanupErr != nil {
			log.Error("cleanup err", cleanupErr)
		}

		switch {
		case errors.Is(err, jobflow.ErrExecutionCancelled):
			// Cancellation was observed through the fence/cooperative
			// stop. The cancel request has already committed
			// status=cancelled for this generation; this guarded write is
			// a no-op when that is so and can only apply if the status was
			// still live (defensive).
			_ = exec.TryTransition(types.JobCancelled)
			return
		case errors.Is(err, jobflow.ErrExecutionSuperseded):
			// A restart bumped the generation or a cancel flipped the row
			// out of the live set. This old execution must not write any
			// terminal state or progress.
			log.Infof("worker: execution guid=%s stopped after losing the state fence", job.GUID)
			return
		default:
			abortExecution(exec)
			return
		}
	}

	// 4. Upload.
	err = stageUpload(exec, job)
	if err != nil {
		log.Error(err)
		abortExecution(exec)
		return
	}

	// 5. Cleanup.
	err = stageCleanup(job)
	if err != nil {
		log.Error(err)
		abortExecution(exec)
		return
	}

	// 6. Done — the fenced transition is the authoritative completion
	// write; if it does not apply the execution was superseded.
	if err := exec.Transition(types.JobCompleted); err != nil {
		log.Warnf("worker: refusing to mark guid=%s completed: %v", job.GUID, err)
		return
	}
	if err := stageCompleted(job); err != nil {
		log.Error(err)
	}

	// 7. Alert.
	if err := stageSendAlert(job); err != nil {
		log.Error(err)
	}
}

// abortExecution records error only while this generation still owns a live
// job. When the fence rejects the write the execution was cancelled or
// superseded and must leave the row untouched.
func abortExecution(exec *jobflow.Execution) {
	if err := exec.Transition(types.JobError); err != nil {
		log.Warnf("worker: not writing error for guid=%s: %v", exec.GUID(), err)
	}
}

// runProgressTracker samples the encoder on a ticker and persists fenced
// progress. It exits when stopCh closes (encode finished), when the
// execution's local stop signal fires (in-process cancel/restart), or when
// the database fence says the generation no longer owns a live job.
func runProgressTracker(exec *jobflow.Execution, p *encoder.FFProbeResponse, runner EncoderRunner, stopCh <-chan struct{}) {
	ticker := time.NewTicker(progressTickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-exec.StopChan():
			log.Infof("progress: local stop signal for %s; cancelling encoder", exec.GUID())
			runner.Cancel()
			return
		case <-ticker.C:
			currentFrame, fps, speed := runner.ProgressSnapshot()

			// Check the shared fence on every tick, regardless of whether
			// total frames are known, so cancellation is observed for every
			// job type.
			alive, err := exec.Alive()
			if err != nil {
				log.Error(err)
				return
			}
			if !alive {
				log.Infof("progress: execution %s lost the state fence; cancelling encoder", exec.GUID())
				runner.Cancel()
				return
			}

			var totalFrames int
			if p != nil && len(p.Streams) > 0 {
				totalFrames, _ = strconv.Atoi(p.Streams[0].NbFrames)
			}

			// Only track progress if we know the total frames.
			if totalFrames != 0 {
				pct := (float64(currentFrame) / float64(totalFrames)) * 100
				pct = math.Round(pct*100) / 100
				log.Infof("progress: %d / %d - %0.2f%%", currentFrame, totalFrames, pct)

				applied, err := exec.WriteProgress(pct, speed, fps)
				if err != nil {
					log.Error(err)
					return
				}
				if !applied {
					// Cancel/restart raced the write: the conditional UPDATE
					// rejected this generation. Stop the encoder and let the
					// pipeline unwind without further writes.
					log.Infof("progress: fenced write rejected for %s; cancelling encoder", exec.GUID())
					runner.Cancel()
					return
				}
			}
		}
	}
}
