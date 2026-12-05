package gobatch

import (
	"context"
	"fmt"
	"github.com/chararch/gobatch/status"
	"github.com/chararch/gobatch/util"
	"github.com/pkg/errors"
	"sync"
	"time"
)

// Global registry to store all registered jobs
var jobRegistry = make(map[string]Job)

// runningInstances tracks job instances whose execution loop is owned by this
// process. It is how Stop/Restart tell a live execution apart from a record left
// behind by a process that died: a non-terminal row without a local owner is
// treated as abandoned and is resolved before the job is started again.
var runningInstances = &instanceTracker{m: make(map[int64]int)}

type instanceTracker struct {
	mu sync.Mutex
	m  map[int64]int
}

func (t *instanceTracker) add(jobInstanceId int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.m[jobInstanceId]++
}

func (t *instanceTracker) remove(jobInstanceId int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c := t.m[jobInstanceId]; c > 1 {
		t.m[jobInstanceId] = c - 1
	} else {
		delete(t.m, jobInstanceId)
	}
}

func (t *instanceTracker) isRunning(jobInstanceId int64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m[jobInstanceId] > 0
}

func (t *instanceTracker) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.m)
}

// instanceLocks serializes the state transitions (start/stop/restart) of a job
// instance inside this process so that concurrent control requests converge to one
// outcome instead of racing each other.
var instanceLocks sync.Map // map[int64]*sync.Mutex

