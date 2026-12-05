package gobatch

import (
	"bytes"
	"context"
	"database/sql"
	"github.com/chararch/gobatch/status"
	"github.com/chararch/gobatch/util"
	"time"
)

type batchJobInstance struct {
	JobInstanceId int64
	JobName       string
	JobKey        string
	JobParams     string
	CreateTime    time.Time
}

type batchJobExecution struct {
	JobExecutionId int64
	JobInstanceId  int64
	JobName        string
	CreateTime     time.Time
	StartTime      time.Time
	EndTime        time.Time
	Status         string
	ExitCode       string
	ExitMessage    *string
	LastUpdated    time.Time
	Version        int64
}

type batchJobContext struct {
	ContextId     int64
	JobInstanceId int64
	JobName       string
	JobContext    *string
	CreateTime    time.Time
}

type batchStepExecution struct {
	StepExecutionId  int64
	JobExecutionId   int64
	JobInstanceId    int64
	JobName          string
	StepName         string
	CreateTime       time.Time
	StartTime        time.Time
	EndTime          time.Time
	Status           string
	ReadCount        int64
	WriteCount       int64
	CommitCount      int64
	FilterCount      int64
	ReadSkipCount    int64
	WriteSkipCount   int64
	ProcessSkipCount int64
	RollbackCount    int64
	ExecutionContext string
	StepContextId    int64
	ExitCode         string
	ExitMessage      *string
	LastUpdated      time.Time
	Version          int64
}

type batchStepContext struct {
	StepContextId int64
	JobInstanceId int64
	StepName      string
	StepContext   *string
	CreateTime    time.Time
	LastUpdated   time.Time
}

//load or save job instance by name & parameters
func findJobInstance(jobName string, params map[string]interface{}) (*batchJobInstance, BatchError) {
	str, err := util.JsonString(params)
	if err != nil {
		return nil, NewBatchError(ErrCodeGeneral, "jsonify job params failed", err)
	}
	key := util.MD5(str)
	rows, err := db.Query("SELECT JOB_INSTANCE_ID, JOB_NAME, JOB_KEY, JOB_PARAMS, CREATE_TIME FROM BATCH_JOB_INSTANCE WHERE JOB_NAME=? AND JOB_KEY=?", jobName, key)
	if err != nil {
		return nil, NewBatchError(ErrCodeDbFail, "query job instance from db failed", err)
	}
	defer rows.Close()

	for rows.Next() {
		inst := &batchJobInstance{}
		err = rows.Scan(&inst.JobInstanceId, &inst.JobName, &inst.JobKey, &inst.JobParams, &inst.CreateTime)
		if err != nil {
			return nil, NewBatchError(ErrCodeDbFail, "read job instance failed", err)
		}
		return inst, nil
	}
	return nil, nil
}

func findLastJobInstanceByName(jobName string) (*batchJobInstance, BatchError) {
	rows, err := db.Query("SELECT JOB_INSTANCE_ID, JOB_NAME, JOB_KEY, JOB_PARAMS, CREATE_TIME FROM BATCH_JOB_INSTANCE WHERE JOB_NAME=? ORDER BY JOB_INSTANCE_ID DESC", jobName)
	if err != nil {
		return nil, NewBatchError(ErrCodeDbFail, "query job instance from db failed", err)
	}
	defer rows.Close()

	if rows.Next() {
		inst := &batchJobInstance{}
		err = rows.Scan(&inst.JobInstanceId, &inst.JobName, &inst.JobKey, &inst.JobParams, &inst.CreateTime)
		if err != nil {
			return nil, NewBatchError(ErrCodeDbFail, "read job instance failed", err)
		}
		return inst, nil
	}
	return nil, nil
}

func findJobInstanceById(jobInstanceId int64) (*batchJobInstance, BatchError) {
	rows, err := db.Query("SELECT JOB_INSTANCE_ID, JOB_NAME, JOB_KEY, JOB_PARAMS, CREATE_TIME FROM BATCH_JOB_INSTANCE WHERE JOB_INSTANCE_ID=?", jobInstanceId)
	if err != nil {
		return nil, NewBatchError(ErrCodeDbFail, "query job instance from db failed", err)
	}
	defer rows.Close()

	if rows.Next() {
		inst := &batchJobInstance{}
		err = rows.Scan(&inst.JobInstanceId, &inst.JobName, &inst.JobKey, &inst.JobParams, &inst.CreateTime)
		if err != nil {
			return nil, NewBatchError(ErrCodeDbFail, "read job instance failed", err)
		}
		return inst, nil
	}
	return nil, nil
}

