package worker

import (
	"fmt"
	"os"
	"os/signal"

	"github.com/alfg/openencoder/api/config"
	"github.com/alfg/openencoder/api/jobflow"
	"github.com/alfg/openencoder/api/logging"
	"github.com/alfg/openencoder/api/types"
	"github.com/gocraft/work"
	"github.com/gomodule/redigo/redis"
)

var log = logging.Log

// workerRegistry tracks executions in this process. Production shares
// jobflow.DefaultRegistry with the API wiring (the server handlers build
// their service against it); tests install a dedicated registry to make
// restart drain ordering deterministic.
var workerRegistry = jobflow.DefaultRegistry

// Context defines the job context to be passed to the worker.
type Context struct {
	GUID        string
	Preset      string
	Source      string
	Destination string
}

// Log worker middleware for logging job.
func (c *Context) Log(job *work.Job, next work.NextMiddlewareFunc) error {
	log.Infof("worker: starting job %s\n", job.Name)
	return next()
}

// FindJob worker middleware for setting job context from job arguments.
func (c *Context) FindJob(job *work.Job, next work.NextMiddlewareFunc) error {
	if _, ok := job.Args["guid"]; ok {
		c.GUID = job.ArgString("guid")
		if err := job.ArgError(); err != nil {
			return err
		}
	}
	if _, ok := job.Args["preset"]; ok {
		c.Preset = job.ArgString("preset")
		if err := job.ArgError(); err != nil {
			return err
		}
	}
	if _, ok := job.Args["source"]; ok {
		c.Source = job.ArgString("source")
		if err := job.ArgError(); err != nil {
			return err
		}
	}
	if _, ok := job.Args["destination"]; ok {
		c.Destination = job.ArgString("destination")
		if err := job.ArgError(); err != nil {
			return err
		}
	}
	return next()
}

// SendJob is the real queue entry point registered with the work pool. It
// extracts the execution generation and hands the delivery to the guarded
// pipeline. The state rules are enforced inside runEncodeJob through the
// shared jobflow execution guard, so a cancelled job or a stale generation
// is skipped before any stage runs.
func (c *Context) SendJob(job *work.Job) error {
	guid := job.ArgString("guid")
	preset := job.ArgString("preset")
	source := job.ArgString("source")
	destination := job.ArgString("destination")
	// Generation fences old attempts after a restart. Messages produced
	// before fencing existed omit it; the guard interprets a missing value
	// as attempt 1 (matching the jobs.generation default).
	generation := job.ArgInt64("generation")

	j := types.Job{
		GUID:        guid,
		Preset:      preset,
		Source:      source,
		Destination: destination,
	}

	runEncodeJob(j, generation, workerRegistry)
	log.Infof("worker: completed %s!\n", j.Preset)
	return nil
}

func startJob(id int, j types.Job) {
	log.Infof("worker: started %s\n", j.Preset)

	// runWorkflow(j)
	log.Infof("worker: completed %s!\n", j.Preset)
}

// Config defines configuration for creating a NewWorker.
type Config struct {
	Host        string
	Port        int
	Namespace   string
	JobName     string
	Concurrency uint
	MaxActive   int
	MaxIdle     int
}

// NewWorker creates a new worker instance to listen and process jobs in the queue.
func NewWorker(workerCfg Config) {

	// Make a redis pool
	redisPool := &redis.Pool{
		MaxActive: workerCfg.MaxActive,
		MaxIdle:   workerCfg.MaxIdle,
		Wait:      true,
		Dial: func() (redis.Conn, error) {
			return redis.Dial("tcp",
				fmt.Sprintf("%s:%d", workerCfg.Host, workerCfg.Port))
		},
	}

	// Make a new pool.
	pool := work.NewWorkerPool(Context{},
		workerCfg.Concurrency, workerCfg.Namespace, redisPool)

	// Add middleware that will be executed for each job
	pool.Middleware((*Context).Log)
	pool.Middleware((*Context).FindJob)

	// Map the name of jobs to handler functions
	pool.Job(config.Get().WorkerJobName, (*Context).SendJob)

	// Start processing jobs
	pool.Start()

	// Wait for a signal to quit:
	signalChan := make(chan os.Signal, 1)
	signal.Notify(signalChan, os.Interrupt, os.Kill)
	<-signalChan

	// Stop the pool
	pool.Stop()
}
