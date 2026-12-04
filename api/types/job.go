package types

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// Job status types.
const (
	JobQueued      = "queued"
	JobDownloading = "downloading"
	JobProbing     = "probing"
	JobEncoding    = "encoding"
	JobUploading   = "uploading"
	JobCompleted   = "completed"
	JobError       = "error"
	JobCancelled   = "cancelled"
	JobRestarting  = "restarting"
)

// JobStatuses All job status types.
var JobStatuses = []string{
	JobQueued,
	JobDownloading,
	JobProbing,
	JobEncoding,
	JobUploading,
	JobCompleted,
	JobError,
	JobCancelled,
	JobRestarting,
}

// LiveJobStatuses are the states in which a queue message is waiting or an
// execution is making progress through a pipeline stage. A job in one of
// these states can be cancelled, and a restart is rejected while it is in
// one of them (a restart is only valid from a settled cancelled/error row).
//
// The server handlers, the data-layer conditional SQL and the worker guard
// all use this single list so the two sides can never drift.
var LiveJobStatuses = []string{
	JobQueued,
	JobRestarting,
	JobDownloading,
	JobProbing,
	JobEncoding,
	JobUploading,
}

// TerminalJobStatuses are the settled states. No worker write is allowed to
// move an execution out of a terminal state through the fenced transitions.
var TerminalJobStatuses = []string{
	JobCompleted,
	JobError,
	JobCancelled,
}

// RestartableJobStatuses are the only states from which a restart is a valid
// transition: a cancelled job (operator gave up) or an errored job (a run
// failed). Completed jobs are intentionally not restartable through this
// action; the console creates a new job instead.
var RestartableJobStatuses = []string{
	JobCancelled,
	JobError,
}

// ErrRestartStateChanged is returned by the restart transaction when the row
// is no longer in a restartable state when the row lock is taken (a
// concurrent cancel/restart won the race).
var ErrRestartStateChanged = errors.New("job is no longer in a restartable state")

// Job describes the job info.
type Job struct {
	ID          int64  `db:"id" json:"id"`
	GUID        string `db:"guid" json:"guid"`
	Preset      string `db:"preset" json:"preset"`
	CreatedDate string `db:"created_date" json:"created_date"`
	Status      string `db:"status" json:"status"`
	Source      string `db:"source" json:"source"`
	Destination string `db:"destination" json:"destination"`

	// Generation is the execution-attempt fence. New jobs start at 1; every
	// successful restart bumps it. Queue messages and every worker write
	// carry the generation they belong to, so an old attempt can never
	// write state or progress back after a new attempt has started.
	Generation int64 `db:"generation" json:"generation"`

	// EncodeData.
	Encode `db:"encode"`

	LocalSource      string `json:"local_source,omitempty"`
	LocalDestination string `json:"local_destination,omitempty"`
	Streaming        bool   `json:"streaming"`
}

// Encode describes the encode data.
type Encode struct {
	EncodeID int64       `db:"id" json:"-"`
	JobID    int64       `db:"job_id" json:"-"`
	Probe    NullString  `db:"probe" json:"probe,omitempty"`
	Options  NullString  `db:"options" json:"options,omitempty"`
	Progress NullFloat64 `db:"progress" json:"progress,omitempty"`
	Speed    NullString  `db:"speed" json:"speed"`
	FPS      NullFloat64 `db:"fps" json:"fps"`
}

// NullString is an alias for sql.NullString data type
type NullString struct {
	sql.NullString
}

// MarshalJSON for NullString
func (ns *NullString) MarshalJSON() ([]byte, error) {
	if !ns.Valid {
		return []byte("null"), nil
	}
	return json.Marshal(ns.String)
}

// NullInt64 is an alias for sql.NullInt64 data type
type NullInt64 struct {
	sql.NullInt64
}

// MarshalJSON for NullInt64
func (ni *NullInt64) MarshalJSON() ([]byte, error) {
	if !ni.Valid {
		return []byte("null"), nil
	}
	return json.Marshal(ni.Int64)
}

// NullFloat64 is an alias for sql.NullFloat64 data type
type NullFloat64 struct {
	sql.NullFloat64
}

// MarshalJSON for NullFloat64
func (nf *NullFloat64) MarshalJSON() ([]byte, error) {
	if !nf.Valid {
		return []byte("null"), nil
	}
	return json.Marshal(nf.Float64)
}