func createJobInstance(jobName string, jobParams map[string]interface{}) (*batchJobInstance, BatchError) {
	str, err := util.JsonString(jobParams)
	if err != nil {
		return nil, NewBatchError(ErrCodeGeneral, "jsonify job params failed", err)
	}
	key := util.MD5(str)
	jobInstance := &batchJobInstance{
		JobName:    jobName,
		JobKey:     key,
		JobParams:  str,
		CreateTime: time.Now(),
	}
	res, err := db.Exec("INSERT INTO BATCH_JOB_INSTANCE(JOB_NAME, JOB_KEY, JOB_PARAMS, CREATE_TIME) VALUES(?, ?, ?, ?)", jobName, key, str, jobInstance.CreateTime)
	if err != nil {
		return nil, NewBatchError(ErrCodeDbFail, "save job instance to db failed", err)
	}
	id, er := res.LastInsertId()
	if er == nil {
		jobInstance.JobInstanceId = id
	}
	return jobInstance, nil
}

//load or save job executions by instance
func findLastJobExecutionByInstance(jobInstance *batchJobInstance) (*JobExecution, BatchError) {
	rows, err := db.Query("SELECT JOB_EXECUTION_ID, JOB_INSTANCE_ID, JOB_NAME, CREATE_TIME, START_TIME, END_TIME, STATUS, EXIT_CODE, EXIT_MESSAGE, LAST_UPDATED, VERSION FROM BATCH_JOB_EXECUTION WHERE JOB_INSTANCE_ID=? ORDER BY JOB_EXECUTION_ID DESC", jobInstance.JobInstanceId)
	if err != nil {
		return nil, NewBatchError(ErrCodeDbFail, "query job executions from db failed", err)
	}
	defer rows.Close()

	jobParams, _ := parseJobParams(jobInstance.JobParams)
	if rows.Next() {
		execution := &batchJobExecution{}
		err = rows.Scan(&execution.JobExecutionId, &execution.JobInstanceId, &execution.JobName, &execution.CreateTime, &execution.StartTime, &execution.EndTime, &execution.Status, &execution.ExitCode, &execution.ExitMessage, &execution.LastUpdated, &execution.Version)
		if err != nil {
			return nil, NewBatchError(ErrCodeDbFail, "read job executions failed", err)
		}
		jobExecution := &JobExecution{
			JobExecutionId: execution.JobExecutionId,
			JobInstanceId:  execution.JobInstanceId,
			JobName:        execution.JobName,
			JobParams:      jobParams,
			JobStatus:      status.BatchStatus(execution.Status),
			CreateTime:     execution.CreateTime,
			StartTime:      execution.StartTime,
			EndTime:        execution.EndTime,
			Version:        execution.Version,
		}
		return jobExecution, nil
	}
	return nil, nil
}

func findJobExecution(jobExecutionId int64) (*JobExecution, BatchError) {
	rows, err := db.Query("SELECT JOB_EXECUTION_ID, JOB_INSTANCE_ID, JOB_NAME, CREATE_TIME, START_TIME, END_TIME, STATUS, EXIT_CODE, EXIT_MESSAGE, LAST_UPDATED, VERSION FROM BATCH_JOB_EXECUTION WHERE JOB_EXECUTION_ID=?", jobExecutionId)
	if err != nil {
		return nil, NewBatchError(ErrCodeDbFail, "query job executions from db failed", err)
	}
	defer rows.Close()

	if rows.Next() {
		execution := &batchJobExecution{}
		err = rows.Scan(&execution.JobExecutionId, &execution.JobInstanceId, &execution.JobName, &execution.CreateTime, &execution.StartTime, &execution.EndTime, &execution.Status, &execution.ExitCode, &execution.ExitMessage, &execution.LastUpdated, &execution.Version)
		if err != nil {
			return nil, NewBatchError(ErrCodeDbFail, "read job executions failed", err)
		}
		jobExecution := &JobExecution{
			JobExecutionId: execution.JobExecutionId,
			JobInstanceId:  execution.JobInstanceId,
			JobName:        execution.JobName,
			JobStatus:      status.BatchStatus(execution.Status),
			CreateTime:     execution.CreateTime,
			StartTime:      execution.StartTime,
			EndTime:        execution.EndTime,
			Version:        execution.Version,
		}
		return jobExecution, nil
	}
	return nil, nil
}