func lockInstance(jobInstanceId int64) func() {
	value, _ := instanceLocks.LoadOrStore(jobInstanceId, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// Register registers a job to the gobatch framework.
// Returns an error if a job with the same name already exists.
func Register(job Job) error {
	if _, ok := jobRegistry[job.Name()]; ok {
		return fmt.Errorf("job with name:%v has already been registered", job.Name())
	}
	jobRegistry[job.Name()] = job
	return nil
}

// Unregister removes a job from the gobatch framework
func Unregister(job Job) {
	delete(jobRegistry, job.Name())
}

// Start initiates a job execution synchronously with the given job name and parameters.
// Returns the job execution ID and any error encountered.
func Start(ctx context.Context, jobName string, params string) (int64, error) {
	return doStart(ctx, jobName, params, false)
}

// StartAsync initiates a job execution asynchronously with the given job name and parameters.
// Returns the job execution ID immediately without waiting for completion.
func StartAsync(ctx context.Context, jobName string, params string) (int64, error) {
	return doStart(ctx, jobName, params, true)
}

func doStart(ctx context.Context, jobName string, params string, async bool) (int64, error) {
	job, ok := jobRegistry[jobName]
	if !ok {
		logger.Error(ctx, "can not find job with name:%v", jobName)
		return -1, errors.Errorf("can not find job with name:%v", jobName)
	}
	jobParams, err := parseJobParams(params)
	if err != nil {
		logger.Error(ctx, "parse job params error, jobName:%v, params:%v, err:%v", jobName, params, err)
		return -1, err
	}
	jobInstance, err := findJobInstance(jobName, jobParams)
	if err != nil {
		logger.Error(ctx, "find JobInstance error, jobName:%v, params:%v, err:%v", jobName, params, err)
		return -1, err
	}
	if jobInstance == nil {
		jobInstance, err = createJobInstance(jobName, jobParams)
		if err != nil {
			logger.Error(ctx, "create JobInstance error, jobName:%v, params:%v, err:%v", jobName, params, err)
			return -1, err
		}
	}
	unlock := lockInstance(jobInstance.JobInstanceId)
	execution, err := prepareNewExecution(ctx, jobInstance)
	if err != nil {
		unlock()
		logger.Error(ctx, "prepare job execution failed, jobName:%v, jobInstanceId:%v, err:%v", jobName, jobInstance.JobInstanceId, err)
		return -1, err
	}
	execution.JobParams = jobParams
	execution.JobContext = NewBatchContext()
	if err = saveJobExecution(execution); err != nil {
		unlock()
		logger.Error(ctx, "save job execution failed, jobName:%v, JobExecution:%+v, err:%v", jobName, execution, err)
		return -1, err
	}
	runningInstances.add(jobInstance.JobInstanceId)
	unlock()

	future := jobPool.Submit(ctx, func() (interface{}, error) {
		defer runningInstances.remove(jobInstance.JobInstanceId)
		er := job.Start(ctx, execution)
		return nil, er
	})
	logger.Info(ctx, "job started, jobName:%v, jobExecutionId:%v", jobName, execution.JobExecutionId)
	if async {
		return execution.JobExecutionId, nil
	}
	if _, er := future.Get(); er != nil {
		return execution.JobExecutionId, er
	}
	return execution.JobExecutionId, nil
}

// prepareNewExecution resolves any execution left non-terminal and then builds the
// record for the next attempt. A live execution (owned by this process) makes the
// request fail explicitly; a record abandoned by a crashed process is first concluded
// so it stops being an unreachable non-terminal row and can be resumed from.
func prepareNewExecution(ctx context.Context, jobInstance *batchJobInstance) (*JobExecution, error) {
	nonTerminals, err := findNonTerminalJobExecutions(jobInstance.JobInstanceId)
	if err != nil {
		return nil, err
	}
	for _, nonTerminal := range nonTerminals {
		if runningInstances.isRunning(jobInstance.JobInstanceId) {
			logger.Error(ctx, "job instance is still executing, can not start or restart, jobName:%v, jobInstanceId:%v, jobExecutionId:%v",
				jobInstance.JobName, jobInstance.JobInstanceId, nonTerminal.JobExecutionId)
			return nil, errors.Errorf("job instance:%v is still executing (jobExecutionId:%v, status:%v), can not start or restart",
				jobInstance.JobName, nonTerminal.JobExecutionId, nonTerminal.JobStatus)
		}
		logger.Warn(ctx, "found execution left by an abnormal exit, resolving as recoverable, jobName:%v, jobInstanceId:%v, jobExecutionId:%v, status:%v",
			jobInstance.JobName, jobInstance.JobInstanceId, nonTerminal.JobExecutionId, nonTerminal.JobStatus)
		if er := finalizeAbandonedExecution(ctx, nonTerminal); er != nil {
			return nil, er
		}
	}
	return &JobExecution{
		JobInstanceId:  jobInstance.JobInstanceId,
		JobName:        jobInstance.JobName,
		JobStatus:      status.STARTING,
		StepExecutions: make([]*StepExecution, 0),
		CreateTime:     time.Now(),
	}, nil
}

// Parses job parameters from a JSON string into a map
func parseJobParams(params string) (map[string]interface{}, error) {
	ret := make(map[string]interface{})
	if len(params) == 0 {
		return ret, nil
	}
	err := util.ParseJson(params, &ret)
	if err != nil {
		return nil, err
	}
	return ret, nil
}

// Stop terminates a running job identified by either job name or execution ID.
// Returns an error if the job cannot be stopped or doesn't exist.
func Stop(ctx context.Context, jobId interface{}) error {
	switch id := jobId.(type) {
	case string:
		job, ok := jobRegistry[id]
		if !ok {
			logger.Error(ctx, "can not find job with name:%v", id)
			return errors.Errorf("can not find job with name:%v", id)
		}
		jobInstance, err := findLastJobInstanceByName(job.Name())
		if err != nil {
			logger.Error(ctx, "find last JobInstance error, jobName:%v, err:%v", job.Name(), err)
			return err
		}
		if jobInstance == nil {
			logger.Error(ctx, "there is no running job instance with name:%v to stop", id)
			return errors.Errorf("there is no running job instance with name:%v to stop", id)
		}
		return stopInstance(ctx, job, jobInstance)
	case int64:
		execution, err := findJobExecution(id)
		if err != nil {
			logger.Error(ctx, "find JobExecution by jobExecutionId error, jobExecutionId:%v, err:%v", id, err)
			return err
		}
		if execution == nil {
			logger.Error(ctx, "can not find job execution with execution id:%v", id)
			return errors.Errorf("can not find job execution with execution id:%v", id)
		}
		job, ok := jobRegistry[execution.JobName]
		if !ok {
			logger.Error(ctx, "can not find job with name:%v", execution.JobName)
			return errors.Errorf("can not find job with name:%v", execution.JobName)
		}
		jobInstance, er := findJobInstanceById(execution.JobInstanceId)
		if er != nil {
			return er
		}
		if jobInstance == nil {
			logger.Error(ctx, "can not find job instance with id:%v", execution.JobInstanceId)
			return errors.Errorf("can not find job instance with id:%v", execution.JobInstanceId)
		}
		return stopInstance(ctx, job, jobInstance)
	}
	logger.Error(ctx, "job identifier:%v is either job name or job execution id", jobId)
	return errors.Errorf("job identifier:%v is either job name or job execution id", jobId)
}

// stopInstance requests the newest execution of the instance to stop. The request
// flips a non-terminal row to STOPPING; the executor notices it at the next chunk
// boundary and concludes the step/job as STOPPED. If the newest execution is already
// terminal, the stop is rejected explicitly instead of reviving it.
func stopInstance(ctx context.Context, job Job, jobInstance *batchJobInstance) error {
	unlock := lockInstance(jobInstance.JobInstanceId)
	defer unlock()

	execution, err := findLastJobExecutionByInstance(jobInstance)
	if err != nil {
		logger.Error(ctx, "find last JobExecution error, jobName:%v, jobInstanceId:%v, err:%v", job.Name(), jobInstance.JobInstanceId, err)
		return err
	}
	if execution == nil || !isNonTerminal(execution.JobStatus) {
		logger.Error(ctx, "there is no running job instance with name:%v to stop", job.Name())
		return errors.Errorf("there is no running job instance with name:%v to stop", job.Name())
	}
	logger.Info(ctx, "job will be stopped, jobName:%v, jobExecutionId:%v", job.Name(), execution.JobExecutionId)
	//A stop cannot take effect while the executor owns the record: the request has to
	//wait for the in-flight chunk to commit. Bounded retry on transient database
	//contention keeps a normal stop from failing spuriously without blocking forever.
	var marked bool
	var stopErr BatchError
	for attempt := 0; attempt < 10; attempt++ {
		marked, stopErr = markJobStopping(execution.JobExecutionId)
		if stopErr == nil {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if stopErr != nil {
		logger.Error(ctx, "stop job failed, jobName:%v, jobExecutionId:%v, err:%v", job.Name(), execution.JobExecutionId, stopErr)
		return stopErr
	}
	if !marked {
		//the execution reached a terminal status between the check and the update;
		//converge by reporting that there is nothing left to stop.
		latest, er := findJobExecution(execution.JobExecutionId)
		if er != nil {
			return er
		}
		if latest != nil && !isNonTerminal(latest.JobStatus) {
			logger.Warn(ctx, "job already finished before the stop took effect, jobName:%v, jobExecutionId:%v, status:%v", job.Name(), execution.JobExecutionId, latest.JobStatus)
			return errors.Errorf("job execution:%v already finished with status:%v, nothing to stop", execution.JobExecutionId, latest.JobStatus)
		}
	}
	return nil
}

func isNonTerminal(s status.BatchStatus) bool {
	return s == status.STARTING || s == status.STARTED || s == status.STOPPING
}

// Restart reinitializes a previously executed job identified by job name or execution ID.
// The job will be executed synchronously.
func Restart(ctx context.Context, jobId interface{}) (int64, error) {
	return doRestart(ctx, jobId, false)
}

// RestartAsync reinitializes a previously executed job identified by job name or execution ID.
// The job will be executed asynchronously and returns immediately.
func RestartAsync(ctx context.Context, jobId interface{}) (int64, error) {
	return doRestart(ctx, jobId, true)
}

func doRestart(ctx context.Context, jobId interface{}, async bool) (int64, error) {
	switch id := jobId.(type) {
	case string:
		job, ok := jobRegistry[id]
		if !ok {
			logger.Error(ctx, "can not find job with name:%v", id)
			return -1, errors.Errorf("can not find job with name:%v", id)
		}
		jobInstance, err := findLastJobInstanceByName(job.Name())
		if err != nil {
			logger.Error(ctx, "find last JobInstance error, jobName:%v, err:%v", job.Name(), err)
			return -1, err
		}
		if jobInstance == nil {
			logger.Info(ctx, "no previous execution for job:%v, starting it as new", job.Name())
			return doStart(ctx, job.Name(), "", async)
		}
		return restartInstance(ctx, job, jobInstance, async)
	case int64:
		execution, err := findJobExecution(id)
		if err != nil {
			logger.Error(ctx, "find JobExecution by jobExecutionId error, jobExecutionId:%v, err:%v", id, err)
			return -1, err
		}
		if execution == nil {
			logger.Error(ctx, "can not find job execution with execution id:%v", id)
			return -1, errors.Errorf("can not find job execution with execution id:%v", id)
		}
		job, ok := jobRegistry[execution.JobName]
		if !ok {
			logger.Error(ctx, "can not find job with name:%v", execution.JobName)
			return -1, errors.Errorf("can not find job with name:%v", execution.JobName)
		}
		jobInstance, er := findJobInstanceById(execution.JobInstanceId)
		if er != nil {
			logger.Error(ctx, "find JobInstance error, jobInstanceId:%v, err:%v", execution.JobInstanceId, er)
			return -1, er
		}
		if jobInstance == nil {
			logger.Error(ctx, "can not find job instance with id:%v", execution.JobInstanceId)
			return -1, errors.Errorf("can not find job instance with id:%v", execution.JobInstanceId)
		}
		return restartInstance(ctx, job, jobInstance, async)
	}
	logger.Error(ctx, "job identifier:%v is either job name or job execution id", jobId)
	return -1, errors.Errorf("job identifier:%v is either job name or job execution id", jobId)
}

// restartInstance starts a new execution of an existing instance. Completed steps are
// skipped and unfinished steps resume from their persisted checkpoint; an execution
// still owned by this process rejects the request, while a record abandoned by a dead
// process is concluded first and is reported as recoverable.
func restartInstance(ctx context.Context, job Job, jobInstance *batchJobInstance, async bool) (int64, error) {
	unlock := lockInstance(jobInstance.JobInstanceId)
	execution, err := prepareNewExecution(ctx, jobInstance)
	if err != nil {
		unlock()
		logger.Error(ctx, "restart job failed, jobName:%v, jobInstanceId:%v, err:%v", job.Name(), jobInstance.JobInstanceId, err)
		return -1, err
	}
	params, _ := parseJobParams(jobInstance.JobParams)
	execution.JobParams = params
	execution.JobContext = NewBatchContext()
	if err = saveJobExecution(execution); err != nil {
		unlock()
		logger.Error(ctx, "save job execution failed, jobName:%v, JobExecution:%+v, err:%v", job.Name(), execution, err)
		return -1, err
	}
	runningInstances.add(jobInstance.JobInstanceId)
	unlock()

	future := jobPool.Submit(ctx, func() (interface{}, error) {
		defer runningInstances.remove(jobInstance.JobInstanceId)
		er := job.Start(ctx, execution)
		return nil, er
	})
	logger.Info(ctx, "job restarted, jobName:%v, jobExecutionId:%v", job.Name(), execution.JobExecutionId)
	if async {
		return execution.JobExecutionId, nil
	}
	if _, er := future.Get(); er != nil {
		return execution.JobExecutionId, er
	}
	return execution.JobExecutionId, nil
}