func saveJobExecution(execution *JobExecution) BatchError {
	buff := bytes.NewBufferString("")
	args := make([]interface{}, 0)
	if execution.JobExecutionId == 0 {
		buff.WriteString("INSERT INTO BATCH_JOB_EXECUTION(JOB_INSTANCE_ID, JOB_NAME, CREATE_TIME, STATUS, EXIT_CODE, EXIT_MESSAGE, LAST_UPDATED, VERSION) VALUES")
		buff.WriteString("(?, ?, ?, ?, ?, ?, ?, ?)")
		failMsg := ""
		if execution.FailError != nil {
			failMsg = execution.FailError.StackTrace()
		}
		args = append(args, execution.JobInstanceId, execution.JobName, execution.CreateTime, string(execution.JobStatus), execution.JobStatus, failMsg, time.Now(), 1)
		res, err := db.Exec(buff.String(), args...)
		if err != nil {
			return NewBatchError(ErrCodeDbFail, "save job execution to db failed", err)
		}
		id, _ := res.LastInsertId()
		if id > 0 {
			execution.JobExecutionId = id
		}
		execution.Version = 1
	} else {
		buff.WriteString("UPDATE BATCH_JOB_EXECUTION SET STATUS=?, START_TIME=?, END_TIME=?, EXIT_CODE=?, EXIT_MESSAGE=?, LAST_UPDATED=?, VERSION=? WHERE JOB_EXECUTION_ID=? AND VERSION=?")
		failMsg := ""
		if execution.FailError != nil {
			failMsg = execution.FailError.StackTrace()
		}
		args = append(args, execution.JobStatus, execution.StartTime, execution.EndTime, execution.JobStatus, failMsg, time.Now(), execution.Version+1, execution.JobExecutionId, execution.Version)
		res, err := db.Exec(buff.String(), args...)
		if err != nil {
			return NewBatchError(ErrCodeDbFail, "update job execution failed", err)
		}
		rowsAffected, _ := res.RowsAffected()
		if rowsAffected <= 0 {
			return NewBatchError(ErrCodeDbFail, "no job execution in db was updated, job_execution_id:%v version:%v", execution.JobExecutionId, execution.Version)
		}
		execution.Version += 1
	}
	return nil
}

//checkJobStopping reports whether a stop has been requested for the job execution.
//Stop requests flip the stored status to STOPPING without touching the version, so
//the stored status (not a version mismatch) is the source of truth. When a chunk
//transaction is in flight, the query is routed through it: that transaction is the
//row's only writer until the chunk commits, so a pooled read could block behind it.
func checkJobStopping(execution *JobExecution) (bool, BatchError) {
	return checkJobStoppingTx(execution, nil)
}

func checkJobStoppingTx(execution *JobExecution, tx interface{}) (bool, BatchError) {
	if execution == nil || execution.JobExecutionId == 0 {
		return false, nil
	}
	query := "SELECT STATUS, VERSION FROM BATCH_JOB_EXECUTION WHERE JOB_EXECUTION_ID=?"
	var row *sql.Row
	if querier, ok := tx.(interface {
		QueryRow(string, ...interface{}) *sql.Row
	}); ok {
		row = querier.QueryRow(query, execution.JobExecutionId)
	} else {
		row = db.QueryRow(query, execution.JobExecutionId)
	}
	var storedStatus string
	var storedVersion int64
	if err := row.Scan(&storedStatus, &storedVersion); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, NewBatchError(ErrCodeDbFail, "query job execution status failed", err)
	}
	execution.Version = storedVersion
	return status.BatchStatus(storedStatus) == status.STOPPING, nil
}

//stopBeforeNextChunk is called between chunks, before a transaction is opened.
func stopBeforeNextChunk(execution *JobExecution) (bool, BatchError) {
	stopping, err := checkJobStopping(execution)
	if err != nil {
		return false, err
	}
	if stopping {
		execution.JobStatus = status.STOPPING
	}
	return stopping, nil
}

//markJobStopping atomically turns a running job into STOPPING. It only succeeds
//when the job is still non-terminal, so a stop racing a job that already finished
//is rejected instead of resurrecting the execution.
func markJobStopping(jobExecutionId int64) (bool, BatchError) {
	return markJobStoppingTx(nil, jobExecutionId)
}

func markJobStoppingTx(tx interface{}, jobExecutionId int64) (bool, BatchError) {
	query := "UPDATE BATCH_JOB_EXECUTION SET STATUS=?, LAST_UPDATED=? WHERE JOB_EXECUTION_ID=? AND STATUS IN (?, ?, ?)"
	args := []interface{}{status.STOPPING, time.Now(), jobExecutionId, status.STARTING, status.STARTED, status.STOPPING}
	var res sql.Result
	var err error
	if executor, ok := tx.(interface {
		Exec(string, ...interface{}) (sql.Result, error)
	}); ok {
		res, err = executor.Exec(query, args...)
	} else {
		res, err = db.Exec(query, args...)
	}
	if err != nil {
		return false, NewBatchError(ErrCodeDbFail, "mark job execution stopping failed", err)
	}
	rowsAffected, er := res.RowsAffected()
	if er != nil {
		return false, NewBatchError(ErrCodeDbFail, "mark job execution stopping failed", er)
	}
	return rowsAffected > 0, nil
}

//saveJobExecutionStarted persists the running transition. It applies only while the
//stored row is STARTING: a stop that slipped in between the insert and the start wins
//and the caller winds down instead of overwriting STOPPING.
func saveJobExecutionStarted(execution *JobExecution) (bool, BatchError) {
	res, err := db.Exec("UPDATE BATCH_JOB_EXECUTION SET STATUS=?, START_TIME=?, LAST_UPDATED=?, VERSION=VERSION+1 WHERE JOB_EXECUTION_ID=? AND STATUS=?",
		status.STARTED, execution.StartTime, time.Now(), execution.JobExecutionId, status.STARTING)
	if err != nil {
		return false, NewBatchError(ErrCodeDbFail, "start job execution failed", err)
	}
	rowsAffected, er := res.RowsAffected()
	if er != nil {
		return false, NewBatchError(ErrCodeDbFail, "start job execution failed", er)
	}
	if rowsAffected == 0 {
		return false, nil
	}
	execution.Version += 1
	return true, nil
}

//saveJobExecutionTerminal persists the final status of a job owned by this process.
//A stop accepted while the row was still non-terminal always wins: stored STOPPING is
//translated to STOPPED in the same atomic update, so a successful Stop call can never
//leave the job recorded as COMPLETED.
func saveJobExecutionTerminal(execution *JobExecution) BatchError {
	failMsg := ""
	if execution.FailError != nil {
		failMsg = execution.FailError.StackTrace()
	}
	finalStatus := execution.JobStatus
	if finalStatus == status.STOPPING {
		finalStatus = status.STOPPED
	}
	if _, err := db.Exec("UPDATE BATCH_JOB_EXECUTION SET STATUS=CASE WHEN STATUS=? THEN ? ELSE ? END, START_TIME=?, END_TIME=?, EXIT_CODE=?, EXIT_MESSAGE=?, LAST_UPDATED=?, VERSION=VERSION+1 WHERE JOB_EXECUTION_ID=?",
		status.STOPPING, status.STOPPED, finalStatus,
		execution.StartTime, execution.EndTime, finalStatus, failMsg, time.Now(), execution.JobExecutionId); err != nil {
		return NewBatchError(ErrCodeDbFail, "update job execution failed", err)
	}
	stored, er := findJobExecution(execution.JobExecutionId)
	if er != nil {
		return er
	}
	if stored != nil {
		execution.JobStatus = stored.JobStatus
		execution.Version = stored.Version
	}
	return nil
}

//findNonTerminalJobExecutions returns the executions of the instance that are still
//running (STARTING/STARTED/STOPPING), newest first.
func findNonTerminalJobExecutions(jobInstanceId int64) ([]*JobExecution, BatchError) {
	rows, err := db.Query("SELECT JOB_EXECUTION_ID, JOB_INSTANCE_ID, JOB_NAME, CREATE_TIME, START_TIME, END_TIME, STATUS, EXIT_CODE, EXIT_MESSAGE, LAST_UPDATED, VERSION FROM BATCH_JOB_EXECUTION WHERE JOB_INSTANCE_ID=? AND STATUS IN (?, ?, ?) ORDER BY JOB_EXECUTION_ID DESC",
		jobInstanceId, status.STARTING, status.STARTED, status.STOPPING)
	if err != nil {
		return nil, NewBatchError(ErrCodeDbFail, "query job executions from db failed", err)
	}
	defer rows.Close()

	results := make([]*JobExecution, 0)
	for rows.Next() {
		execution := &batchJobExecution{}
		err = rows.Scan(&execution.JobExecutionId, &execution.JobInstanceId, &execution.JobName, &execution.CreateTime, &execution.StartTime, &execution.EndTime, &execution.Status, &execution.ExitCode, &execution.ExitMessage, &execution.LastUpdated, &execution.Version)
		if err != nil {
			return nil, NewBatchError(ErrCodeDbFail, "read job executions failed", err)
		}
		results = append(results, &JobExecution{
			JobExecutionId: execution.JobExecutionId,
			JobInstanceId:  execution.JobInstanceId,
			JobName:        execution.JobName,
			JobStatus:      status.BatchStatus(execution.Status),
			CreateTime:     execution.CreateTime,
			StartTime:      execution.StartTime,
			EndTime:        execution.EndTime,
			Version:        execution.Version,
		})
	}
	return results, nil
}

//finalizeAbandonedExecution concludes an execution left in a running state by a
//process that died. Non-terminal step executions are first frozen as STOPPED at their
//last persisted commit boundary, then the job execution is concluded as STOPPED (when
//a stop had been requested) or FAILED (abnormal exit). Persisted counters and contexts
//are left untouched so a following restart can harvest them.
func finalizeAbandonedExecution(ctx context.Context, execution *JobExecution) BatchError {
	if _, err := db.Exec("UPDATE BATCH_STEP_EXECUTION SET STATUS=?, END_TIME=?, LAST_UPDATED=?, VERSION=VERSION+1 WHERE JOB_EXECUTION_ID=? AND STATUS IN (?, ?, ?)",
		status.STOPPED, time.Now(), time.Now(), execution.JobExecutionId, status.STARTING, status.STARTED, status.STOPPING); err != nil {
		return NewBatchError(ErrCodeDbFail, "finalize abandoned step executions failed", err)
	}
	finalStatus := status.FAILED
	exitMessage := "job execution abandoned after abnormal process termination"
	if execution.JobStatus == status.STOPPING {
		finalStatus = status.STOPPED
		exitMessage = "job execution stopped; process terminated before the stop was finalized"
	}
	res, err := db.Exec("UPDATE BATCH_JOB_EXECUTION SET STATUS=?, END_TIME=?, EXIT_CODE=?, EXIT_MESSAGE=?, LAST_UPDATED=?, VERSION=VERSION+1 WHERE JOB_EXECUTION_ID=? AND STATUS IN (?, ?, ?)",
		finalStatus, time.Now(), finalStatus, exitMessage, time.Now(), execution.JobExecutionId, status.STARTING, status.STARTED, status.STOPPING)
	if err != nil {
		return NewBatchError(ErrCodeDbFail, "finalize abandoned job execution failed", err)
	}
	rowsAffected, er := res.RowsAffected()
	if er != nil {
		return NewBatchError(ErrCodeDbFail, "finalize abandoned job execution failed", er)
	}
	if rowsAffected == 0 {
		logger.Warn(ctx, "job execution was already finalized by another request, jobExecutionId:%v", execution.JobExecutionId)
	}
	return nil
}

//findResumableStepExecution returns the newest resumable step execution of a step
//within an instance, skipping executions left in a running state by a crash
//(STARTING/STARTED/STOPPING).
func findResumableStepExecution(jobInstanceId int64, stepName string) (*StepExecution, BatchError) {
	rows, err := db.Query("SELECT STEP_EXECUTION_ID, STEP_NAME, JOB_EXECUTION_ID, JOB_INSTANCE_ID, JOB_NAME, CREATE_TIME, START_TIME, END_TIME, STATUS, COMMIT_COUNT, READ_COUNT, FILTER_COUNT, WRITE_COUNT, READ_SKIP_COUNT, WRITE_SKIP_COUNT, PROCESS_SKIP_COUNT, ROLLBACK_COUNT, EXECUTION_CONTEXT, EXIT_CODE, EXIT_MESSAGE, LAST_UPDATED, VERSION FROM BATCH_STEP_EXECUTION WHERE JOB_INSTANCE_ID=? AND STEP_NAME=? AND STATUS IN (?, ?, ?) ORDER BY CREATE_TIME DESC, STEP_EXECUTION_ID DESC",
		jobInstanceId, stepName, status.STOPPED, status.FAILED, status.COMPLETED)
	if err != nil {
		return nil, NewBatchError(ErrCodeDbFail, "query step executions from db failed", err)
	}
	defer rows.Close()

	if rows.Next() {
		stepExecution, bError := extractStepExecution(rows)
		return stepExecution, bError
	}
	return nil, nil
}

func findStepExecutionsByJobExecution(jobExecutionId int64) ([]*StepExecution, BatchError) {
	rows, err := db.Query("SELECT STEP_EXECUTION_ID, STEP_NAME, JOB_EXECUTION_ID, JOB_INSTANCE_ID, JOB_NAME, CREATE_TIME, START_TIME, END_TIME, STATUS, COMMIT_COUNT, READ_COUNT, FILTER_COUNT, WRITE_COUNT, READ_SKIP_COUNT, WRITE_SKIP_COUNT, PROCESS_SKIP_COUNT, ROLLBACK_COUNT, EXECUTION_CONTEXT, EXIT_CODE, EXIT_MESSAGE, LAST_UPDATED, VERSION FROM BATCH_STEP_EXECUTION WHERE JOB_EXECUTION_ID=? ORDER BY STEP_EXECUTION_ID DESC", jobExecutionId)
	if err != nil {
		return nil, NewBatchError(ErrCodeDbFail, "query step executions from db failed", err)
	}
	defer rows.Close()

	results := make([]*StepExecution, 0)
	for rows.Next() {
		stepExecution, bError := extractStepExecution(rows)
		if bError != nil {
			return nil, bError
		}
		results = append(results, stepExecution)
	}
	return results, nil
}

//find step execution by job_execution and step name
func findStepExecutionsByName(jobExecutionId int64, stepName string) (*StepExecution, BatchError) {
	rows, err := db.Query("SELECT STEP_EXECUTION_ID, STEP_NAME, JOB_EXECUTION_ID, JOB_INSTANCE_ID, JOB_NAME, CREATE_TIME, START_TIME, END_TIME, STATUS, COMMIT_COUNT, READ_COUNT, FILTER_COUNT, WRITE_COUNT, READ_SKIP_COUNT, WRITE_SKIP_COUNT, PROCESS_SKIP_COUNT, ROLLBACK_COUNT, EXECUTION_CONTEXT, EXIT_CODE, EXIT_MESSAGE, LAST_UPDATED, VERSION FROM BATCH_STEP_EXECUTION WHERE JOB_EXECUTION_ID=? AND STEP_NAME=? ORDER BY STEP_EXECUTION_ID DESC", jobExecutionId, stepName)
	if err != nil {
		return nil, NewBatchError(ErrCodeDbFail, "query step executions from db failed", err)
	}
	defer rows.Close()

	if rows.Next() {
		stepExecution, bError := extractStepExecution(rows)
		return stepExecution, bError
	}
	return nil, nil
}

//find last step execution by job instance and step name
func findLastStepExecution(jobInstanceId int64, stepName string) (*StepExecution, BatchError) {
	rows, err := db.Query("SELECT STEP_EXECUTION_ID, STEP_NAME, JOB_EXECUTION_ID, JOB_INSTANCE_ID, JOB_NAME, CREATE_TIME, START_TIME, END_TIME, STATUS, COMMIT_COUNT, READ_COUNT, FILTER_COUNT, WRITE_COUNT, READ_SKIP_COUNT, WRITE_SKIP_COUNT, PROCESS_SKIP_COUNT, ROLLBACK_COUNT, EXECUTION_CONTEXT, EXIT_CODE, EXIT_MESSAGE, LAST_UPDATED, VERSION FROM BATCH_STEP_EXECUTION WHERE JOB_INSTANCE_ID=? AND STEP_NAME=? ORDER BY CREATE_TIME DESC", jobInstanceId, stepName)
	if err != nil {
		return nil, NewBatchError(ErrCodeDbFail, "query step executions from db failed", err)
	}
	defer rows.Close()

	if rows.Next() {
		stepExecution, bError := extractStepExecution(rows)
		return stepExecution, bError
	}
	return nil, nil
}

//find last step execution by job instance and step name
func findLastCompleteStepExecution(jobInstanceId int64, stepName string) (*StepExecution, BatchError) {
	rows, err := db.Query("SELECT STEP_EXECUTION_ID, STEP_NAME, JOB_EXECUTION_ID, JOB_INSTANCE_ID, JOB_NAME, CREATE_TIME, START_TIME, END_TIME, STATUS, COMMIT_COUNT, READ_COUNT, FILTER_COUNT, WRITE_COUNT, READ_SKIP_COUNT, WRITE_SKIP_COUNT, PROCESS_SKIP_COUNT, ROLLBACK_COUNT, EXECUTION_CONTEXT, EXIT_CODE, EXIT_MESSAGE, LAST_UPDATED, VERSION FROM BATCH_STEP_EXECUTION WHERE JOB_INSTANCE_ID=? AND STEP_NAME=? AND STATUS=? ORDER BY CREATE_TIME DESC", jobInstanceId, stepName, status.COMPLETED)
	if err != nil {
		return nil, NewBatchError(ErrCodeDbFail, "query step executions from db failed", err)
	}
	defer rows.Close()

	if rows.Next() {
		stepExecution, bError := extractStepExecution(rows)
		return stepExecution, bError
	}
	return nil, nil
}

func extractStepExecution(rows *sql.Rows) (*StepExecution, BatchError) {
	//1. query step execution
	execution := &batchStepExecution{}
	err := rows.Scan(&execution.StepExecutionId, &execution.StepName, &execution.JobExecutionId, &execution.JobInstanceId, &execution.JobName, &execution.CreateTime, &execution.StartTime, &execution.EndTime, &execution.Status, &execution.CommitCount, &execution.ReadCount, &execution.FilterCount, &execution.WriteCount, &execution.ReadSkipCount, &execution.WriteSkipCount, &execution.ProcessSkipCount, &execution.RollbackCount, &execution.ExecutionContext, &execution.ExitCode, &execution.ExitMessage, &execution.LastUpdated, &execution.Version)
	if err != nil {
		return nil, NewBatchError(ErrCodeDbFail, "read step executions failed", err)
	}
	//2. query step context
	batchStepCtx, er := findStepContext(execution.JobInstanceId, execution.StepName)
	if er != nil {
		return nil, er
	}
	if batchStepCtx == nil {
		return nil, NewBatchError(ErrCodeGeneral, "can not find step context for step:%v", execution.StepName)
	}
	//3. construct step execution
	stepContext := NewBatchContext()
	if err = util.ParseJson(*batchStepCtx.StepContext, stepContext); err != nil {
		return nil, NewBatchError(ErrCodeGeneral, "parse step context error", err)
	}
	stepExecutionContext := NewBatchContext()
	if err = util.ParseJson(execution.ExecutionContext, stepExecutionContext); err != nil {
		return nil, NewBatchError(ErrCodeGeneral, "parse step execution context error", err)
	}
	stepExecution := &StepExecution{
		StepExecutionId:      execution.StepExecutionId,
		StepName:             execution.StepName,
		StepStatus:           status.BatchStatus(execution.Status),
		StepContext:          stepContext,
		StepContextId:        batchStepCtx.StepContextId,
		StepExecutionContext: stepExecutionContext,
		CreateTime:           execution.CreateTime,
		StartTime:            execution.StartTime,
		EndTime:              execution.EndTime,
		ReadCount:            execution.ReadCount,
		WriteCount:           execution.WriteCount,
		CommitCount:          execution.CommitCount,
		FilterCount:          execution.FilterCount,
		ReadSkipCount:        execution.ReadSkipCount,
		WriteSkipCount:       execution.WriteSkipCount,
		ProcessSkipCount:     execution.ProcessSkipCount,
		RollbackCount:        execution.RollbackCount,
		LastUpdated:          execution.LastUpdated,
		Version:              execution.Version,
	}
	return stepExecution, nil
}

func saveStepExecution(ctx context.Context, execution *StepExecution) BatchError {
	return saveStepExecutionTx(ctx, execution, nil)
}

func saveStepExecutionTx(ctx context.Context, execution *StepExecution, chunkTx interface{}) BatchError {
	buff := bytes.NewBufferString("")
	args := make([]interface{}, 0)
	//1. save step context. It is created once and then treated as immutable for the
	//life of the instance (like Spring Batch's step context); the per-item read
	//position lives in the step execution context, persisted with every chunk.
	if execution.StepContextId == 0 {
		stepCtxJson, _ := util.JsonString(execution.StepContext)
		stepContext := &batchStepContext{
			JobInstanceId: execution.JobExecution.JobInstanceId,
			StepName:      execution.StepName,
			StepContext:   &stepCtxJson,
			CreateTime:    execution.CreateTime,
		}
		if err := saveStepContexts(stepContext); err != nil {
			return err
		}
		execution.StepContextId = stepContext.StepContextId
	}
	//2. save step execution
	if execution.StepExecutionId == 0 {
		buff.WriteString("INSERT INTO BATCH_STEP_EXECUTION(STEP_NAME, JOB_EXECUTION_ID, JOB_INSTANCE_ID, JOB_NAME, CREATE_TIME, STATUS, COMMIT_COUNT, READ_COUNT, FILTER_COUNT, WRITE_COUNT, READ_SKIP_COUNT, WRITE_SKIP_COUNT, PROCESS_SKIP_COUNT, ROLLBACK_COUNT, EXECUTION_CONTEXT, STEP_CONTEXT_ID, EXIT_CODE, EXIT_MESSAGE, LAST_UPDATED, VERSION) VALUES")
		buff.WriteString("(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)")
		executionCtxJson, err := util.JsonString(execution.StepExecutionContext)
		if err != nil {
			return NewBatchError(ErrCodeGeneral, "jsonify step execution context failed", err)
		}
		failMsg := ""
		if execution.FailError != nil {
			failMsg = execution.FailError.StackTrace()
		}
		args = append(args, execution.StepName, execution.JobExecution.JobExecutionId, execution.JobExecution.JobInstanceId, execution.JobExecution.JobName, execution.CreateTime, execution.StepStatus, execution.CommitCount, execution.ReadCount, execution.FilterCount, execution.WriteCount, execution.ReadSkipCount, execution.WriteSkipCount, execution.ProcessSkipCount, execution.RollbackCount, executionCtxJson, execution.StepContextId, execution.StepStatus, failMsg, time.Now(), 1)

		res, err := db.Exec(buff.String(), args...)
		if err != nil {
			return NewBatchError(ErrCodeDbFail, "save step execution to db failed", err)
		}
		//3. fill back step execution
		id, _ := res.LastInsertId()
		if id > 0 {
			execution.StepExecutionId = id
		}
		execution.Version = 1
	} else {
		executionCtxStr, _ := util.JsonString(execution.StepExecutionContext)
		buff.WriteString("UPDATE BATCH_STEP_EXECUTION SET STATUS=?, COMMIT_COUNT=?, READ_COUNT=?, FILTER_COUNT=?, WRITE_COUNT=?, READ_SKIP_COUNT=?, WRITE_SKIP_COUNT=?, PROCESS_SKIP_COUNT=?, ROLLBACK_COUNT=?, EXECUTION_CONTEXT=?, STEP_CONTEXT_ID=?, EXIT_CODE=?, EXIT_MESSAGE=?, START_TIME=?, END_TIME=?, LAST_UPDATED=?, VERSION=? WHERE STEP_EXECUTION_ID=? AND VERSION=?")
		failMsg := ""
		if execution.FailError != nil {
			failMsg = execution.FailError.StackTrace()
		}
		args = append(args, execution.StepStatus, execution.CommitCount, execution.ReadCount, execution.FilterCount, execution.WriteCount, execution.ReadSkipCount, execution.WriteSkipCount, execution.ProcessSkipCount, execution.RollbackCount, executionCtxStr, execution.StepContextId, execution.StepStatus, failMsg, execution.StartTime, execution.EndTime, time.Now(), execution.Version+1, execution.StepExecutionId, execution.Version)

		res, err := db.Exec(buff.String(), args...)
		if err != nil {
			return NewBatchError(ErrCodeDbFail, "update step execution failed", err)
		}
		rowsAffected, _ := res.RowsAffected()
		if rowsAffected <= 0 {
			return NewBatchError(ErrCodeConcurrency, "no step execution in db was updated, step_execution_id:%v version:%v", execution.StepExecutionId, execution.Version)
		}
		execution.Version += 1
	}
	//3. check for a requested stop at this chunk boundary. The counters of the chunk
	//that just committed were persisted above, so nothing committed is rolled back;
	//only a still-running step is concluded as STOPPED.
	stopping, err := checkJobStoppingTx(execution.JobExecution, chunkTx)
	if err != nil {
		return err
	}
	if stopping && (execution.StepStatus == status.STARTING || execution.StepStatus == status.STARTED) {
		execution.StepStatus = status.STOPPED
		execution.EndTime = time.Now()
		statusErr := updateStepStatus(execution)
		i := 0
		for statusErr != nil && (statusErr.Code() == ErrCodeDbFail || statusErr.Code() == ErrCodeConcurrency) && i < 3 {
			statusErr = updateStepStatus(execution)
			i++
			logger.Warn(ctx, "update step status to STOPPED failed for %d times, step:%v, err:%v", i, execution.StepName, statusErr)
		}
		if statusErr != nil {
			logger.Error(ctx, "update step status to STOPPED failed, step:%v, err:%v", execution.StepName, statusErr)
			return statusErr
		}
		execution.JobExecution.JobStatus = status.STOPPING
		return NewBatchError(ErrCodeStop, "the job is stopped")
	}
	if stopping {
		execution.JobExecution.JobStatus = status.STOPPING
	}
	return nil
}

//updateStepStatus concludes a step at a chunk boundary while the stored status is
//still non-terminal. If the row is already terminal, the update is a no-op and the
//caller treats that as converged.
func updateStepStatus(execution *StepExecution) BatchError {
	res, err := db.Exec("UPDATE BATCH_STEP_EXECUTION SET STATUS=?, END_TIME=?, LAST_UPDATED=?, VERSION=VERSION+1 WHERE STEP_EXECUTION_ID=? AND STATUS IN (?, ?, ?)",
		execution.StepStatus, execution.EndTime, time.Now(), execution.StepExecutionId, status.STARTING, status.STARTED, status.STOPPING)
	if err != nil {
		return NewBatchError(ErrCodeDbFail, "update step status failed", err)
	}
	if _, er := res.RowsAffected(); er != nil {
		return NewBatchError(ErrCodeDbFail, "update step status failed", er)
	}
	execution.Version += 1
	return nil
}

//load or save step executions by instance

//load or save step context
func findStepContext(jobInstanceId int64, stepName string) (*batchStepContext, BatchError) {
	rows, err := db.Query("SELECT STEP_CONTEXT_ID, JOB_INSTANCE_ID, STEP_NAME, STEP_CONTEXT, CREATE_TIME FROM BATCH_STEP_CONTEXT WHERE JOB_INSTANCE_ID=? AND STEP_NAME=?", jobInstanceId, stepName)
	if err != nil {
		return nil, NewBatchError(ErrCodeDbFail, "query step context from db failed", err)
	}
	defer rows.Close()

	if rows.Next() {
		stepCtx := &batchStepContext{}
		err = rows.Scan(&stepCtx.StepContextId, &stepCtx.JobInstanceId, &stepCtx.StepName, &stepCtx.StepContext, &stepCtx.CreateTime)
		if err != nil {
			return nil, NewBatchError(ErrCodeDbFail, "read step context failed", err)
		}
		return stepCtx, nil
	}
	return nil, nil
}

func saveStepContexts(stepCtx *batchStepContext) BatchError {
	buff := bytes.NewBufferString("")
	args := make([]interface{}, 0)
	if stepCtx.StepContextId == 0 {
		buff.WriteString("INSERT INTO BATCH_STEP_CONTEXT(JOB_INSTANCE_ID, STEP_NAME, STEP_CONTEXT, CREATE_TIME) VALUES")
		buff.WriteString("(?, ?, ?, ?)")
		args = append(args, stepCtx.JobInstanceId, stepCtx.StepName, stepCtx.StepContext, stepCtx.CreateTime)
		res, err := db.Exec(buff.String(), args...)
		if err != nil {
			return NewBatchError(ErrCodeDbFail, "save step context to db failed", err)
		}
		id, er := res.LastInsertId()
		if er == nil {
			stepCtx.StepContextId = id
		}
		buff.Reset()
		args = args[0:0]
	}
	return nil
}
